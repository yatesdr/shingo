package domain

import (
	"time"

	"shingo/protocol"
)

// Order is the edge-side material order. Distinct from
// shingocore/domain.Order: this row tracks the edge's view of a
// material movement (waybill, ETA, count confirmation, stage expiry)
// against a process node, and joins to Process/Station names for
// HMI rendering. The fleet/Core round trip writes back the
// VendorOrderID into WaybillID once Core dispatches.
type Order struct {
	ID             int64              `json:"id"`
	UUID           string             `json:"uuid"`
	OrderType      protocol.OrderType `json:"order_type"`
	Status         protocol.Status    `json:"status"`
	ProcessNodeID  *int64             `json:"process_node_id,omitempty"`
	RetrieveEmpty  bool               `json:"retrieve_empty"`
	Quantity       int64              `json:"quantity"`
	DeliveryNode   string             `json:"delivery_node"`
	StagingNode    string             `json:"staging_node"`
	SourceNode     string             `json:"source_node"`
	WaybillID      *string            `json:"waybill_id"`
	FinalCount     *int64             `json:"final_count"`
	CountConfirmed bool               `json:"count_confirmed"`
	ETA            *string            `json:"eta"`
	AutoConfirm    bool               `json:"auto_confirm"`
	StagedExpireAt *time.Time         `json:"staged_expire_at,omitempty"`
	// Want is the height the empty is wanted at, as this Edge stated it on the
	// order's request (protocol.OrderRequest.Want): none for every order but
	// SEND BACK's pull, which states tops & bottoms only and is known by it
	// (SendBackOrders). A projection never writes it.
	Want protocol.Height `json:"want,omitzero"`
	// RobotID is the robot Core assigned, from the waybill and from any
	// order.update that names one (orders.robot_id). "" until Core names one.
	// An empty robot on the wire is absent, never a clear, so a robot Core
	// later stops holding (a re-handover resets Core's copy) stays here until
	// Core names the next one.
	RobotID string `json:"robot_id"`
	// BinID is Core's ID for the bin of this order, from OrderDelivered. Nil for
	// a multi-bin order, and from an older Core that does not send it, when the
	// Edge emits no bin delta. PLC tick attribution reads runtime.ActiveBinID
	// (Engine.binAtNode), not this.
	BinID *int64 `json:"bin_id,omitempty"`
	// DeliveredDest is the Core node order.delivered says the order's bin rests
	// at (protocol.OrderDelivered.BinDestNode; orders.delivered_dest), "" when
	// it named none; nil until that message has come. Core's delivered and it
	// run a delivery's follow-ons, whichever comes second.
	DeliveredDest *string `json:"-"`
	PayloadCode   string  `json:"payload_code"`
	// PayloadDesc is the human sentence behind PayloadCode, what a robot is
	// coming for, from Core's projection. Blank is ordinary (an Edge-authored
	// order has none) and renders as nothing.
	PayloadDesc string `json:"payload_desc"`
	// SiblingOrderID is the id of the paired order in a two-robot swap (supply
	// and evac): a durable link, so the supply guard and the release gate do not
	// depend on the runtime slot pointers a cancel or a non-success terminal can
	// drop before the release. Nil for an unpaired order.
	SiblingOrderID *int64 `json:"sibling_order_id,omitempty"`
	// QueueReason is Core's last blocking signal for this order (Core's
	// orders.queue_reason, by the OrderUpdate push); the station renders it as
	// "IN QUEUE: <reason>". Non-empty only while the order waits: the Edge's
	// messaging.EdgeHandler.HandleOrderUpdate clears it on any push that is not
	// waiting. PIN: TestHandleOrderUpdate_ClearsQueueReasonOnceMoving.
	QueueReason string `json:"queue_reason"`
	// QueueCode is the structured category behind QueueReason (Core's
	// orders.queue_code), one of protocol.QueueCode; empty on an order not
	// queued. The Edge stores it and nothing branches on it yet: the display
	// renders the sentence. Cause does not leave Core.
	QueueCode string `json:"queue_code"`
	// FaultSince, FaultDeadline and FaultNoticeAfterS are the fault clock from
	// Core (the OrderUpdate push and the boot snapshot), so the board can say
	// "Replanning · 14 s" or "Fault · cannot replan · 3m 12s · gives up in 41m".
	// Non-nil only while the status is faulted: HandleOrderUpdate clears them
	// for any other status, from the status, not from a pushed empty value.
	// FaultNoticeAfterS is Core's replan-or-fault threshold when the fault was
	// pushed, so a retuned number does not reclassify a row in flight; 0 is an
	// older Core that sent none, and the board renders Core's sentence as is.
	// PIN: TestHandleOrderUpdate_ClearsTheFaultClockOnceMoving,
	// TestHandleOrderUpdate_FaultedWithNoClockFromAnOlderCore.
	FaultSince        *time.Time `json:"fault_since,omitempty"`
	FaultDeadline     *time.Time `json:"fault_deadline,omitempty"`
	FaultNoticeAfterS int        `json:"fault_notice_after_s,omitempty"`
	// FaultRef is the fleet's reason, mirrored from Core. Nil when the fleet
	// gave none, which is the common case. The REFERENCE is stored rather than
	// the rendered sentence so the board can re-render as its clock crosses the
	// threshold, using protocol.FormatFaultSentence — the same function Core
	// renders with.
	FaultRef *protocol.TermRef `json:"fault_ref,omitempty"`
	// AuthoredBy says who decided this order should exist: "edge" (this Edge
	// created it and sent it up) or "core" (Core created it and pushed the row
	// down as a projection); a row from before the column reads "edge". The idle
	// rule sends back only rows this Edge authored (engine parkedLeg,
	// storeorders.AuthoredByEdge), since Core refuses to cancel a leg it built;
	// otherwise it labels the board.
	AuthoredBy string `json:"authored_by"`
	// OriginID and OriginClass are the demand attribution on the order: which
	// demand episode it belongs to, and what kind of demand that is. A projected
	// row carries what Core stamped; an order this Edge created carries the
	// episode this station minted, in the same INSERT (store/orders.Create), and
	// AuthoredBy tells the two apart. Nothing branches on them; they label the
	// board. Blank means not recorded, never "no episode" (a no_demand order
	// says that with its class and an empty id), so a projection carrying blank
	// leaves a stored value standing.
	OriginID    string `json:"origin_id"`
	OriginClass string `json:"origin_class"`
	// LaneHeld reports that this order is parked on a wait Core owns, a lane
	// gate, not one the station owns. Derived, never stored, in the query beside
	// the row: an order is lane-held exactly when it is staged and carries no
	// Edge-authored step plan, since a station wait exists only in a plan this
	// Edge wrote and a plan-less waybill has no Wait block, so only Core's lane
	// gate parks it. It removes a control, not information: the tile shows the
	// order, and only RELEASE goes, which Core would refuse anyway
	// (Dispatcher.HandleOrderRelease).
	LaneHeld bool `json:"lane_held"`
	// StationWait is Core's number for the station wait this order was last
	// staged at (protocol.OrderStaged.StationWait): its ordinal among the
	// plan's station waits, which Core and the Edge count alike. Nil until a
	// Core that reports it has staged the order, and at a wait Core releases.
	StationWait *int `json:"station_wait,omitempty"`
	// WaitKind is the kind of that wait (protocol.WaitKindStation, or a Core
	// kind: WaitKindLane, WaitKindVacate, WaitKindTurn, as
	// protocol.IsCoreWaitKind says); "" until a Core that reports it has staged
	// the order.
	WaitKind string `json:"wait_kind,omitempty"`
	// ReleaseFacts is the leg's static release facts as stored
	// (orders.release_facts, release.Facts JSON): computed from its steps when
	// this Edge created it. "" for an order with no Edge-authored steps and for
	// rows older than the column; the release loader computes those from the
	// steps.
	ReleaseFacts string `json:"-"`
	// ReleaseIntent is the release layer's intent for this leg
	// (orders.release_intent, release.Intent JSON); "" when none.
	ReleaseIntent string `json:"-"`
	// ReleaseHeld is the last hold or rejection sentence for this leg's
	// release, which the position's panel shows; "" when none.
	ReleaseHeld string `json:"release_held,omitempty"`
	// ReleaseSent: the order stands staged at a station wait and this station's
	// release for that wait has gone out (release.ReleasedFromWait), or Core's
	// changeover act took the wait to send it home (SentHome). A Core that
	// versions its orders keeps a released leg staged until its robot moves, so
	// the board reads this to drop RELEASE at the tap and say the release went
	// out. Set when the row is read.
	ReleaseSent bool `json:"release_sent,omitempty"`
	// ReleaseWaits: the order stands staged at a station wait, a person has
	// released it there, and the release waits to go
	// (release.KeptWhereItStands): RELEASE is not offered again, and the tile
	// says what it waits on (ReleaseHeld). Set when the row is read.
	ReleaseWaits bool `json:"release_waits,omitempty"`
	// SentHome: Core's changeover act sends the leg home with its bins
	// (release.Facts.SentHome); the station says it is going home, not
	// that it arrived. Set when the row is read.
	SentHome bool `json:"sent_home,omitempty"`
	// ReleaseUnsettled: the release went out and Core holds it while it asks
	// the fleet whether it took the segment (release.Unsettled); the board
	// says the release waits on the robot system. Set when the row is read.
	ReleaseUnsettled bool `json:"release_unsettled,omitempty"`
	// CancelIntent is the cancel this station asked Core for and Core has not
	// ended (orders.cancel_intent, CancelIntent JSON); "" when none.
	CancelIntent string `json:"-"`
	// CancelSent: the order is live and this station's cancel of it is out,
	// unanswered (CancelIntent.Unanswered). The row keeps Core's status until
	// Core's word ends it; the Orders page and the station say "Cancel sent".
	// Set when the row is read.
	CancelSent bool `json:"cancel_sent,omitempty"`
	// CancelSentAt is when that cancel was asked, for the Orders page's clock;
	// nil unless CancelSent.
	CancelSentAt *time.Time `json:"-"`
	// CancelRefused is Core's sentence when it answered that it cannot cancel
	// the live order (CancelIntent.Refused); "" otherwise. Set when the row is
	// read.
	CancelRefused string `json:"cancel_refused,omitempty"`
	// StagedAt is the engine's clock when this Edge last mirrored the order to
	// staged (its robot parked); nil until then (orders.staged_at). The idle
	// rule's hour does not start before it.
	StagedAt *time.Time `json:"-"`
	// CoreVersion is the version of the last word of Core's this Edge applied to
	// the order (protocol.OrderUpdate.Version; orders.core_version). 0 means none
	// yet: an order an older Core holds, or one no versioned word has reached.
	CoreVersion int64 `json:"-"`
	// DepartedAt is when this leg stopped being its cell's business: it has
	// left the cell's nodes (CellLeftAt) and its placement at the line is
	// recorded. A departed leg is still a live order. Nil means it still works
	// the cell, for good on a leg whose last cell step is its final step
	// (terminal covers that). Derived from steps_json against the claim's cell
	// set, never from claim.SwapMode (engine/leg_departure.go; the readers are
	// on docs/order-lifecycle.md, "Departed legs and cell-done").
	DepartedAt *time.Time `json:"departed_at,omitempty"`
	// CellLeftAt is when the fleet confirmed the last step of this leg's plan
	// whose node is in the claim's cell set: the robot has left the cell's
	// nodes. It is half of departure, because single_robot leaves the cell's
	// nodes one step after placing a bin on the line and before that placement
	// is recorded. Not on the wire: its reader is Engine.settleCellPlacement.
	CellLeftAt *time.Time `json:"-"`
	// StepsJSON is the leg's step plan as stored (orders.steps_json, the
	// protocol.ComplexOrderStep list this Edge authored): read for the board's
	// destination and source lines, whose dropoff and pickup steps name where
	// a leg goes when its endpoint columns do not (a swap's two legs carry
	// both blank on the wire; Core fills its own orders'). Not serialised: the
	// station's JSON carries the computed destination, delivers_here,
	// delivers_empty and source instead.
	StepsJSON string `json:"-"`
	// Departed is DepartedAt != nil, rendered for the HMI so the station card
	// can filter without parsing a timestamp. Set by the scan helpers beside
	// DepartedAt so the two cannot disagree.
	Departed bool `json:"departed"`
	// Elsewhere: the order is for another of the line's positions (a keep-staged
	// spot's refill or take-home), so it holds none of the line's buttons. Set on
	// a station's tile (StationService); stored nowhere.
	Elsewhere bool      `json:"-"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Joined fields
	ProcessName     string `json:"process_name"`
	ProcessNodeName string `json:"process_node_name"`
	StationName     string `json:"station_name"`
}

// AwaitsCore reports whether this Edge made the order and Core has not taken
// it: no versioned word of Core's has reached the row, and it still reads the
// status the Edge itself gave it when it was sent. Its message is saved and
// goes up when Core answers; no robot has it. An older Core's ack moves the
// status, so its orders are read alike. A row Core made is Core's from birth.
// PIN: TestOrder_AwaitsCore
func (o *Order) AwaitsCore() bool {
	return o.CoreVersion == 0 && o.AuthoredBy != authoredByCore &&
		(o.Status == protocol.StatusPending || o.Status == protocol.StatusSubmitted)
}

// authoredByCore is AuthoredBy on a row Core made (the store's
// UpsertProjection).
const authoredByCore = "core"

// OrderHistory is one row in the edge order_history table — a status-
// change audit trail for a single edge Order. Note this differs from
// the core OrderHistory in that it captures both old and new status
// (the edge transition machine reports both directions).
type OrderHistory struct {
	ID        int64           `json:"id"`
	OrderID   int64           `json:"order_id"`
	OldStatus protocol.Status `json:"old_status"`
	NewStatus protocol.Status `json:"new_status"`
	Detail    string          `json:"detail"`
	CreatedAt time.Time       `json:"created_at"`
}
