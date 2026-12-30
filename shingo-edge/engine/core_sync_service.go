package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/orders"
)

type CoreSyncService struct {
	engine *Engine

	// mu guards the last order ask that counts and what its answers said, read
	// to end an order Core does not hold (EndOrdersCoreDoesNotHold). In memory:
	// after a restart the count starts again.
	mu      sync.Mutex
	ask     orderAsk
	missing map[string]time.Time // order uuid to when the ask Core first denied it on was sent
}

// orderAsk is the last order ask sent that counts (askOrders): its envelope id,
// when, and the orders it named whose own request the broker had already taken.
type orderAsk struct {
	id   string
	at   time.Time
	sent map[string]bool
}

// orderAskEvery is how often the minute pass asks Core about the live orders
// (askAboutLiveOrders), but for a release that may be lost, asked about at the
// next pass. An order Core does not hold is ended on the second answer.
const orderAskEvery = 5 * time.Minute

func newCoreSyncService(e *Engine) *CoreSyncService {
	return &CoreSyncService{engine: e}
}

// StartupReconcile is the order reconcile (RequestOrderStatusSync), and it
// asks Core for nothing else. It runs at boot, on Core's register request, on
// edge.stale, and on the first ack after an ack gap (reconcileAfterGap); the
// minute pass repeats the ask while orders are live (askAboutLiveOrders).
//
// It asks for no node list and no catalog, which would draw a second reply of
// each at every boot. The boot burst asks for both (messaging Heartbeater.
// SendBootBurst); then a Core that answers feed digests sends either when the
// heartbeat quotes a digest it does not hold, and an older Core is re-asked by
// the heartbeater's loop and the registered reply (cmd/shingoedge).
// PIN: TestCoreSyncService_StartupReconcileAsksOnlyForOrders, TestScenario_OneEdgeBootAgainstAFeedsCore_NodeListAndCatalogCounts
func (s *CoreSyncService) StartupReconcile() error {
	// No bin or bucket reconcile: the Edge owns the count of a carrier at
	// lineside and ships it through the outbox, and each count message carries
	// its scope's running net, so Core heals a lost or reordered one on the
	// next message and records the heal on its ledger row.
	return s.RequestOrderStatusSync()
}

// RequestOrderStatusSync asks Core for the authoritative state of every live
// order here, and for any live order Core holds for this station that the ask
// does not name (answered as the response's Unlisted): one with no row here, or
// one ended here and not at Core. Never the ended orders: Core reads each one
// named on the goroutine that reads every station's messages, and a week of them
// held a RELEASE asked meanwhile.
//
// It sends even with nothing to ask about: an Edge with no orders (a fresh
// install, a wiped database, every projection dropped) is the one most likely
// to be missing one, and Core can only answer an Edge that asks.
// PIN: TestCoreSyncService_RequestOrderStatusSync_NoActiveOrders, TestOrderAsk_NamesOnlyTheLiveOrders
func (s *CoreSyncService) RequestOrderStatusSync() error { return s.askOrders(true) }

// askOrders sends the order ask. One that counts paces the next
// (orderAskEvery), and its answer goes to ending an order Core does not hold.
// One that does not is on no record: its answer ends nothing, so an ask ahead
// of its time brings no order's end forward and puts none off.
// PIN: TestLostRelease_AnEarlyAskEndsNoOrder
func (s *CoreSyncService) askOrders(counts bool) error {
	e := s.engine
	send := loaded(&e.sendFn)
	if send == nil {
		return fmt.Errorf("send function not configured (messaging not connected)")
	}
	live, err := e.db.ListActiveOrdersStrict()
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(live))
	for _, order := range live {
		uuids = append(uuids, order.UUID)
	}
	// Read after the orders: an order is written with its request, so one
	// listed above with no request here has been taken by the broker.
	sent, err := s.requestsSent(uuids)
	if err != nil {
		e.logFn("reconcile: %v — this ask ends no order", err)
	}
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectOrderStatusRequest,
		protocol.Address{Role: protocol.RoleEdge, Station: e.cfg.StationID()},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.OrderStatusRequest{OrderUUIDs: uuids},
	)
	if err != nil {
		return err
	}
	if counts {
		s.mu.Lock()
		s.ask = orderAsk{id: env.ID, at: clock.Now(), sent: sent}
		s.mu.Unlock()
	}
	return send(env)
}

// requestsSent is the orders among uuids whose request to Core is not on the
// outbox: the broker has taken it, or Core made the order.
func (s *CoreSyncService) requestsSent(uuids []string) (map[string]bool, error) {
	unsent, err := s.engine.db.ListUnsentOutboxByType([]string{protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest})
	if err != nil {
		return nil, fmt.Errorf("read the unsent requests: %w", err)
	}
	sent := make(map[string]bool, len(uuids))
	for _, uuid := range uuids {
		sent[uuid] = true
	}
	for _, msg := range unsent {
		var env protocol.Envelope
		var req struct {
			OrderUUID string `json:"order_uuid"`
		}
		if err := json.Unmarshal(msg.Payload, &env); err != nil {
			return nil, fmt.Errorf("decode unsent request %d: %w", msg.ID, err)
		}
		if err := env.DecodePayload(&req); err != nil {
			return nil, fmt.Errorf("decode unsent request %d: %w", msg.ID, err)
		}
		delete(sent, req.OrderUUID)
	}
	return sent, nil
}

// askAboutLiveOrders is the repeat of the order ask by the minute pass at now:
// while this Edge has a live order and Core has answered lately, once every
// orderAskEvery, and between those at each pass that finds a release that may
// be lost (orders.UnansweredRelease): its robot stands at the line until the
// answer sends the release again. With Core or the broker away it sends
// nothing, so the send's own retries never hold up the pass.
// PIN: TestOrderNotHeld_ThePassAsksOnlyWithALiveOrderAndCoreHeard, TestLostRelease_ThePassAsksAtOnce
func (s *CoreSyncService) askAboutLiveOrders(now time.Time) {
	e := s.engine
	if !e.link.HeardWithin(corecopy.ActableAckWithin) {
		return
	}
	s.mu.Lock()
	due := s.ask.at.IsZero() || now.Sub(s.ask.at) >= orderAskEvery
	s.mu.Unlock()
	live, err := e.db.ListActiveOrdersStrict()
	if err != nil {
		e.logFn("reconcile: read the live orders: %v", err)
		return
	}
	if len(live) == 0 {
		return
	}
	if !due && !slices.ContainsFunc(live, func(o domain.Order) bool { return orders.UnansweredRelease(&o) != nil }) {
		return
	}
	if err := s.askOrders(due); err != nil {
		e.logFn("reconcile: ask Core about the live orders: %v", err)
	}
}

// EndOrdersCoreDoesNotHold ends each live order Core says it does not hold
// (found false), so its line can ask again: Core refused it and the refusal
// was lost, or Core lost it. corID is the answer's correlation id. The fact is
// taken only from the answer to the last ask, for an order whose request the
// broker had taken before that ask, and twice in a row, the two asks a pass
// apart: Core reads the orders topic in order, so an answer to such an ask
// normally follows the request, and the second makes it sure. A swap's two
// orders are each ended on their own answers.
// PIN: TestOrderNotHeld_EndedOnTheSecondAnswerAPassApart, TestOrderNotHeld_WhatEndsNothing
func (s *CoreSyncService) EndOrdersCoreDoesNotHold(corID string, items []protocol.OrderStatusSnapshot) {
	for _, uuid := range s.deniedTwice(corID, items) {
		ended, err := s.engine.orderMgr.EndOrderCoreDoesNotHold(uuid)
		switch {
		case err != nil:
			s.engine.logFn("reconcile: end order %s, which Core does not hold: %v", uuid, err)
		case ended:
			s.engine.logFn("reconcile: order %s was sent and Core holds no such order — ended here", uuid)
		}
	}
}

// deniedTwice takes one answer into the count and returns the orders it
// denied for the second time in a row, their asks at least a pass apart (so an
// answer delivered again is no second one).
func (s *CoreSyncService) deniedTwice(corID string, items []protocol.OrderStatusSnapshot) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if corID == "" || corID != s.ask.id {
		return nil
	}
	var twice []string
	missing := map[string]time.Time{}
	for _, item := range items {
		if item.Found || !s.ask.sent[item.OrderUUID] {
			continue
		}
		first, again := s.missing[item.OrderUUID]
		if again && s.ask.at.Sub(first) >= demandReconcileInterval {
			twice = append(twice, item.OrderUUID)
			continue
		}
		if !again {
			first = s.ask.at
		}
		missing[item.OrderUUID] = first
	}
	s.missing = missing
	return twice
}

func (s *CoreSyncService) HandleOrderStatusSnapshots(items []protocol.OrderStatusSnapshot) {
	for _, item := range items {
		if err := s.engine.orderMgr.ApplyCoreStatusSnapshot(item); err != nil {
			s.engine.debugFn.Log("startup reconcile: uuid=%s err=%v", item.OrderUUID, err)
		}
	}
}

// HandleUnlistedOrders takes the healing half of the reconcile: orders Core
// authored for this station that the Edge did not ask about, because it has no
// row for them, each created from its projection. It is an ordinary path, not
// a rare repair: Core's outbox drops a message for good once it exhausts its
// retries (outbox.MaxRetries), so a projection that never arrived is an
// expected outcome.
// PIN: TestReconcile_HealsAnOrderTheEdgeNeverHeardOf
func (s *CoreSyncService) HandleUnlistedOrders(items []protocol.OrderProjection) {
	for _, p := range items {
		created, err := s.engine.applyOrderProjection(p, true)
		if err != nil {
			s.engine.debugFn.Log("reconcile: heal unlisted order uuid=%s: %v", p.OrderUUID, err)
			continue
		}
		if created {
			s.engine.logFn("reconcile: order %s was authored by Core and missing here — row created from the reconcile, so its projection never landed",
				p.OrderUUID)
		}
	}
}
