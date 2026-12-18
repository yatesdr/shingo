package engine

import (
	"time"

	"shingo/protocol"
	"shingo/protocol/eventbus"
	"shingocore/fleet"
	"shingocore/store/cms"
)

const (
	EventOrderReceived EventType = iota + 1
	EventOrderDispatched
	EventOrderStatusChanged
	EventOrderCompleted
	EventOrderFailed
	EventOrderSkipped
	EventOrderCancelled
	EventBinUpdated
	EventNodeUpdated
	EventFleetConnected
	EventFleetDisconnected
	EventMessagingConnected
	EventMessagingDisconnected
	EventDBConnected
	EventDBDisconnected
	EventRobotsUpdated
	EventCMSTransaction
	EventBlockCompleted
	EventBinEnteredTransit
	EventOrderFaulted
	EventOrderFaultedRecovered
	EventGraceExpired
	// EventCellTick: emitted after CoreDataService stores a log page's tick
	// that counts in Core's copy of the station's log (emitStoredTicks).
	// SetupEngineListeners rebroadcasts it as the SSE
	// `cell-heartbeat`, so the /missions Cells section and the /heartbeat kiosk
	// pulse without polling.
	EventCellTick
	// EventSourcingUpdated — emitted by the sourceability monitor when a
	// verdict actually CHANGED, not on every recompute. SetupEngineListeners
	// rebroadcasts it as the SSE `sourcing-update` so the /sourcing page
	// refreshes on the thing it displays rather than on the pool reads that
	// feed it. The periodic full recompute publishes a wire snapshot every
	// cycle regardless of change; this event deliberately does NOT follow that,
	// or an idle plant would pulse the page on a timer.
	EventSourcingUpdated
	// EventOrderResumed — a compound parent went back to the ladder's start
	// (Reshuffling → Pending, lifecycle.go's actionMap): its dig finished
	// (ResumeCompound) or was dissolved (Restart). Its handler (wiring.go) runs
	// the parent's one acquire and tells the Edge where it landed.
	//
	// It tells the Edge as well as acquiring: the Edge's mirror sits at
	// `reshuffling`, and never told the parent left it, it rejects every later
	// push as an illegal jump.
	EventOrderResumed
	// EventOrderRobotChanged — the fleet moved an order to another robot
	// without changing its state (rds.Poller reportRobotSwap). Its handler
	// (handleVendorRobotChange) writes the robot and nothing else. Its own
	// event, not an EventOrderStatusChanged, because that handler reads every
	// event as a possible transition.
	EventOrderRobotChanged
	// EventBinRowChanged — what a bin shows changed through a write that emits
	// no EventBinUpdated: a stroke counted from a station's log (HandleLogPage) or a
	// write behind the bin-changed hook (the station doors, a home clear, a CMS
	// booking). SetupEngineListeners rebroadcasts it as the SSE `bin-row`, which
	// the Bins page repaints that bin's row on.
	//
	// For screens only: nothing in the engine subscribes to it. A count tick
	// comes every few seconds per running line, and EventBinUpdated's
	// subscribers (the fulfillment scanner, the bins feed, the threshold
	// monitor) would wake on each one.
	EventBinRowChanged
)

// --- Event payloads ---
//
// Each payload struct embeds eventbus.PayloadBase (zero-size marker) so
// it satisfies the sealed eventbus.Payload interface and can flow through
// SubscribeTyped / EmitTyped. Field layout is unchanged — PayloadBase is
// a struct{} embed.

type OrderReceivedEvent struct {
	eventbus.PayloadBase
	OrderID      int64
	EdgeUUID     string
	StationID    string
	OrderType    protocol.OrderType
	PayloadCode  string
	DeliveryNode string
}

type OrderDispatchedEvent struct {
	eventbus.PayloadBase
	OrderID       int64
	VendorOrderID string
	SourceNode    string
	DestNode      string
}

type OrderStatusChangedEvent struct {
	eventbus.PayloadBase
	OrderID       int64
	VendorOrderID string
	OldStatus     string
	NewStatus     string
	RobotID       string
	Detail        string
	Snapshot      *fleet.OrderSnapshot
}

// OrderRobotChangedEvent is EventOrderRobotChanged's payload: the vendor order,
// the state it stayed in, and the robot it moved from and to.
type OrderRobotChangedEvent struct {
	eventbus.PayloadBase
	OrderID       int64
	VendorOrderID string
	VendorState   string
	FromRobotID   string
	RobotID       string
}

// BinRowChangedEvent is EventBinRowChanged's payload: the bin whose row changed.
type BinRowChangedEvent struct {
	eventbus.PayloadBase
	BinID int64
}

type OrderCompletedEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
	// RecoversOrderID is the emitting order's recovers_order_id: set only on a
	// Core-minted return (the cancelled or failed order whose bin it returns),
	// nil on every other order. Carried so a subscriber that cares about returns can
	// tell from the payload, with no read, that this order is not one.
	RecoversOrderID *int64
}

// OrderResumedEvent carries a compound's parent going back to Pending. Same
// three fields as OrderCompletedEvent because it drives the same thing — one
// TypeOrderUpdate to the station that owns the order.
type OrderResumedEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
}

type OrderFailedEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
	ErrorCode string
	Detail    string
	// RecoversOrderID is the emitting order's recovers_order_id: set only on a
	// Core-minted return (the cancelled or failed order whose bin it returns),
	// nil on every other order. Carried so a subscriber that cares about returns can
	// tell from the payload, with no read, that this order is not one.
	RecoversOrderID *int64
}

// OrderSkippedEvent signals an order reached terminal "skipped" — the work
// was never needed (e.g. complex evac order with no bin at any pickup
// node). Mirrors OrderFailedEvent fields; engine wiring serializes this
// to the protocol.OrderSkipped envelope so Edge can advance the linked
// changeover node task without surfacing a failure to the operator.
type OrderSkippedEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
	ErrorCode string
	Detail    string
}

type OrderCancelledEvent struct {
	eventbus.PayloadBase
	OrderID        int64
	EdgeUUID       string
	StationID      string
	Reason         string
	PreviousStatus string // status before cancellation; the cancellation notice carries it to the station (order.cancelled)
	// Code and ByPerson are why and who (dispatch.cancelledByPerson); the
	// cancellation notice carries both to the station, whose keeper hold
	// writer reads them.
	Code     protocol.TermCode
	ByPerson bool
	// RecoversOrderID is the emitting order's recovers_order_id: set only on a
	// Core-minted return (the cancelled or failed order whose bin it returns),
	// nil on every other order. Carried so a subscriber that cares about returns can
	// tell from the payload, with no read, that this order is not one.
	RecoversOrderID *int64
}

// BinAction is the closed vocabulary of BinUpdatedEvent.Action. String-valued so
// the SSE `bin-update` frame and every log line stay byte-identical; the type
// keeps an emitter from spelling a value nobody produces. Every action states
// which placement fields (FromNodeID, ToNodeID, NodeID) and attribution fields
// (RobotID, OrderID) an emitter must and must not fill: a field filled where it
// is meaningless teaches the next subscriber it sometimes means something.
//
//	moved: From, To, Node all real; Robot/Order when a delivery drove the
//	  move, blank for an operator drag (a real answer, not a missing one).
//	evicted: To/Node = _TRANSIT; From not filled (the stale record's prior
//	  node is the one nobody could vouch for).
//	created: Node where the batch landed, when known; no endpoints, no
//	  attribution; BinID 0 (CreateBatch returns no per-bin ids).
//	status_changed / locked / unlocked / loaded / cleared / counted: Node
//	  where the bin stands; no endpoints and no Robot/Order. loaded carries
//	  the payload in Detail; locked carries the actor who locked it.
//
// PIN: TestBinAction_FieldContract
type BinAction string

const (
	BinActionMoved         BinAction = "moved"
	BinActionEvicted       BinAction = "evicted"
	BinActionCreated       BinAction = "created"
	BinActionStatusChanged BinAction = "status_changed"
	BinActionLocked        BinAction = "locked"
	BinActionUnlocked      BinAction = "unlocked"
	BinActionLoaded        BinAction = "loaded"
	BinActionCleared       BinAction = "cleared"
	BinActionCounted       BinAction = "counted"
)

type BinUpdatedEvent struct {
	eventbus.PayloadBase
	NodeID      int64
	Action      BinAction
	BinID       int64
	PayloadCode string
	FromNodeID  int64
	ToNodeID    int64
	Actor       string
	Detail      string
	// RobotID and OrderID name WHO moved the bin, and they travel on the event
	// because they cannot be recovered afterwards. ApplyArrival releases the
	// bin's claim before this fires, so bin.ClaimedBy is NULL by the time any
	// subscriber reads it — the CMS ledger's order_id column was written from
	// exactly that read and was therefore NULL for every ordinary delivery.
	//
	// Both are blank for an operator drag, which has neither a robot nor an
	// order. That is a real answer, not a missing one.
	RobotID string
	OrderID int64
	// Replay marks an event re-emitted for a move that already happened
	// (RecoveryService.ReapplyOrderCompletion). Subscribers that re-read state
	// ignore it; one that records a physical event must not, or the CMS ledger
	// books a phantom transfer. Only the emitter knows it is a replay: "the bin
	// is at the destination" is true of a normal arrival too by the time the
	// event fires.
	Replay bool
}

// BinUpdatedEvent's readers split into nudge and record classes:
// docs/sweeps-and-monitors.md, "Core — BinUpdatedEvent's two reader classes".

// CellTickEvent carries one projected production tick to the SSE layer.
// Station is the tick's station_uid; the frontend matches it and
// ProcessID against the cells it read (/api/cells or a board's) to know which
// cell to pulse.
type CellTickEvent struct {
	eventbus.PayloadBase
	Station    string
	ProcessID  int64
	StyleID    int64
	RecordedAt time.Time
}

// SourcingUpdatedEvent carries how many (process, style) verdicts moved. The
// page reloads its whole read model, so it needs no detail — the count exists
// so the SSE payload is not empty and so a log line can say what fired.
type SourcingUpdatedEvent struct {
	eventbus.PayloadBase
	Changed int
}

type NodeUpdatedEvent struct {
	eventbus.PayloadBase
	NodeID   int64
	NodeName string
	Action   string // "created", "updated", "deleted"
}

type ConnectionEvent struct {
	eventbus.PayloadBase
	Detail string
}

type RobotsUpdatedEvent struct {
	eventbus.PayloadBase
	Robots []fleet.RobotStatus
}

type CMSTransactionEvent struct {
	eventbus.PayloadBase
	Transactions []*cms.Transaction
}

// BlockCompletedEvent fires when one block of a vendor order transitions to
// FINISHED while the order is still mid-flight. Its subscriber
// (handleBlockCompleted) reads what the block was from orders.block_actions by
// BlockID. Location is the vendor's physical location string (the node's
// dot-name); BinTask is the key the vendor reports the block ran (JackLoad,
// JackUnload, Wait, a load sequence's names, or empty for a navigation-only
// block), written to the leg row and read for meaning only on an order sent
// before the record (legacyBlockAction).
type BlockCompletedEvent struct {
	eventbus.PayloadBase
	OrderID       int64
	VendorOrderID string
	BlockID       string
	Location      string
	BinTask       string

	// Vendor per-block timing, epoch SECONDS. 0 = the vendor did not report
	// it. This is the leg-decomposition substrate: terminate−start is how
	// long THIS leg took, which is the difference between knowing a mission
	// took nine minutes and knowing where the nine minutes went.
	StartTime     int64
	TerminateTime int64
}

// BinEnteredTransitEvent fires when a bin's NodeID transitions to the
// synthetic _TRANSIT node — the moment the source slot is freed for
// new placements. Subscribers: the fulfillment scanner trigger (so
// queued orders re-check their dispatch eligibility against the now-
// vacant source slot) and the materials/admin UI for live transit-lane
// rendering.
type BinEnteredTransitEvent struct {
	eventbus.PayloadBase
	BinID      int64
	OrderID    int64 // the order whose pickup drove the transition
	FromNodeID int64 // the node the bin just left (now vacant)
	StepIndex  int   // position in the order's pickup sequence (0 for single-pickup)
}

// OrderFaultedEvent fires when an order enters the faulted grace-period state.
// The HMI uses this to show an amber indicator with elapsed-time-in-state so
// operators can distinguish a brief blip from an about-to-escalate fault.
type OrderFaultedEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
	Reason    string
}

// OrderFaultedRecoveredEvent fires when an order transitions from faulted back
// to in_transit (fleet recovered within the grace window).
type OrderFaultedRecoveredEvent struct {
	eventbus.PayloadBase
	OrderID   int64
	EdgeUUID  string
	StationID string
	RobotID   string
}

// GraceExpiredEvent fires when the poller detects a faulted order whose
// grace period has elapsed without fleet recovery. The engine handler
// calls CancelOrder (best-effort) then Fail() for the local terminal transition.
type GraceExpiredEvent struct {
	eventbus.PayloadBase
	OrderID       int64
	VendorOrderID string
}
