package fulfillment

import (
	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Dispatcher is the dispatch surface the scanner depends on, declared
// consumer-side: *dispatch.Dispatcher satisfies it, and the package's tests
// stub it (stubDispatcher, recordingDispatcher). The scanner calls every
// method but DispatchDirect and ReleaseLanesForOrder, which nothing in this
// package calls.
type Dispatcher interface {
	DispatchDirect(order *orders.Order, sourceNode, destNode *nodes.Node) (string, error)

	// DispatchPreparedComplex acquires a coordinated order, its steps already
	// resolved on the row: it takes the hand and asks the fleet, whose yes
	// writes `dispatched`, and a pair's leader takes both legs. A refusal it can
	// wait out writes the cause and returns an error, leaving the order
	// acquiring for the scanner to park; a fleet refusal is demoted
	// (DemoteAfterFleetRefusal); what it cannot wait out (a malformed plan, a
	// structural source, a partner refused at intake) fails the order. An error
	// is for the scanner's log; nil is a dispatch, or no-op on an order no longer
	// acquiring.
	DispatchPreparedComplex(order *orders.Order) error

	// WaitLines is what each waiting order's per-pass lines last said
	// (dispatch.WaitLines). The scanner says its own line through it, and each
	// pass keeps it to the orders the pass lists. Nil says every line.
	WaitLines() *dispatch.WaitLines

	// ReserveStorageDropoff holds a plain order's destination before the hand: a
	// drop one carrier's at a time (a storage slot, a loader window) is held soft
	// so two plain orders do not drop into one slot; a line or consume point is a
	// no-op. Owner-idempotent. It also settles the destination (a group resolved
	// to a child, a store re-aimed off a dug lane, both rewriting
	// order.DeliveryNode), so the returned Node is where the order goes. Refused
	// means the slot is not the order's yet: the scanner parks under its Cause,
	// keeping its bin (dispatch.StorageDropoff).
	ReserveStorageDropoff(order *orders.Order) dispatch.StorageDropoff

	// BackToGroupOnSlotBlock sends a plain order the gate parks on a filled or
	// claimed slot (the gate's block) back to the group Core chose that slot
	// from, rewriting order.DeliveryNode, and returns the group; "" leaves the
	// order parked.
	BackToGroupOnSlotBlock(order *orders.Order, block dispatch.CapacityBlock) string

	// ChooseWindowPush asks the one chooser of a push shaped like an unloader's
	// (plan.Planner.ChoosePush), and returns the cart it read so the gate reads it no
	// more. ReserveChosenPush settles the slot it chose, as ReserveStorageDropoff
	// settles one it resolves.
	ChooseWindowPush(order *orders.Order, group *nodes.Node, refused plan.PushRefusals) (plan.PushChoice, binresolver.BinTypeStatement)
	ReserveChosenPush(order *orders.Order, slot *nodes.Node) dispatch.StorageDropoff

	// DispatchHand takes the order's whole hand (the slot if a storage dropoff,
	// the soft-held bin, the lane mouths, the occupancy and the ask) in one
	// transaction, then asks the fleet, whose yes writes `dispatched`. A
	// *dispatch.HandRefusal means nothing is held: park under its cause.
	DispatchHand(order *orders.Order, binID int64, sourceNode, destNode *nodes.Node) (string, error)

	// DropStoredPlan takes the plan an earlier try stored off a plain order that
	// has lost the bin it was for.
	DropStoredPlan(order *orders.Order) error

	// AdmitLanesForOrder is the lane admission verdict with no row written; the
	// mouth rows are part of the hand (DispatchHand).
	AdmitLanesForOrder(order *orders.Order, sourceNode, destNode *nodes.Node, kind dispatch.EntryKind) (admitted bool, cause dispatch.QueueCause, laneName string, err error)

	// ReleaseLanesForOrder drops all of an order's lane mouth holds.
	ReleaseLanesForOrder(orderID int64) error

	// SkipOrder ends an order as skipped — the work was never needed — and tells
	// its station (lifecycle.Skip, EventOrderSkipped). The scanner calls it for
	// a move whose named bin has left its source (reservations.ErrNotTheNamedBin).
	SkipOrder(order *orders.Order, code, detail string)

	// DemoteAfterFleetRefusal is the one door every fleet refusal goes through:
	// armor off, paper demoted confirmed→pending, the order's cart rows kept, and
	// back to `queued` under the cause the caller names, which it requires
	// (dispatch.Dispatcher.DemoteAfterFleetRefusal holds the clauses). The
	// scanner names the wait and releases nothing of its own.
	DemoteAfterFleetRefusal(order *orders.Order, refusal error, code protocol.QueueCode, cause dispatch.QueueCause, params dispatch.QueueParams)

	// PlanBuriedReshuffle plans the reshuffle compound for a source that resolved
	// buried, making the order its own compound parent (→ reshuffling). It is on
	// this surface because the scanner is the one reshuffle planner: a door hands
	// it a buried pick, a waiting order's lane can be buried by a later store,
	// and the scanner is what asks the order again. The capacity gate is cleared
	// first: the compound carries the delivery leg. dispatch.ErrReshuffleWait
	// means requeue and retry, dispatch.ErrParentGone that the order ended;
	// anything else is structural and fails the order.
	PlanBuriedReshuffle(order *orders.Order, buried *dispatch.BuriedError) error

	// PostFindHook fires between the scanner's find and its soft reserve: a
	// no-op in production; concurrency tests install one
	// (Dispatcher.SetPostFindHook) to make a claim race deterministic. The
	// scanner is the one claimer, so that window is here, not at intake.
	PostFindHook()
}

// Lifecycle is the lifecycle surface the scanner depends on, declared
// consumer-side: *dispatch.LifecycleService satisfies it. Park is the one
// transition the scanner writes: an order it asked and could not dispatch
// moves `pending → queued` under the cause its arm wrote. Acquiring writes no
// status of its own; the fleet's yes writes `dispatched`.
type Lifecycle interface {
	Park(ord *orders.Order, actor string) error
}

// BinFinder is the source-finding surface the scanner depends on: the one
// SourceFinder intake planning and the scanner's replay both route through
// (docs/order-builder-dispatch.md, "One SourceFinder behind both paths").
// *dispatch.SourceFinder satisfies it. The finder claims and transitions
// nothing; the scanner keeps the hold and the dispatch.
type BinFinder interface {
	FindSource(order *orders.Order, intent dispatch.Intent) dispatch.SourceResult
}

// Claimer is the soft hold the scanner takes on a source bin while its order
// waits, a pending reservation (docs/reservations.md, "The one rule: soft until
// complete"); the hand (Dispatcher.DispatchHand) makes it hard.
// *service.BinManifestService satisfies it, and the tests' fakeStore stubs it.
type Claimer interface {
	// ReserveForDispatchAndPoint places a pending reservation on binID for
	// orderID and points the order at the bin in the same statement. A lost race
	// returns reservations.ErrReservationConflict, and the scanner parks the
	// order under waiting_for_material; reservations.ErrOwnerEnded and
	// ErrNotTheNamedBin come back as themselves.
	ReserveForDispatchAndPoint(binID, orderID int64) error
}

// Compile-time checks that the concrete dispatch types satisfy the
// consumer-side interfaces. If dispatch drops or renames a method, the
// assertion catches it before a build failure elsewhere.
var (
	_ Dispatcher = (*dispatch.Dispatcher)(nil)
	_ BinFinder  = (*dispatch.SourceFinder)(nil)
	_ Lifecycle  = (*dispatch.LifecycleService)(nil)
)
