// Package orders is the Edge's order lifecycle. Manager creates an order and
// queues its message to Core in one transaction, mirrors Core's status words
// onto the Edge's row (LifecycleService, the Edge's, not Core's
// dispatch.LifecycleService), and runs the follow-ons the engine hangs on
// Core's messages. The lifecycle end to end: docs/order-lifecycle.md.
package orders

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sync"

	"shingo/protocol"
	"shingo/protocol/types"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store"
	"shingoedge/store/catalog"
	storemessaging "shingoedge/store/messaging"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// DebugLogFunc is a nil-safe debug logging function.
type DebugLogFunc = types.DebugLogFunc

// Manager handles the order lifecycle state machine.
type Manager struct {
	db        *store.DB
	emitter   EventEmitter
	stationID string
	lifecycle *LifecycleService
	sender    *OrderSender

	DebugLog DebugLogFunc

	// OnStagedMessage is the release layer's wake on Core's OrderStaged
	// (engine.onStagedMessage); nil until the engine wires it.
	OnStagedMessage func(orderID int64, stationWait *int)
	// OnReleaseLost is the release layer's re-send of a release Core did not
	// take (engine.onReleaseLost), in the intent it went out with; nil until the
	// engine wires it.
	OnReleaseLost func(order *orders.Order, in *release.Intent)
	// OnDeliveredMessage is the follow-on that hangs on Core's order.delivered
	// for an order whose status is Core's versioned word (the engine's held
	// pulling leg), on the message that carries its cause rather than on a
	// status change. nil until the engine wires it.
	OnDeliveredMessage func(orderID int64, processNodeID *int64)
	// PlanRowOf is the engine's reading of a new plan Core sent for a complex
	// order (engine.planRowOf): what the row keeps from it, written with the
	// word (core_word.go, planRow). nil until the engine wires it, and a
	// word's plan is then not applied.
	PlanRowOf func(order *orders.Order, plan protocol.OrderSteps) (orders.PlanRow, error)
	// OnDeparted is what a live order's new plan does when it newly departs
	// the order's cell (PlanRow.Departed), run once the word is written
	// (applyCoreWord): the engine's changeover point (engine.onCoreDeparted).
	// nil until the engine wires it.
	OnDeparted func(order *orders.Order)
	// KeeperOf is the engine's answer to which keeper an order of a position
	// was for (engine.keeperOf): keep-staged for its spot's refill or return,
	// auto-reorder for any other. What the order's end holds is that keeper's
	// (keeper_hold.go). nil until the engine wires it, and every order is
	// auto-reorder's.
	KeeperOf func(order *orders.Order) domain.Keeper

	// deliveredFacts and deliveredAwaiting are the two halves of a versioned
	// delivery, keyed by order id: order.delivered's carrier facts waiting for
	// Core's delivered, and Core's delivered waiting for the facts. Whichever
	// lands second runs the follow-ons (core_word.go, coreDelivered). Facts are
	// not held for an ended order, which Core's delivered can no longer reach.
	deliveredFacts    sync.Map
	deliveredAwaiting sync.Map

	// cancelWaits is the taps waiting on Core's answer to a cancel they asked
	// (cancel_wait.go), keyed by order id: memory only.
	cancelWaits sync.Map
}

// NewManager creates an order manager.
func NewManager(db *store.DB, emitter EventEmitter, stationID string) *Manager {
	return &Manager{
		db:        db,
		emitter:   emitter,
		stationID: stationID,
		lifecycle: newLifecycleService(db, emitter, nil),
		sender:    newOrderSender(db, stationID),
	}
}

// resolveClaimForNode returns the claim that governs orders for a process node
// now: the target style's during a changeover where the target has a claim for
// the node (an order made mid-changeover is for the new style's material),
// else the active style's. The payload, the press and the routing are all read
// from this one claim, so they cannot disagree. nil for every way a lookup
// fails (no node id, no node, no style, no claim); callers read nil as "no
// opinion", never as a default.
func (m *Manager) resolveClaimForNode(processNodeID *int64) *processes.NodeClaim {
	if processNodeID == nil {
		return nil
	}
	node, err := m.db.GetProcessNode(*processNodeID)
	if err != nil {
		m.DebugLog.Log("process-node lookup failed: id=%d err=%v", *processNodeID, err)
		return nil
	}
	process, err := m.db.GetProcess(node.ProcessID)
	if err != nil {
		return nil
	}
	// Target first: the order does not exist yet. A caller moving a carrier
	// already on the cell should pass the resident payload, or an empty code
	// is backfilled here from the incoming style (store.ActiveStyleFirst is
	// that caller's precedence).
	claim := m.db.ResolveNodeClaim(process, node, store.TargetStyleFirst)
	if claim == nil {
		m.DebugLog.Log("style-node-claim lookup failed: node=%s", node.CoreNodeName)
	}
	return claim
}

// lookupRouting returns the claim's SEER routing hint for an order at this
// node: keyRoute, the ordered via-points. It is read from the claim the
// payload is read from, at the same moment, rather than threaded as one more
// parameter through every create door. An order with no processNodeID (a
// manual API order) carries none, and SEER picks its own route.
//
// The Edge sends no key task: style_node_claims.key_task is stored and not
// forwarded, so no order names one and SEER picks the robot. The protocol
// field and Core's conduit to the fleet stay.
func (m *Manager) lookupRouting(processNodeID *int64) (keyRoute []string) {
	claim := m.resolveClaimForNode(processNodeID)
	if claim == nil {
		return nil
	}
	return claim.KeyRoute
}

// lookupPayloadMeta returns the catalog description and the payload code for
// an order at processNodeID, from the claim that governs the node now
// (resolveClaimForNode; payloadMetaOf). A payloadCode already set is kept.
func (m *Manager) lookupPayloadMeta(processNodeID *int64, payloadCode string) (desc, code string) {
	return m.payloadMetaOf(m.resolveClaimForNode(processNodeID), payloadCode)
}

// pressOf is the press an order made for claim's node serves
// (protocol.OrderRequest.ProcessNode): the claim's Core node, the value every
// maker of a multi-step order hands createComplexOrder. Blank with no claim,
// and for a loader's: a loader's order names no press. A maker whose process
// node is not the press's own row (an index press's outside position) names
// the press itself.
func pressOf(claim *processes.NodeClaim) string {
	if claim == nil || claim.IsLoaderNode() {
		return ""
	}
	return claim.CoreNodeName
}

// PressOf is pressOf for the claim that governs processNodeID now (the one the
// payload is read from): the press an order made for that node serves, for a
// door that builds its own multi-step order (the HTTP API's).
func (m *Manager) PressOf(processNodeID *int64) string {
	return pressOf(m.resolveClaimForNode(processNodeID))
}

// payloadMetaOf is lookupPayloadMeta over a claim already resolved.
func (m *Manager) payloadMetaOf(claim *processes.NodeClaim, payloadCode string) (desc, code string) {
	if claim == nil {
		return "", payloadCode
	}
	// Backfill only from a consume or produce claim. A loader's empty request
	// is payload-agnostic on purpose (LoadBin binds the payload later), and
	// the claim's code would re-tag it.
	if payloadCode == "" && !claim.IsLoaderNode() {
		payloadCode = claim.PayloadCode
	}
	return m.payloadDesc(payloadCode), payloadCode
}

// payloadDesc is the catalog's description for a payload code, or blank.
func (m *Manager) payloadDesc(payloadCode string) string {
	if payloadCode == "" {
		return ""
	}
	if entry, err := catalog.GetCatalogByCode(m.db.DB, payloadCode); err == nil && entry.Description != "" {
		return entry.Description
	}
	return ""
}

// createAndQueue writes a new order and its message to Core in one
// transaction: write adds the row, and its steps or its bin, in tx, and the
// envelope goes into the outbox in the same tx (store.EnqueueOutboxIn). Both
// commit or neither does, so no order row stands that Core never hears of. An
// envelope that will not build or marshal makes no row. The drainer is woken
// after the commit.
// PIN: TestCreate_ARefusedMessageLeavesNoOrderCoreNeverHearsOf
func (m *Manager) createAndQueue(env *protocol.Envelope, envErr error, write func(tx *sql.Tx) (int64, error)) (int64, error) {
	if envErr != nil {
		return 0, fmt.Errorf("build envelope: %w", envErr)
	}
	data, err := json.Marshal(env)
	if err != nil {
		return 0, fmt.Errorf("marshal envelope: %w", err)
	}
	var orderID int64
	if err := m.db.InTx(func(tx *sql.Tx) error {
		id, err := write(tx)
		if err != nil {
			return err
		}
		if _, err := store.EnqueueOutboxIn(tx, data, env.Type); err != nil {
			return fmt.Errorf("enqueue %s: %w", env.Type, err)
		}
		orderID = id
		return nil
	}); err != nil {
		m.DebugLog.Log("create failed: %s: %v (no row, nothing queued)", env.Type, err)
		return 0, err
	}
	storemessaging.NotifyEnqueued()
	return orderID, nil
}

// autoSubmit moves a new order to submitted, its message already queued with
// its row (createAndQueue). Used by the order types that submit at creation
// (retrieve, move, complex). The move goes through the lifecycle, which has no
// transactional door, so it runs after the commit: a failure here leaves a
// pending row whose message is queued, which Core's replies reconcile.
func (m *Manager) autoSubmit(orderID int64, orderUUID string) {
	if err := m.TransitionOrder(orderID, StatusSubmitted, "auto-submitted at creation"); err != nil {
		log.Printf("auto-submit order %s: %v (enqueued to outbox but status stayed pending; reconciles when Core replies)", orderUUID, err)
	}
}

// RecordWaitPoint records the station wait and wait kind Core staged an order
// at (protocol.OrderStaged). The release echo and the S5 act read it.
func (m *Manager) RecordWaitPoint(uuid string, stationWait *int, waitKind string) error {
	return m.db.SetOrderWaitPoint(uuid, stationWait, waitKind)
}

// NoteStaged is Core's OrderStaged message, after its status reply: the wait
// point recorded (when this Core reports one), then the release layer's wake
// (OnStagedMessage) — the message, never the status event, so a rollback to
// staged cannot wake a re-fire.
func (m *Manager) NoteStaged(uuid string, stationWait *int, waitKind string) error {
	if waitKind != "" {
		if err := m.RecordWaitPoint(uuid, stationWait, waitKind); err != nil {
			return err
		}
	}
	if m.OnStagedMessage == nil {
		return nil
	}
	o, err := m.db.GetOrderByUUID(uuid)
	if err != nil || o == nil {
		return err
	}
	m.OnStagedMessage(o.ID, stationWait)
	return nil
}
