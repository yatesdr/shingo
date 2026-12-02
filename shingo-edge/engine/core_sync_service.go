package engine

import (
	"fmt"

	"shingo/protocol"
)

type CoreSyncService struct {
	engine *Engine
}

func newCoreSyncService(e *Engine) *CoreSyncService {
	return &CoreSyncService{engine: e}
}

// StartupReconcile is the order reconcile (RequestOrderStatusSync), and it
// asks Core for nothing else. It runs at boot, on Core's register request, on
// edge.stale, and on the first ack after an ack gap (reconcileAfterGap).
//
// It asks for no node list and no catalog. The boot burst asks for both
// (messaging Heartbeater.SendBootBurst); after that a Core that answers feed
// digests sends either whenever the heartbeat quotes a digest it does not
// hold, and an older Core is re-asked by the heartbeater's two-minute loop and
// by the registered reply past an Edge's first 30 s (cmd/shingoedge). Asking
// here too draws a second reply of each at every boot.
// PIN: TestCoreSyncService_StartupReconcileAsksOnlyForOrders, TestScenario_OneEdgeBootAgainstAFeedsCore_NodeListAndCatalogCounts
func (s *CoreSyncService) StartupReconcile() error {
	// No bin or bucket reconcile: the Edge owns the count of a carrier at
	// lineside and ships it through the outbox, and each count message carries
	// its scope's running net, so Core heals a lost or reordered one on the
	// next message and records the heal on its ledger row.
	return s.RequestOrderStatusSync()
}

// RequestOrderStatusSync asks Core for the authoritative state of every order
// this Edge is tracking, and for any order Core authored for this station that
// the Edge has no row for (answered as the response's Unlisted).
//
// It sends even with nothing to ask about: an Edge with no orders (a fresh
// install, a wiped database, every projection dropped) is the one most likely
// to be missing one, and Core can only answer an Edge that asks.
// PIN: TestCoreSyncService_RequestOrderStatusSync_NoActiveOrders
func (s *CoreSyncService) RequestOrderStatusSync() error {
	e := s.engine
	send := loaded(&e.sendFn)
	if send == nil {
		return fmt.Errorf("send function not configured (messaging not connected)")
	}
	orders, err := e.db.ListActiveOrders()
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(orders))
	for _, order := range orders {
		uuids = append(uuids, order.UUID)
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
	return send(env)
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
