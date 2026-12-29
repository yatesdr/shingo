package dispatch

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// commitToFleet is the create seam every order-carrying dispatch shares: the
// order's hand (hand.go) takes the slot, the bins, the lane mouths, the
// occupancy of entering and the claim in one transaction, and only then is the
// fleet asked. A lane's occupancy is taken before the handover, so no robot is
// committed while its presence is unrecorded; a refusal inside the hand leaves
// no row. entering is the nodes this dispatch puts a robot into: empty is a
// real answer (a gated create ends at the wait point and its tail append
// takes the row). The occupancy goes back on every failure except a lost CAS,
// whose row is the winner's.
func (d *Dispatcher) commitToFleet(order *orders.Order, req fleet.CreateOrderRequest, actor string, hand Hand, entering ...*nodes.Node) error {
	if err := d.assertDeclaredEveryLaneItEnters(order.ID, req, entering, hand.nodeReads(d.db)); err != nil {
		return err // nothing taken, nothing sent
	}
	if d.preHandHook != nil {
		d.preHandHook(order.ID)
	}
	if err := d.acquireHand(order, hand, entering, req.OrderID); err != nil {
		return err // nothing held, nothing sent; the caller parks a refusal and yields a lost CAS
	}
	if err := d.handoverToFleet(order, req, actor); err != nil {
		if !IsConcurrentTransition(err) {
			d.undoLaneOccupancy(order.ID)
		}
		return err
	}
	return nil
}

// SyntheticLocation is the refusal an arm gets when one of its blocks names a
// synthetic node: a Core-side grouping row (NGRP, LANE) that names a set of
// places, which no robot can drive to (SEER 50001). A refusal, not a failure:
// the next tick can resolve the destination to a child, so the order keeps its
// bin and reservations and parks. Callers classify with IsSyntheticLocation
// and set the queue reason.
type SyntheticLocation struct {
	OrderID  int64
	Location string
}

func (s SyntheticLocation) Error() string {
	return fmt.Sprintf(
		"commit: order %d is being sent to %q, which is a synthetic node — a group naming a set of "+
			"positions, not a position a robot can drive to. The fleet cannot accept it. The "+
			"destination should have been resolved to a concrete child before dispatch; it was not, "+
			"so this order is parked rather than sent",
		s.OrderID, s.Location)
}

// IsSyntheticLocation reports whether err is a synthetic-location refusal, so a
// caller can park under a queue reason that names the cause rather than
// treating it as an opaque fleet error.
func IsSyntheticLocation(err error) bool {
	var sl SyntheticLocation
	return errors.As(err, &sl)
}

// assertDeclaredEveryLaneItEnters is the invariant at the seam: every lane a
// block about to go to the fleet names is one the caller declared it enters
// (and so takes occupancy on), and no block names a synthetic node
// (SyntheticLocation). It reads the blocks, the instruction itself, not the
// order's columns. It fails closed: the caller releases and parks, and the
// next tick retries. A block whose location is not a Core node (a gate point)
// is skipped, which is what makes a gated arm's empty declaration correct.
// soakstat's phantom-entrant check stays as the backstop.
func (d *Dispatcher) assertDeclaredEveryLaneItEnters(orderID int64, req fleet.CreateOrderRequest, declared []*nodes.Node,
	r nodeReads) error {
	lanes, err := d.lanesFor(declared...)
	if err != nil {
		return &StatusWriteFailed{OrderID: orderID, Err: err}
	}
	held := make(map[int64]bool, len(lanes))
	for _, laneID := range lanes {
		held[laneID] = true
	}
	for _, b := range req.Blocks {
		if b.Location == "" {
			continue
		}
		node, err := r.GetNodeByDotName(b.Location)
		if err != nil || node == nil {
			continue // not a Core node — a gate point, or a vendor-only location
		}
		// A synthetic node is not a place. Checked here, in the one walk, and
		// not at the resolvers: there is more than one way to reach a create,
		// and this guards the wire.
		if node.IsSynthetic {
			return SyntheticLocation{OrderID: orderID, Location: b.Location}
		}
		lane, err := r.LaneOf(node)
		if err != nil {
			// An unreadable lane is a lane we cannot prove we declared. Fail closed:
			// the same rule TakeLaneOccupancy applies to a presence it could not
			// write, and for the same reason.
			return &StatusWriteFailed{OrderID: orderID, Err: fmt.Errorf("read the lane of block location %q: %w", b.Location, err)}
		}
		if lane == nil || held[lane.ID] {
			continue
		}
		return fmt.Errorf(
			"commit: order %d is being sent to %q in lane %s but did not declare that lane, so it "+
				"would hold no occupancy row there — admission would report the lane empty to the "+
				"next entrant and admit it lawfully into an occupied corridor (F-12's shape). "+
				"The dispatch arm must pass every node its blocks touch to commitToFleet",
			orderID, b.Location, lane.Name)
	}
	return nil
}

// handoverToFleet is the claim-then-commit handover every order-carrying
// dispatch shares; each caller still builds its own fleet.CreateOrderRequest.
// The order: the hand CASes the ask, the fleet order is created, and the yes
// writes `dispatched` with the vendor id in one statement, so a caller that
// loses the CAS never calls the fleet, and vendor_order_id means the fleet has
// this job (the exactly-once check and IsGateStaged key on it). The fleet
// saying no closes the ask (RefuseOrderAsk) and returns AskClosed; a yes that
// finds no row (the order ended during the call, a terminalizer the ask does
// not block) or cannot be written cancels the job. Failing the order is the
// caller's: the callers fail differently.
func (d *Dispatcher) handoverToFleet(order *orders.Order, req fleet.CreateOrderRequest, actor string) error {
	vendorOrderID := req.OrderID

	// 1. Claim: done by the hand before this is called (the ask's CAS,
	// committed with the slot, bins, mouths and occupancy). No fleet order is
	// created for an order whose hand did not commit.

	// 2. ASK. This is where a robot is actually spent.
	if _, err := d.backend.CreateOrder(req); err != nil {
		log.Printf("dispatch: order %d: the fleet refused the create: %v (nothing is moving; the ask "+
			"closes and the hand is let go, for its caller to dispose of)", order.ID, err)
		if !d.refuseAsk(order, vendorOrderID) {
			return err
		}
		return &AskClosed{OrderID: order.ID, Err: err}
	}

	// 3. The yes: one statement guarded on the status and the ask writes
	// `dispatched`, the job, the pinned robot, each block's meaning
	// (orders.block_actions), and clears the ask and the wait; history and the
	// station's tell come with it (LifecycleService.Dispatch).
	err := d.lifecycle.Dispatch(order, vendorOrderID, req.Vehicle, actor, blockActions(req.Blocks))
	if err == nil {
		return nil
	}
	if IsConcurrentTransition(err) {
		// 3b. THE TERMINALIZER RACE. Nothing moves a row with an ask open but an
		// ending, so a yes that finds no row means the order was cancelled or
		// failed while the fleet was creating its job (an operator cancel lands
		// whenever it lands). The robot must not fly for an order Core has given
		// up on: cancel the job, and keep it named until the fleet has let it go.
		status := protocol.Status("ended")
		if fresh, ferr := d.db.GetOrder(order.ID); ferr == nil && fresh != nil {
			status = fresh.Status
		}
		log.Printf("dispatch: order %d went %s while the fleet order was being created — cancelling vendor order %s",
			order.ID, status, vendorOrderID)
		d.cancelEndedAsk(order, status, vendorOrderID)
		return fmt.Errorf("order %d went %s during fleet create; vendor order %s cancelled",
			order.ID, status, vendorOrderID)
	}

	// 3c. THE YES COULD NOT BE WRITTEN (a database fault). Core cannot name this
	// job, so nothing will track it and no later cancel can reach it. Cancel it
	// now, while the id is still in hand; the ask closes only once the fleet has
	// taken the cancel, and until then it is the one record of the job.
	log.Printf("dispatch: order %d: the fleet took vendor order %s but the yes could not be written: %v — "+
		"cancelling the fleet order Core cannot name", order.ID, vendorOrderID, err)
	err = fmt.Errorf("the fleet's yes was not written: %w: %w", plan.ErrReadFailed, err)
	if cerr := d.backend.CancelOrder(vendorOrderID); cerr != nil {
		log.Printf("ERROR dispatch: ORPHAN MISSION — order %d has no vendor id recorded and vendor "+
			"order %s could not be cancelled: %v (robot may still be moving; cancel it in the fleet manager; "+
			"the order's ask names it)", order.ID, vendorOrderID, cerr)
		return err
	}
	if !d.refuseAsk(order, vendorOrderID) {
		return err
	}
	return &AskClosed{OrderID: order.ID, Err: err}
}

// AskClosed is a handover whose ask closed with no job Core keeps: the fleet
// refused the create, or Core could not name the job it took and the fleet took
// its cancel. The ask was closed and the order's hard holds demoted in one
// transaction (RefuseOrderAsk) before it returned, so the caller disposes of
// the order (a wait, a fail, a cancel) with nothing of the hand left to undo. It
// unwraps to its cause and reads as it.
type AskClosed struct {
	OrderID int64
	Err     error
}

func (e *AskClosed) Error() string { return e.Err.Error() }

func (e *AskClosed) Unwrap() error { return e.Err }

// askClosed reports a refusal that already closed the ask and demoted the hand.
func askClosed(err error) bool {
	var a *AskClosed
	return errors.As(err, &a)
}

// refuseAsk is the fleet's no for the order in hand: its ask closes and its hard
// holds are demoted in one transaction (store.DB.RefuseOrderAsk). Its lane
// mouths go only when the order owns them: a leg's belong to its parent, one
// dig chapter holds one corridor for the whole excavation, and an unreadable
// parent keeps the lane (a kept lane costs the next pass; a wrong release tears
// the corridor out from under a live dig). False means the write failed: the
// ask is still open, so the order is held as asked, with its holds, and no
// status move lands on it; its caller's park is refused and a person releases
// it, as a crash inside a create leaves it.
func (d *Dispatcher) refuseAsk(order *orders.Order, askedVendorOrderID string) bool {
	laneOwner, resolved := d.laneOwnerFor(order.ID)
	if err := d.db.RefuseOrderAsk(order.ID, askedVendorOrderID, resolved && laneOwner == order.ID); err != nil {
		log.Printf("ERROR dispatch: order %d: the fleet's no to ask %s could not be written: %v (the order "+
			"is held as asked, with its holds, until a person releases it)", order.ID, askedVendorOrderID, err)
		return false
	}
	order.AskedVendorOrderID = ""
	return true
}

// closeAsk closes the ask of an order that ended during its create once the
// fleet has taken the cancel of its job (orders.ClearAsk), in the database and
// on the order in hand. The ending released the holds. A failed write leaves
// the ask on the ended row, the one record of the job; boot lists it.
func (d *Dispatcher) closeAsk(order *orders.Order, askedVendorOrderID, why string) {
	if _, err := d.db.ClearOrderAsk(order.ID, askedVendorOrderID); err != nil {
		log.Printf("ERROR dispatch: order %d: %s, but its ask %s could not be closed: %v",
			order.ID, why, askedVendorOrderID, err)
		return
	}
	order.AskedVendorOrderID = ""
}

// cancelEndedAsk answers an order that ended while the fleet was creating its
// job: cancel the job. The ask closes only once the fleet has taken the cancel;
// a cancel the fleet did not take moves the job from the ask to the ended row's
// vendor_order_id (orders.ChaseEndedAsk), where the terminate chase finds it and
// re-sends the terminate. Either way the job stays named until the fleet has
// let it go.
func (d *Dispatcher) cancelEndedAsk(order *orders.Order, status protocol.Status, askedVendorOrderID string) {
	cerr := d.backend.CancelOrder(askedVendorOrderID)
	if cerr == nil {
		d.closeAsk(order, askedVendorOrderID, "the fleet took the cancel of a job created for an ended order")
		return
	}
	log.Printf("ERROR dispatch: ORPHAN MISSION — order %d is %s but vendor order %s could not be "+
		"cancelled: %v (robot may still be moving; the terminate chase will re-send it)",
		order.ID, status, askedVendorOrderID, cerr)
	if _, err := d.db.ChaseEndedOrderAsk(order.ID, askedVendorOrderID); err != nil {
		log.Printf("ERROR dispatch: order %d: vendor order %s could not be named for the terminate chase: %v "+
			"(it stays named by the order's ask; cancel it in the fleet manager)", order.ID, askedVendorOrderID, err)
		return
	}
	order.VendorOrderID = askedVendorOrderID
	order.AskedVendorOrderID = ""
}
