package domain

import (
	"time"

	"shingo/protocol"
)

// Order is a unit of work produced by the edge-station protocol and
// executed by the fleet. An Order tracks its source and delivery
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
	// two should be set: the writers take them from SplitRequester, which gives
	// one or the other. v185's CHECKs keep an actor's name out of station_uid
	// and anything else out of requested_by; no CHECK forbids both being set.
	// Requester reads either.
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
	// The sentence is generated FROM this code by the dispatch formatter, so the
	// two never drift; analytics groups by this column, the operator reads the
	// sentence. Empty on non-queued orders and on pre-schema rows (nullable in
	// the DB). See protocol.AllQueueCodes.
	QueueCode string `json:"queue_code,omitempty"`
	// QueueCause is the engineer-only call-site tag naming WHERE in the dispatch
	// pipeline the wait arose (intake-resolve, swap-hold, dropoff-occupied, …).
	// Operators never see it; engineers group by it when a code trends wrong.
	// Stays Core-side — never crosses the wire to Edge. Empty on non-queued rows.
	QueueCause      string `json:"queue_cause,omitempty"`
	SkipAutoConfirm bool   `json:"skip_auto_confirm"`
	// SiblingOrderUUID is the edge UUID of the paired leg in a coordinated
	// swap — each leg records the other's (both legs carry it on the wire).
	// Written ATOMICALLY in the CreateOrder INSERT so the link can never be
	// lost by a failed post-create link step.
	//
	// IT IS THE WHOLE OF WHAT MAKES A PAIR A PAIR at dispatch. It used to arm a
	// hold that parked the evac until its supply claimed; that hold is gone and
	// this pointer now decides whether DispatchPreparedComplex sees one job or
	// two (complex_pair.go). A lost link no longer disarms a guard — it lets both
	// legs dispatch independently, which is the ALN_003 line-strand by a
	// different route. "" for every non-swap order.
	SiblingOrderUUID string `json:"sibling_order_uuid,omitempty"`
	// KeyRoute / KeyTask are the SEER robot-selection hints this order's Edge
	// claim asked for, carried through to fleet.CreateOrderRequest — see that
	// type for the vendor semantics and for why an unresolvable keyRoute point
	// is not a soft failure.
	//
	// Columns rather than request-scoped values because intake and dispatch
	// are separated by time: a complex order can sit queued for a sibling, a
	// lane or a slot long after the request that named its route is gone.
	//
	// Empty on every order until a claim configures one, which is exactly the
	// behaviour before they existed.
	KeyRoute []string `json:"key_route,omitempty"`
	KeyTask  string   `json:"key_task,omitempty"`
	// SourceIntent classifies how a plain order sources its bin (full / empty /
	// node-local) — the Stage-4 data home replacing the OrderType reads in the
	// source finder + scanner. Set once at intake; "" (full) for retrieves and
	// for orders that don't source through the finder. See dispatch.SourceIntent*.
	SourceIntent string `json:"source_intent,omitempty"`
	// Coordinated is the dispatch-provenance discriminator: true iff the order
	// carries an Edge-authored coordinated (multi-leg) plan and must take the
	// coordinated dispatch tail (role gate + complex reserve/confirm); false for a
	// plain single-transport order. Stamped ONCE at Core intake — complex intake
	// stamps true, every other intake stamps false (the zero value). It REPLACES
	// the StepsJSON != "" heuristic IsCoordinated used, which becomes unsound once
	// simple plans persist to StepsJSON. See dispatch.IsCoordinated.
	Coordinated bool `json:"coordinated"`
	// RemainingUOP is the operator's declared release-correction count, carried
	// from intake to the bin claim. It is NOT a transport property — it is the
	// count an operator declared at a Material-page Release (edge
	// CreateMoveOrderWithUOP → OrderRequest.RemainingUOP) that seeds the bin's
	// manifest sync at claim. The claim-move from intake to the scanner, which has
	// no envelope, means the value rides on the order row. nil = no sync (plain
	// claim); >0 syncs; <=0 clears. In practice only a move carries it (retrieve
	// carries none; an empty carrier forces nil). Bridge field: the unified-create
	// follow-up carries the count in the persisted plan and this retires. See
	// dispatch.planTransport.
	RemainingUOP *int `json:"remaining_uop,omitempty"`
	// OriginID is the demand episode this order was created to serve, and
	// OriginClass says whether it should have had one. STAMPED FORWARD at the
	// create site, never resolved by walking parent_order_id: that column is
	// written in exactly one place in all of shingo-core (dispatch/compound.go),
	// is one level deep, and the synthetic restore parent sets none at all — so a
	// read-time walk dead-ends at exactly the boundary the rule exists to cross.
	//
	// An order created in service of another order inherits its origin AND its
	// class. sibling_order_uuid is the precedent: a durable forward link written
	// with the row rather than reconstructed on read.
	//
	// OriginClass is one of protocol.OriginClass* and is what makes
	// `origin_id IS NULL` answerable — without it that predicate selects every
	// consume-side order, every opportunistic stage and every admin action, with
	// the actual lost origins buried in there. Only `orphan` is a finding.
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
	// OpenForChildren says a compound parent may still gain children.
	// SEALED is exactly !OpenForChildren -- "sealed" is the concept's name
	// everywhere else (SealDigGroup, the two-holds work order, the design's
	// join and fold sections), and this is the field that carries it, so a
	// grep for "sealed" arrives here.
	//
	// Two readers decide a reshuffle is FINISHED from "all its children are
	// terminal" -- AdvanceCompoundOrder's success arm and
	// AdvanceStuckReshuffleParents. That inference is sound only while every
	// child exists up front, which is true today and stops being true under the
	// fold, where all-terminal is the ordinary state BETWEEN moves. Everything
	// else that walks the child list is asking a different question ("is
	// anything running right now", "is this one child live") and must not
	// consult this.
	//
	// NAMED FOR THE EXCEPTION ON PURPOSE. The zero value of this struct is
	// false, the column's default is false, and both mean SEALED -- so the safe
	// reading is what you get by forgetting, in Go and in Postgres alike. A
	// `Sealed bool` field would have zero-valued to "open" and disagreed with
	// its own column. Openness is never inherited; it is written.
	OpenForChildren bool `json:"open_for_children,omitempty"`
	// RecoversOrderID is set on a Core-minted return order: the cancelled
	// order whose bin was still on the robot's deck when it was cancelled, and
	// which this order carries back. nil on every other order. Written once at
	// creation; the reverse lookup is store.GetOrderRecovering.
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
	// it: the station did not send it and it does not project there (v4 §2.5; the
	// orc's Stop 1 ruling, 2026-09-26). Acquiring and every order-channel sender
	// read it and send such an order's station nothing about it, and it is the
	// only kind of order that takes pending -> dispatched before C1.
	//
	// NAMED FOR THE EXCEPTION, like OpenForChildren: the zero value and the
	// column's default are false, which is every order before B2 and every door
	// that does not write it. The issue (dispatch.issue) writes it from its need:
	// true for a Core-born order whose station has no row for it.
	StationUnaware bool `json:"station_unaware,omitempty"`

	// ProjectsToStationUID is the station a station-unaware order projects to,
	// and what it projects there is its material notices alone: order.delivered and
	// data.transit.bin_picked_up, which bind the bin at a node that station's
	// Edge models (a stage-2 pull's window), and its landing's address. A dig's
	// retrieve leg projects to its parent's requester and its notices name the
	// parent, the station's order (engine materialNotice); a dig leg that only
	// moves a blocker projects to nobody (dispatch legProjects). Blank projects to
	// nobody, and such an order sends no station anything (the orc's ruling on
	// Stop 1, v4 §2.5).
	// Unread for a station-known order, which sends to its requester (station or
	// Core actor) as it always did. Written by the issue (dispatch.issue) from its need's Projects.
	ProjectsToStationUID string `json:"projects_to_station_uid,omitempty"`

	// Plan is the planner's pick, written at birth by a door that picks before
	// its INSERT and does not hold the bin (the wire door, v147). Acquiring reads
	// it in place of a second pick and re-finds only when the plan no longer
	// stands (SYNTH F4). nil when no bin was found at birth, and for a door that
	// holds its bin from birth (BinID).
	Plan *PlannedPick `json:"plan,omitempty"`

	// Want is the height an empty is wanted at, as the station stated it on its
	// request (protocol.OrderRequest.Want, v166): none for every order whose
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
