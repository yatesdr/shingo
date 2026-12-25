package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// send_out.go: a cart on a loader's window has at most one trip out of it, and
// Core writes it in the commit of the tap that made it owe one. The tap finds
// the cart's live trip, whoever made it: a LOAD or a CLEAR ends it and writes
// the one the cart now owes, a PUSH keeps it. The scanner takes the trip from
// there, as it takes every pending order: nothing here holds the scan lock or
// asks the fleet.

// Tap is which tap a WindowTap is.
type Tap int

const (
	TapLoad  Tap = iota // the cart holds a part now: its trip is replaced
	TapClear            // the cart holds nothing now: its trip is replaced
	TapPush             // the cart is to go: its trip is kept, or made
)

// WindowTap is a person's tap on a cart at a loader's window and the trip the
// cart owes after it.
type WindowTap struct {
	Tap     Tap
	Station string // who tapped
	NodeID  int64  // the window
	// Cart is the cart as the tap will leave it, on the window by its NodeName.
	Cart *bins.Bin
	// To is where the cart's trip goes, None why it owes none
	// (protocol.LoaderWindow.TripOut): one of the two.
	To   string
	None protocol.NoTrip
}

// Trip is what a tap left the cart: the uuid of its trip out, or why it has
// none.
type Trip struct {
	Order string
	None  protocol.NoTrip
}

// ErrCartChanged is a tap undone because its cart changed after it had looked: a
// trip was written for it, or it was loaded or cleared. Nothing is written; the
// caller reads the cart again and runs the tap once more. Its words are for a
// person whose second run met the same.
var ErrCartChanged = errors.New("someone else is working on this bin: look at it and tap again")

// TripTakenError is an ending refused because a robot has the trip. Nothing is
// written.
type TripTakenError struct{ Order *orders.Order }

func (e *TripTakenError) Error() string {
	return fmt.Sprintf("a robot has order %d, which takes the bin out", e.Order.ID)
}

// TapWindow runs act, the tap's own write, with the cart's trip out decided and
// written at the front of its transaction (act's first), and returns the trip.
// The locks, in order: act's stations (share), the cart's trips and the orders
// that softly hold it (rows, by id), the new trip's slot, its hold on the cart,
// the cart's row. The hand takes an order's row, then slots, then carts, so a
// tap and a hand on one cart meet at the trip's row.
//
// The drop is chosen before the transaction, on the cart as act will leave it,
// and rides the INSERT. A trip that cannot go yet is written all the same and
// waits under its cause: no room at the drop, a window's hold, a person's lock.
// PIN: TestWindowTrip_EveryWindow, TestWindowTrip_ATapAndTheHandNeitherErrs
func (d *Dispatcher) TapWindow(tap WindowTap, act func(first func(*sql.Tx) (int64, error)) error) (Trip, error) {
	run := &tapRun{WindowTap: tap, d: d}
	if tap.To == "" {
		if err := act(run.first); err != nil {
			return Trip{}, err
		}
		return run.done(), nil
	}
	req := &protocol.OrderRequest{OrderUUID: SendOutEdgeUUIDPrefix + uuid.New().String(), OrderType: OrderTypeMove,
		SourceNode: tap.Cart.NodeName, DeliveryNode: tap.To, BinID: tap.Cart.ID, PayloadCode: tap.Cart.PayloadCode,
		Quantity: 1, OriginClass: protocol.OriginClassNoDemand}
	var (
		none   protocol.NoTrip
		acted  bool
		actErr error
	)
	order, _, lerr := d.lifecycle.createInbound(tap.Station, req, tap.Cart,
		func(o *orders.Order, _ string, cart *bins.Bin) (p plan.Plan) {
			p, none, actErr = d.tripPlan(o, cart)
			return p
		},
		func(o *orders.Order, need Need, p plan.Plan) (taken Taken, err error) {
			if none != "" || actErr != nil {
				return Taken{}, errNoTripWritten
			}
			need.WaitsForWindow = true
			var built *orders.Order
			run.issue = func(tx *sql.Tx, by Actor) (*orders.Order, error) {
				need.By = by
				var err error
				built, taken, err = issue(tx, need, p)
				return built, err
			}
			acted, actErr = true, act(run.first)
			if actErr != nil || built == nil {
				return Taken{}, errNoTripWritten
			}
			*o = *built
			return taken, nil
		})
	switch {
	case actErr != nil:
		return Trip{}, actErr
	case acted:
		if lerr == nil {
			log.Printf("dispatch: order %d takes bin %s off %s to %s", order.ID, tap.Cart.Label, tap.Cart.NodeName, order.DeliveryNode)
		}
		return run.done(), nil
	case none == "" && lerr.Code == codeInvalidNode && errors.Is(lerr.Err, sql.ErrNoRows):
		none = protocol.NoTripNoPlace
	case none == "":
		return Trip{}, fmt.Errorf("choose where bin %s goes from %s: %w", tap.Cart.Label, tap.Cart.NodeName, lerr)
	}
	tap.To, tap.None = "", none
	return d.TapWindow(tap, act)
}

// errNoTripWritten stops an intake whose tap wrote no order.
var errNoTripWritten = errors.New("the tap wrote no trip")

// tripPlan is the drop and the pick cart's trip is issued with, or why there is
// no trip to issue: a station's move for one named cart, whole
// (decideTransport). A cart behind a lock, the window's hold or a person's,
// takes nothing at its drop yet and is asked no drop by what it holds: it goes
// to the place the setup names when the lock comes off.
// PIN: TestScenario_LoaderWindow_AShortLoadGoesWhereItsLineKeepsPartials (integration/scenarios)
// PIN: TestWindowTrip_AHeldCartHoldsNoSlotUntilThePush
func (d *Dispatcher) tripPlan(o *orders.Order, cart *bins.Bin) (plan.Plan, protocol.NoTrip, error) {
	dec := d.planner.decideTransport(o, o.PayloadCode, cart)
	switch {
	case dec.refused != nil && dec.refused.Code == codeSameNode:
		return plan.Plan{}, protocol.NoTripItself, nil
	case dec.refused != nil:
		return plan.Plan{}, "", dec.refused
	case dec.destErr != nil:
		return plan.Plan{}, "", dec.destErr
	case cart.Locked:
		return plan.Plan{Outcome: plan.OutcomeWait}, "", nil
	}
	p := dec.Plan()
	if p.Dest != nil && p.Dest.Name == cart.NodeName {
		return plan.Plan{}, protocol.NoTripItself, nil
	}
	return p, "", nil
}

// tapRun is one run of a tap: its steps in the act's transaction (first), and
// what is to do once that has committed (done).
type tapRun struct {
	WindowTap
	d *Dispatcher
	// issue writes the cart's new trip, asked for by by; nil where it owes none.
	issue func(tx *sql.Tx, by Actor) (*orders.Order, error)
	trip  Trip
	after func()
}

func (r *tapRun) done() Trip {
	if r.after != nil {
		r.after()
	}
	return r.trip
}

// first is the tap's steps ahead of the act's own writes, and names the trip it
// issued (service.Beside.First).
func (r *tapRun) first(tx *sql.Tx) (int64, error) {
	out, err := tripsOut(tx, r.NodeID, r.Cart.ID)
	if err != nil {
		return 0, err
	}
	switch {
	case r.Tap == TapPush && len(out.trips) > 0:
		r.trip.Order = out.trips[0].EdgeUUID
		return out.trips[0].ID, nil
	case out.taken != nil && r.Tap == TapLoad:
		return 0, &service.HeldCarrierError{OrderID: out.taken.ID}
	case out.taken != nil:
		return 0, robotComing(out.taken, r.Cart)
	case out.other != 0 && r.Tap == TapLoad:
		return 0, &service.HeldCarrierError{OrderID: out.other, Waiting: !out.robot}
	}
	if r.after, err = r.d.endTripsTx(tx, out.trips, r.why()); err != nil {
		return 0, err
	}
	var issued int64
	switch {
	case r.issue == nil:
		r.trip.None = r.None
	case out.other != 0 && out.robot:
		r.trip.None = protocol.NoTripRobot
	default:
		// A stranger's soft hold is a person's to take, one read under this
		// run's locks. A hold met only now is of an order written since.
		var by Actor
		if out.other != 0 {
			by = Person(r.Station)
		}
		o, err := r.issue(tx, by)
		if errors.Is(err, reservations.ErrReservationConflict) {
			return 0, ErrCartChanged
		}
		if err != nil {
			return 0, cartRefusal(err, r.Cart, r.Cart.NodeName)
		}
		issued, r.trip.Order = o.ID, o.EdgeUUID
	}
	return issued, r.cartStandsTx(tx, issued)
}

// why is the ended trip's detail.
func (r *tapRun) why() string {
	if r.Tap == TapLoad {
		return fmt.Sprintf("bin %s was loaded again at %s", r.Cart.Label, r.Cart.NodeName)
	}
	return fmt.Sprintf("bin %s was cleared at %s", r.Cart.Label, r.Cart.NodeName)
}

// cartStandsTx locks the cart's row and refuses the tap when the cart has left
// the window, when it is not as the tap read it (ErrCartChanged: the trip is for
// what stood on it then), or when a robot is coming for the one a CLEAR would
// zero. PIN: TestWindowTrip_ATapThatLookedTooEarlyGoesOnceMore
func (r *tapRun) cartStandsTx(tx *sql.Tx, issued int64) error {
	at, generation, err := lockCartTx(tx, r.NodeID, r.Cart.ID, issued)
	switch {
	case err != nil:
		return err
	case at != r.NodeID:
		return &NotAtSourceError{BinID: r.Cart.ID, Label: r.Cart.Label, Source: r.Cart.NodeName}
	case generation != r.Cart.DeltaEpoch:
		return ErrCartChanged
	case r.Tap == TapClear:
		return RefuseRobotComingTx(tx, r.Cart)
	}
	return nil
}

// lockCartTx locks the cart's row, after which no tap commits a trip of it, and
// is ErrCartChanged when one but order mine was written since the caller looked
// for them. It returns where the cart stands and its count generation, as
// store.LockBinTx, whose lock it is.
func lockCartTx(tx *sql.Tx, nodeID, binID, mine int64) (at, generation int64, err error) {
	if at, generation, err = store.LockBinTx(tx, binID); err != nil {
		return 0, 0, err
	}
	another, err := orders.AnotherTripOutTx(tx, nodeID, binID, mine)
	if err == nil && another {
		err = ErrCartChanged
	}
	return at, generation, err
}

// cartTrips is what stands in the way of a tap on a cart, read under the locks
// of the orders it names.
type cartTrips struct {
	trips []*orders.Order // the cart's live trips out of the window, oldest first
	taken *orders.Order   // the one a robot has, nil for none
	other int64           // a live order that holds the cart for something else
	robot bool            // and a robot has it for that order
}

func tripsOut(tx *sql.Tx, nodeID, binID int64) (cartTrips, error) {
	var out cartTrips
	var err error
	if out.trips, err = orders.LockTripsOutTx(tx, nodeID, binID); err != nil {
		return cartTrips{}, err
	}
	holder, robot, err := orders.HolderTx(tx, binID)
	if err != nil {
		return cartTrips{}, err
	}
	for _, o := range out.trips {
		if (o.ID == holder && robot) || o.VendorOrderID != "" || !protocol.IsValidTransition(o.Status, StatusSkipped) {
			out.taken = o
		}
		if o.ID == holder {
			holder = 0
		}
	}
	out.other, out.robot = holder, holder != 0 && robot
	return out, nil
}

// EndWaitingTripsTx ends, on the caller's transaction, every live trip that
// takes bin binID out of node nodeID and has no robot, whoever made it: each is
// skipped as not needed, with why as its detail, and its station is told by the
// same commit. It locks those orders' rows and then the bin's, and must be the
// transaction's first row lock but for audit.LockAnchorsTx's. It returns the
// ended orders' ids and what the caller runs once its commit has succeeded.
// Nothing is written on an error: a trip a robot has is a *TripTakenError, one
// written since it looked is ErrCartChanged, and the caller begins again.
// PIN: TestWindowTrip_CoresClearEndsItAndMakesNone
func (d *Dispatcher) EndWaitingTripsTx(tx *sql.Tx, nodeID, binID int64, why string) (ended []int64, after func(), err error) {
	out, err := tripsOut(tx, nodeID, binID)
	if err != nil {
		return nil, nil, err
	}
	if out.taken != nil {
		return nil, nil, &TripTakenError{Order: out.taken}
	}
	if after, err = d.endTripsTx(tx, out.trips, why); err != nil {
		return nil, nil, err
	}
	if _, _, err = lockCartTx(tx, nodeID, binID, 0); err != nil {
		return nil, nil, err
	}
	for _, o := range out.trips {
		ended = append(ended, o.ID)
	}
	return ended, after, nil
}

func (d *Dispatcher) endTripsTx(tx *sql.Tx, trips []*orders.Order, why string) (func(), error) {
	var told []func()
	for _, o := range trips {
		after, err := d.lifecycle.skipTx(tx, o, o.Requester(), string(protocol.TermNotNeeded), why)
		if err != nil {
			return nil, fmt.Errorf("end order %d, the bin's trip out: %w", o.ID, err)
		}
		told = append(told, after)
	}
	return func() {
		for _, f := range told {
			f()
		}
	}, nil
}
