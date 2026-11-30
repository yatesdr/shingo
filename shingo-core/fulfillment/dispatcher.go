package fulfillment

import (
	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Dispatcher is the narrow dispatch surface the scanner depends on.
//
// Declared consumer-side so *dispatch.Dispatcher satisfies it for
// free (structural). The scanner only exercises DispatchDirect on
// the happy path; narrowing the interface lets scanner_test.go
// stub dispatch with a one-method fake, which closes the coverage
// gap the old lines-14–31 scope note called out.
type Dispatcher interface {
	DispatchDirect(order *orders.Order, sourceNode, destNode *nodes.Node) (string, error)

	// DispatchPreparedComplex is the scanner's entrypoint for complex orders
	// born through HandleComplexOrderRequest. The dispatcher already has the
	// resolved steps stored on the order (StepsJSON); this call claims bins,
	// takes the order to `dispatched` in its hand, and ships blocks to the
	// fleet, or writes the cause it waits under.
	//
	// On failure, the dispatcher transitions the order to terminal
	// `failed` (via lifecycle.Fail) and emits EventOrderFailed —
	// scanner doesn't need to do recovery here. The error return lets
	// the scanner log + skip; it's not actionable beyond that.
	DispatchPreparedComplex(order *orders.Order) error

	// WaitLines is what each waiting order's per-pass lines last said
	// (dispatch.WaitLines). The scanner says its own line through it, and each
	// pass keeps it to the orders the pass lists. Nil says every line.
	WaitLines() *dispatch.WaitLines

	// ReserveStorageDropoff node-drives the plain-path destination-slot reserve
	// (reserve-only) before the fleet dispatch: if the dropoff is a concrete
	// storage slot it is reserved so two plain orders never drop into the same
	// slot (#115/#117, generalized in Stage 3 from store to every plain family);
	// a no-op for lines/consume points. A non-nil error means the slot is not
	// (yet) ours — the scanner requeues, keeping the bin, and re-attempts next
	// tick. Owner-idempotent.
	//
	// It also SETTLES the destination — resolving a synthetic group to a child and
	// re-aiming off a dug lane both rewrite order.DeliveryNode — so the returned
	// node, not one the caller read earlier, is where the order is going. Nil
	// error ⇒ non-nil node.
	ReserveStorageDropoff(order *orders.Order) dispatch.StorageDropoff

	// ChooseWindowPush asks the one chooser of a push shaped like an unloader's
	// (plan.Planner.ChoosePush), and returns the cart it read so the gate reads it no
	// more. ReserveChosenPush settles the slot it chose, as ReserveStorageDropoff
	// settles one it resolves.
	ChooseWindowPush(order *orders.Order, group *nodes.Node, refused plan.PushRefusals) (plan.PushChoice, binresolver.BinTypeStatement)
	ReserveChosenPush(order *orders.Order, slot *nodes.Node) dispatch.StorageDropoff

	// DispatchHand takes the order's whole hand — the slot (if a storage
	// dropoff), the soft-held bin, the lane mouths, the occupancy and the
	// `dispatched` status — in one transaction, then asks the fleet. A
	// *dispatch.HandRefusal means nothing is held: park under its cause.
	DispatchHand(order *orders.Order, binID int64, sourceNode, destNode *nodes.Node) (string, error)

	// AdmitLanesForOrder is the lane admission verdict (P4) with no row written;
	// the mouth rows are part of the hand (DispatchHand).
	AdmitLanesForOrder(order *orders.Order, sourceNode, destNode *nodes.Node, kind dispatch.EntryKind) (admitted bool, cause dispatch.QueueCause, laneName string, err error)

	// ReleaseLanesForOrder drops all of an order's lane mouth holds.
	ReleaseLanesForOrder(orderID int64) error

	// SkipOrder ends an order as skipped — the work was never needed — and tells
	// its station (lifecycle.Skip, EventOrderSkipped). The scanner calls it for
	// a move whose named bin has left its source (reservations.ErrNotTheNamedBin).
	SkipOrder(order *orders.Order, code, detail string)

	// DemoteAfterFleetRefusal is the ONE door every fleet refusal goes through —
	// armor off, paper demoted confirmed→pending, the order's cart rows kept,
	// back to `queued` under the caller's cause (which it requires). See dispatch/dispatcher.go for
	// the ruling and the clauses; the scanner's part is only to name the wait.
	//
	// The scanner used to release the claim and the lanes here itself, through a
	// primitive that also deleted the reservations — the pointer wedge. It carries
	// no release logic of its own now, which is the point of there being a door.
	DemoteAfterFleetRefusal(order *orders.Order, refusal error, code protocol.QueueCode, cause dispatch.QueueCause, params dispatch.QueueParams)

	// PlanBuriedReshuffle plans the reshuffle compound for a source that resolved
	// BURIED on replay, making the order its own compound parent (→ reshuffling).
	//
	// This is on the scanner's surface because the scanner is the one reshuffle
	// planner: a door hands it a buried pick, and a waiting order's lane can be
	// buried by a later store while it waits, and the scanner is the only thing
	// that looks at the order again. The scanner must clear the dropoff gate first — the
	// compound carries the delivery leg, so planning one commits the delivery.
	//
	// A transient error (lane locked by another reshuffle) means requeue and retry;
	// anything else is structural and fails the order.
	PlanBuriedReshuffle(order *orders.Order, buried *dispatch.BuriedError) error

	// PostFindHook fires between the scanner's Find and Claim. A no-op in
	// production (nil hook); concurrency tests install one via
	// Dispatcher.SetPostFindHook to make a claim race deterministic. It lives on
	// this interface because the claim-move made the scanner the single claimer,
	// so the find→claim window it guards is here, not at intake.
	PostFindHook()
}

// Lifecycle is the narrow lifecycle surface the scanner depends on.
//
// Declared consumer-side so *dispatch.LifecycleService satisfies it for
// free (structural). The scanner only parks: an order it asked and could not
// dispatch moves `pending → queued`, under the cause its arm wrote. Acquiring
// writes no status of its own (v4 §2.6); the hand writes `dispatched`.
type Lifecycle interface {
	Park(ord *orders.Order, actor string) error
}

// BinFinder is the narrow source-finding surface the scanner depends on — the
// ONE seam both intake planning and scanner replay route through, so the scanner
// can no longer drift its own inline finder from intake's tier scoping (the bug
// the collapse fixed). *dispatch.SourceFinder satisfies it structurally; the
// finder is pure (no claims/transitions), so the scanner keeps its own claim +
// dispatch orchestration and only asks the finder "where is the bin."
type BinFinder interface {
	FindSource(order *orders.Order, intent dispatch.Intent) dispatch.SourceResult
}

// Claimer is the soft-reserve/confirm primitive pair the scanner uses to hold and
// then hard-claim a source bin. Under Rule 1 (soft until complete) the scanner plain
// path SOFT-ACQUIRES the bin (ReserveForDispatch — a pending reservation, no hard
// claimed_by) while it waits, then CONFIRMS it (ConfirmClaim — flips pending→confirmed
// and writes the hard claim, one tx) at dispatch, immediately before the fleet call.
// *service.BinManifestService satisfies this structurally; scanner_test.go stubs it
// via the fakeStore.
type Claimer interface {
	// ReserveForDispatchAndPoint places a pending reservation on binID for
	// orderID and points the order at the bin in the same statement — the soft
	// hold the plain path takes once it has found a bin and secured the slot.
	// Returns reservations.ErrReservationConflict on a lost race (another order
	// reserved the bin); the scanner parks the order in sourcing and retries.
	ReserveForDispatchAndPoint(binID, orderID int64) error
	// (The hard half — confirming the reservation into a claim — is not the
	// scanner's any more: it is a leg of the order's hand, DispatchHand.)
}

// Compile-time checks that the concrete dispatch types satisfy the
// consumer-side interfaces. If dispatch drops or renames either
// method, the assertion catches it before a build failure elsewhere.
var (
	_ Dispatcher = (*dispatch.Dispatcher)(nil)
	_ BinFinder  = (*dispatch.SourceFinder)(nil)
	_ Lifecycle  = (*dispatch.LifecycleService)(nil)
)
