package engine

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/orders"
)

// ErrDestinationOccupied is returned when a move is refused because something
// is already at the destination.
//
// It is a sentinel rather than a plain error because the caller has to tell it
// apart: this is a conflict with the plant's current state, which the operator
// can resolve by clearing the spot or picking another one, and it deserves a
// 409 rather than the 500 every other failure on this path gets. Wrapped so the
// rendered sentence travels with it.
var ErrDestinationOccupied = errors.New("destination occupied")

// ErrBinTaken is returned when another order acquired the bin in the moment
// between choosing it and reserving it.
//
// A sentinel for the same reason as the one above: the caller has to tell it
// apart from a real fault. This one used to be tagged in the error TEXT — the
// words "transient reservation conflict, retry" were spliced into the message —
// which the comment beside it described as tagging it "so the caller can retry
// rather than surface a hard 500". Nothing could read a phrase in a string, so
// the caller never did, and it surfaced as a hard 500 with an instruction buried
// inside it. Now it is a value.
var ErrBinTaken = errors.New("bin taken by another order")

// ErrNodeNotFound is returned when the request names a node that does not
// exist.
//
// A sentinel for the same reason as the two above: without one, the caller
// turns every unrecognised error into a 500, so an engineer who mistypes a node
// is told the server is broken. The operator's door has always answered 400 for
// exactly this — the two doors disagreed about what kind of failure a typo is.
var ErrNodeNotFound = errors.New("node not found")

// HardReleaseOrder asks the releaser of a wait Core owns to run now and reports
// its answer: released, or still held and why. It overrides nothing.
//
// It is the engine's thin door onto Dispatcher.HardReleaseStagedOrder, which is
// where the reasoning and the audit live. Same shape and same protected route
// group as CancelOrder: an engineer has decided, and the row records who.
func (e *Engine) HardReleaseOrder(orderID int64, actor string) error {
	return e.dispatcher.HardReleaseStagedOrder(orderID, actor)
}

// OrderFinishedError is CancelOrder's refusal of an order with nothing left
// to stop: it has ended (Status is terminal), or its cart is set down where
// the order takes it (SetDown: delivered, or landed and still in_transit,
// store.DB.OrderTrips). It is a refusal, not a fault, so a door answers 409
// with its sentence (www apiCancelOrder).
// PIN: TestPinOrders_CancelFailureAnswers
// PIN: TestPinOrders_CancelRefusesAnOrderWhoseCartIsSetDown
type OrderFinishedError struct {
	Status  protocol.Status
	SetDown bool
}

func (e *OrderFinishedError) Error() string {
	if e.SetDown {
		return "cannot cancel this order: its bin is already set down"
	}
	return fmt.Sprintf("cannot cancel this order: it has already ended (%s)", e.Status)
}

// errNotCancelled is what a person reads for a cancel that a failed read or write
// of Core's stopped: the order is as it was.
var errNotCancelled = errors.New("Core's database did not answer: the order is not cancelled. Try again.") //nolint:staticcheck // a sentence for a person

// CancelOrder is Core's Orders page cancel (www apiCancelOrder, POST
// /api/orders/cancel): it cancels an order, unclaims any payloads, and emits a
// cancellation event. An error says that the order is not cancelled, and why.
// PIN: TestCancelOrder_SaysWhenItWasNotDone
func (e *Engine) CancelOrder(orderID int64, actor string) error {
	order, err := e.db.GetOrder(orderID)
	if plan.ReadFailed(err) {
		e.logFn("engine: cancel order %d for %s: %v", orderID, actor, err)
		return errNotCancelled
	}
	if err != nil {
		return fmt.Errorf("order not found")
	}

	// Refuse an ended order, and one whose cart is set down: nothing is left
	// to stop, and nothing is written. Set down is asked of where the cart is,
	// not the status: the landing releases the claim before the delivered
	// write, so a landed order still reads in_transit. A carried cart is still
	// cancelled. One read, only for a live undelivered order with a cart.
	if protocol.IsTerminal(order.Status) {
		return &OrderFinishedError{Status: order.Status}
	}
	trips, err := e.db.OrderTrips([]*orders.Order{order})
	if plan.DatabaseFault(err) {
		e.logFn("engine: cancel order %d for %s: %v", orderID, actor, err)
		return errNotCancelled
	}
	if err != nil {
		return fmt.Errorf("order %d: %w", orderID, err)
	}
	if trips[order.ID] == domain.TripSetDown {
		return &OrderFinishedError{Status: order.Status, SetDown: true}
	}

	// The UI door cascades like the wire door (HandleOrderCancel):
	// CancelOrderWithCascade snapshots the lane, cancels the parent, then the
	// children, then releases the lane and wakes the scanner, so a compound
	// parent cancelled from the operations page leaves no leg driving. For a
	// plain order it costs one SELECT. The actor is recorded as the actor.
	err = e.dispatcher.CancelOrderWithCascade(order, order.Requester(), "cancelled by "+actor,
		dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: actor})
	if err != nil && !dispatch.IsConcurrentTransition(err) {
		return errNotCancelled // logged where it failed (LifecycleService.CancelOrder)
	}
	return nil
}

// failOrderAndEmit fails an order in the DB and emits EventOrderFailed, so the
// standard handler chain fires (wiring.go's failed subscribers: the Edge is
// told, a compound leg's or a swap peer's unwind runs; no return order is
// made). Use it wherever a bare db.FailOrderAtomic would leave an order
// silently failed: the scanner's structural-error path is one. It reads
// StationID and EdgeUUID from the order, without which the notification gate
// skips the Edge push.
// PIN: TestFailOrderAndEmit_PopulatesEventFromDB
func (e *Engine) failOrderAndEmit(orderID int64, errorCode, detail string) {
	order, err := e.db.GetOrder(orderID)
	if err != nil {
		e.logFn("engine: load order %d for fail: %v", orderID, err)
		return
	}
	// Route through lifecycle.Fail for atomic transition + emit.
	if err := e.dispatcher.Lifecycle().Fail(order, order.Requester(), errorCode, detail); err != nil {
		e.logFn("engine: fail order %d (%s): %v", orderID, errorCode, err)
	}
}
