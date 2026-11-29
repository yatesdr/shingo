package orders

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sync"

	"shingo/protocol"
	"shingo/protocol/types"
	"shingoedge/store"
	"shingoedge/store/catalog"
	storemessaging "shingoedge/store/messaging"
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
	// OnDeliveredMessage and OnCancelledMessage are the follow-ons that hang on
	// Core's order.delivered and order.cancelled for an order whose status is
	// Core's versioned word (the engine's held pulling leg and carrier return),
	// on the message that carries their cause rather than on a status change.
	// previous is Core's status when it cancelled (protocol.OrderCancelled.
	// PreviousStatus). nil until the engine wires them.
	OnDeliveredMessage func(orderID int64, processNodeID *int64)
	OnCancelledMessage func(orderID int64, previous protocol.Status)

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

// lookupPayloadMeta returns description and payload code from the active style
// node claim for the given process node. If processNodeID is nil or the lookup
// fails, returns empty strings. If payloadCode is already set, it is preserved.
// During changeover, prefers the target style over the active style so that
// newly created orders resolve the correct (new) payload.
// resolveClaimForNode returns the claim that governs orders for a process node
// right now: the active style's, or the target style's during a changeover
// where the target has a claim for this node (orders created mid-changeover
// are for the new style's material).
//
// Extracted from lookupPayloadMeta so the routing lookup below reads from the
// SAME claim the payload does — two "what does this node's claim say" answers
// that disagree would be a very quiet bug.
//
// nil for every reason a lookup can fail: no node id, no node, no active
// style, no claim. Callers treat nil as "no opinion", never as a default.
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
	// TARGET FIRST — store.TargetStyleFirst. This resolver's subject is an order
	// that does not exist yet, so mid-changeover the incoming style is the one
	// that should name its payload and its routing.
	//
	// It used to hand-roll that precedence, which made it look like a second
	// opinion on the same question the engine's resolver answers rather than a
	// deliberate answer to a different one. THE HAZARD IS STILL LIVE and the
	// shared name does not close it: this runs from lookupPayloadMeta for any
	// order created with an empty payload code, including moves that carry a
	// carrier already standing on the cell. Such a caller wants
	// store.ActiveStyleFirst and should be passing the resident payload rather
	// than letting it be backfilled here.
	claim := m.db.ResolveNodeClaim(process, node, store.TargetStyleFirst)
	if claim == nil {
		m.DebugLog.Log("style-node-claim lookup failed: node=%s", node.CoreNodeName)
	}
	return claim
}

// lookupRouting returns the claim's SEER routing hint for an order at this
// node: keyRoute, the ordered via-points.
//
// THE CLAIM IS THE SEAM, NOT A PARAMETER. Routing is a per-claim geometry
// fact, and the create constructors already take ten positional arguments;
// threading one more through every one of them (and through SwapDispatch, and
// through the changeover OrderSpec) would spread one fact across a dozen
// signatures. The manager already derives per-claim facts from processNodeID
// — that is exactly what lookupPayloadMeta does — so routing is read the same
// way, from the same claim, at the same moment.
//
// Consequence worth knowing: an order with no processNodeID (a manual API
// order) carries no routing, which is correct — there is no claim to speak
// for it, and empty means SEER auto-picks, today's behaviour everywhere.
//
// KEY TASK USED TO COME BACK FROM HERE TOO, and does not (owner ruling
// 2026-09-10: "remove key task completely"). It was SEER's sibling-selection
// hint — "load"/"unload", preferring a robot already doing that kind of task —
// and nothing set it: style_node_claims.key_task is empty on every live claim
// at both plants, its own schema comment says so, and it never had an editor
// on either composer surface. What the read did was forward a value from a
// column with no writer into protocol.ComplexOrderRequest, through Core, to
// rds.SetOrderRequest.KeyTask, where `omitempty` dropped it and SEER
// auto-picked — which is the behaviour with the forward removed. The column,
// the protocol field and Core's conduit all stay: a dead column is not a
// column drop, and the four tests that pin the conduit still pin it. What is
// gone is Edge claiming to be its source.
func (m *Manager) lookupRouting(processNodeID *int64) (keyRoute []string) {
	claim := m.resolveClaimForNode(processNodeID)
	if claim == nil {
		return nil
	}
	return claim.KeyRoute
}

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
	// Backfill the payload from the claim only for serial consume/produce
	// claims, where PayloadCode is the single bound payload. manual_swap (bin
	// loader/unloader) claims carry no meaningful PayloadCode — the allowed set
	// governs, and an operator empty request is intentionally payload-AGNOSTIC
	// (RequestEmptyBin / maybeStageLoaderEmpty ship a blank code so the carrier
	// is generic and LoadBin binds the real payload). Re-injecting the claim's
	// payload here would silently re-tag that agnostic empty.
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
// commit or neither does, so no order row stands that Core never hears of
// (docket B12; TestCreate_ARefusedMessageLeavesNoOrderCoreNeverHearsOf). An
// envelope that will not build or marshal makes no row. The drainer is woken
// after the commit.
//
// Until 2026-11-25 the row, the outbox and the status were written one after
// another, and an envelope or outbox failure left a pending row with nothing
// sent while the create answered as if it had worked.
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
