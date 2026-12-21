package domain

import (
	"time"

	"shingo/protocol"
)

// Order is a unit of work a station or Core asks for and the fleet
// executes. An Order tracks its source and delivery
// nodes, vendor-side identifiers once dispatched, the carts it carries, and a
// parent/sequence pair for complex orders whose child legs are separate Order
// rows.
//
// StepsJSON is the serialised step list for complex orders; WaitIndex
// marks how many wait segments have been released. The carts the order
// carries are its order_bins rows, one per lift, read with the order
// (Carts); an order has no single "bin" column.
type Order struct {
	ID       int64  `json:"id"`
	EdgeUUID string `json:"edge_uuid"`
	// StationUID is the station that asked for the order, "" when no station
	// did: a Core actor (RequestedBy) or Core itself. RequestedBy is the Core
	// actor that asked, "" when a station did or nobody did. At most one of the
	// two is set: the writers take them from SplitRequester, which gives one or
	// the other, and orders_one_requester refuses both. The orders CHECKs also
	// keep an actor's name out of station_uid and anything else out of
	// requested_by. Requester reads either.
	StationUID    string             `json:"station_uid"`
	RequestedBy   string             `json:"requested_by,omitempty"`
	OrderType     protocol.OrderType `json:"order_type"`
	Status        protocol.Status    `json:"status"`
	Quantity      int64              `json:"quantity"`
	SourceNode    string             `json:"source_node"`
	DeliveryNode  string             `json:"delivery_node"`
	ProcessNode   string             `json:"process_node,omitempty"`
	VendorOrderID string             `json:"vendor_order_id"`
	VendorState   string             `json:"vendor_state"`
	RobotID       string             `json:"robot_id"`
	Priority      int                `json:"priority"`
	PayloadDesc   string             `json:"payload_desc"`
	ErrorDetail   string             `json:"error_detail"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`
	CompletedAt   *time.Time         `json:"completed_at,omitempty"`
	ParentOrderID *int64             `json:"parent_order_id,omitempty"`
	Sequence      int                `json:"sequence"`
	StepsJSON     string             `json:"steps_json,omitempty"`
	// Carts are the order's order_bins rows, one per lift (order_carts.go),
	// read in the order's own statement (orders.SelectCols): every reader that
	// loads the order has them for no further statement.
	Carts       []Cart `json:"carts,omitempty"`
	PayloadCode string `json:"payload_code"`
	WaitIndex   int    `json:"wait_index"`
	// StepsDone is how many steps of the plan the fleet has finished, by
	// position: the block subscriber advances it as each block finishes the
	// plan's next open step (StepsDoneAfter), and the route strip reads where
	// the robot is from it (RouteStops). An order with no stored plan counts
	// its two implied steps, the lift and the drop.
	StepsDone int `json:"steps_done"`
	// Version is orders.version: bumped in the same statement as every write
	// the order's station is told about (status, robot, wait), and carried on
	// what it is told, so the station keeps only the newest. 1 at birth.
	Version int64 `json:"version"`
	// AskedVendorOrderID is orders.asked_vendor_order_id: the vendor order id
	// Core is asking the fleet to create, from the hand until the fleet answers;
	// "" when Core is not asking. Core-only, never on the wire. Read it through
	// the questions in order_ask.go, never beside a raw status test.
	AskedVendorOrderID string `json:"-"`
	// BlockActions is what each block Core sent the fleet for this order is,
	// by block id: protocol.ActionPickup, ActionDropoff, ActionWait, or "" for
	// a block of no step's kind (the turns of an advanced load sequence around
	// its lift). Core's own record, written as the blocks are sent (the
	// fleet's yes and orders.ClaimAppend) and read when one finishes; never on
	// the wire. nil is an order sent before the record existed (the column is
	// NULL): its blocks are read by their binTask names for its whole life.
	BlockActions map[string]string `json:"-"`
	QueueReason  string            `json:"queue_reason,omitempty"`
	// QueueCode is the structured category behind QueueReason — one of the
	// protocol.QueueCode values (waiting_for_material, waiting_for_slot, …).
	// The sentence is written from this code (dispatch.FormatQueueSentence);
	// analytics groups by this column, the operator reads the sentence. Empty
	// on non-queued orders and on pre-schema rows (nullable in the DB). See
	// protocol.AllQueueCodes.
	QueueCode string `json:"queue_code,omitempty"`
	// QueueCause is the engineer-only call-site tag naming WHERE in the dispatch
	// pipeline the wait arose (intake-resolve, swap-hold, dropoff-occupied, …).
	// Engineers group by it when a code trends wrong. It is not on the wire, so
	// no Edge or operator sees it. Empty on non-queued rows.
	QueueCause      string `json:"queue_cause,omitempty"`
	SkipAutoConfirm bool   `json:"skip_auto_confirm"`
	// SiblingOrderUUID is the edge UUID of the paired leg in a coordinated
	// swap — each leg records the other's (both legs carry it on the wire).
	// Each leg's own pointer is written in its birth INSERT (orders.Create), so
	// no failed link step can lose it; a missing back-link is healed on read
	// (Dispatcher.coordinatedPairLegs). It is the whole of what makes a pair a
	// pair at dispatch: it decides whether DispatchPreparedComplex sees one job
	// or two, and a lost link lets both legs dispatch independently, which
	// strands the line. "" for every non-swap order.
	SiblingOrderUUID string `json:"sibling_order_uuid,omitempty"`
	// KeyRoute / KeyTask are the SEER robot-selection hints this order's Edge
	// claim asked for, carried through to fleet.CreateOrderRequest — see that
	// type for the vendor semantics and for why an unresolvable keyRoute point
	// is not a soft failure. They are columns because intake and dispatch are
	// apart in time: a complex order can sit queued long after the request that
	// named its route is gone. Empty on every order no claim configures.
	KeyRoute []string `json:"key_route,omitempty"`
	KeyTask  string   `json:"key_task,omitempty"`
	// SourceIntent says how a plain order sources its bin, one of
	// dispatch.SourceIntent* (a full bin, an empty carrier, the bin at a node,
	// the bin already on the robot's deck), read by the source finder and the
	// scanner in place of the order type. Set once at intake; "" (full) for
	// retrieves and for orders that don't source through the finder.
	SourceIntent string `json:"source_intent,omitempty"`
	// Coordinated is the dispatch-provenance discriminator: true iff the order
	// carries an Edge-authored coordinated (multi-leg) plan and must take the
	// coordinated dispatch tail (role gate + complex reserve/confirm); false for a
	// plain single-transport order. Stamped once at birth: true for a need with
	// a complex spec (dispatch.issue), false (the zero value) for every other.
	// StepsJSON != "" does not say it, since a plain order may carry a plan too.
	// See dispatch.IsCoordinated.
	Coordinated bool `json:"coordinated"`
	// RemainingUOP is the operator's declared release-correction count, carried
	// from intake to the bin claim. It is not a transport property: it is the
	// count an operator declared at a Material-page Release (edge
	// CreateMoveOrderWithUOP → OrderRequest.RemainingUOP) that seeds the bin's
	// manifest sync at claim. The scanner claims with no envelope, so the value
	// rides on the order row. nil = no sync (plain claim); >0 syncs; <=0 clears.
	// Only a move carries it (a retrieve carries none; an empty carrier forces
	// nil). See dispatch.PlanningService.applyTransport.
	RemainingUOP *int `json:"remaining_uop,omitempty"`
	// RemainingUOPLogEra and RemainingUOPLogID are the row of the order's
	// station's log RemainingUOP stands at (protocol.OrderRequest.LogEra and
	// LogID: the Material page's count, written as a row of the Edge's log),
	// kept from intake to the bin claim (dispatch's countRowOf); zero for none.
	RemainingUOPLogEra int64 `json:"-"`
	RemainingUOPLogID  int64 `json:"-"`
	// OriginID is the demand episode this order was created to serve, and
	// OriginClass (one of protocol.OriginClass*) says whether it should have
	// had one. Both are stamped at the create site, and an order created in
	// service of another inherits both; they are never resolved by walking
	// parent_order_id, which is one level deep and set only on a compound's or
	// a clear's legs. OriginClass makes `origin_id IS NULL` answerable: without
	// it that predicate selects every consume-side order, opportunistic stage
	// and admin action beside the lost origins. Only `orphan` is a finding.
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
	// OpenForChildren says a compound parent may still gain children; "sealed"
	// is !OpenForChildren. The two readers that call a reshuffle finished once
	// all its children are terminal (AdvanceCompoundOrder's success arm,
	// AdvanceStuckReshuffleParents) leave an open parent alone, since an open
	// compound's children are all terminal between moves; nothing else that
	// walks the child list should consult it. Named for the exception: the zero
	// value and the column's default are false, sealed, so forgetting reads
	// safe. Its writer is orders.SetCompoundOpen, which no production path calls
	// yet; openness is written, never inherited.
	OpenForChildren bool `json:"open_for_children,omitempty"`
	// RecoversOrderID is set on a Core-minted return order: the order whose
	// bin it takes home, a cancelled or failed one whose bin was on the
	// robot's deck when it ended or set down short of its last drop, or, on
	// the bins page's Return (engine's RecoverCarriedBin), the bin's last order
	// once that order is over. nil on every other order. Written once at
	// creation; the reverse lookup is store.GetOrderRecovering, the newest
	// return of several.
	RecoversOrderID *int64 `json:"recovers_order_id,omitempty"`
	// NamedBinID is the one bin the order is for: a station's move names it as
	// the station read it on the source node (protocol.OrderRequest.BinID), and
	// every order issued for one carrier (dispatch.Need.Cart) stamps it at its
	// issue. The bin hold and claim statements take that bin and no other, and
	// only while it stands on the source node (reservations.NamedBinSQL); once
	// it has left, the order is skipped. nil on every other order. Written once,
	// at its issue.
	NamedBinID *int64 `json:"named_bin_id,omitempty"`

	// StationUnaware is true when the station named on the order has no row for
	// it: the station did not send it and it does not project there. Acquiring
	// and every order-channel sender read it and tell such an order's station
	// nothing about it. Named for the exception, like OpenForChildren: the zero
	// value and the column's default are false, which is every door that does
	// not write it. The issue (dispatch.issue) writes it from its need: true for
	// a Core-born order whose station has no row for it.
	StationUnaware bool `json:"station_unaware,omitempty"`

	// ProjectsToStationUID is the station a station-unaware order projects to,
	// and what it projects there is its material notices alone: order.delivered and
	// data.transit.bin_picked_up, which bind the bin at a node that station's
	// Edge models (a stage-2 pull's window), and its landing's address. A dig's
	// retrieve leg projects to its parent's requester and its notices name the
	// parent, the station's order (engine materialNotice); a dig leg that only
	// moves a blocker projects to nobody (dispatch legProjects). Blank projects to
	// nobody, and such an order sends no station anything. Unread for a
	// station-known order, which sends to its requester (station or Core actor).
	// Written by the issue (dispatch.issue) from its need's Projects.
	ProjectsToStationUID string `json:"projects_to_station_uid,omitempty"`

	// Plan is the planner's pick, written at birth by a door that picks before
	// its INSERT and does not hold the bin (the wire door). Acquiring reads it
	// in place of a second pick and re-finds only when the plan no longer
	// stands. nil when no bin was found at birth, and for an order born holding
	// its bin (NamedBinID).
	Plan *PlannedPick `json:"plan,omitempty"`

	// Want is the height an empty is wanted at, as the station stated it on its
	// request (protocol.OrderRequest.Want): none for every order whose
	// asker stated none, which is nearly all of them. A stated want is exact:
	// the finder takes that height or waits (plan.Need.Exact). Written once, at
	// its issue.
	Want Height `json:"want,omitzero"`
}

// PlannedPick is a bin the planner chose and the bin row as it saw it. The row
// fields are the plan's premises: acquiring takes the planned bin only while
// the bin still stands at Node with this payload, status and manifest flag.
type PlannedPick struct {
	BinID     int64  `json:"bin_id"`
	Node      string `json:"node"`
	Payload   string `json:"payload"`
	Status    string `json:"status"`
	Confirmed bool   `json:"manifest_confirmed"`
}

// OrderFilter is the query for a filtered, paged order list. It lives in
// domain rather than store/orders for the reason TelemetryFilter does: the
// handler parses HTTP parameters into it and hands it through the service, so
// it is the contract between the two, not a persistence detail.
type OrderFilter struct {
	Statuses   []string   // status IN (...); empty = any status
	ActiveOnly bool       // non-terminal statuses only
	IDs        []int64    // id IN (...); empty = any id
	Search     string     // case-insensitive substring over the fields the board prints
	StationID  string     // a requester: station_uid, or the Core actor in requested_by; empty = all
	Since      *time.Time // created_at >= since
	Limit      int        // max rows; 0 = default 100
	NoLimit    bool       // every matching row (Limit and Offset ignored)
	Offset     int        // pagination offset
}
