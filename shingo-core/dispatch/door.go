package dispatch

import (
	"log"

	"shingocore/store/orders"
)

// A door's birth, its apply and its one acquire are one unit, under the
// scanner's lock: a wire order's row exists before its door has written
// remaining_uop, a group's resolved child, the payload code and the park's
// cause, and a pass landing between would acquire a half-applied order. A door
// whose row is whole at its INSERT takes it for the acquire alone (AcquireStanding;
// the bin move by AcquireOne; the carried-bin recovery uses HandHeld). Inside:
// issue, apply, then one acquire (acquireBorn), or a park (parkBorn) when the
// decision was already a wait; a door asks for no scan pass. Nothing under the
// lock may take it again: a subscriber that would acquire hands that work to
// the engine's after-queue (engine/after.go); test builds fail on a re-entry.

// Acquirer is the fulfillment scanner as a door sees it: the engine wires it
// (SetAcquirer). An interface because the scanner's package imports this one.
type Acquirer interface {
	// Door runs fn under the scanner's lock, so no pass runs beside it.
	Door(fn func())
	// AcquireLocked is one acquire of one order, for a caller inside Door. pick,
	// when not nil, is the source the door chose before its INSERT, so the
	// acquire does not find it again (a buried one: the acquire plans its dig).
	// An order it cannot dispatch is parked with the cause its arm wrote.
	// Reports whether the order was dispatched.
	AcquireLocked(orderID int64, pick *SourceResult) bool
	// CatchingUp reports that Core is still reading what waited for it while it
	// was away. A request read then may have its cancel behind it, and so may an
	// order whose dig ends then, so the order is left `pending` for the pass that
	// ends the wait, and a home's clear without its arm for the clear's re-run.
	CatchingUp() bool
}

// SetAcquirer wires the fulfillment scanner into the doors. A dispatcher with
// none (this package's own tests) runs a door's body unlocked and leaves a born
// order `pending`, in the scanner's population, for whoever scans: nothing
// stands in for a scan that is not there.
func (d *Dispatcher) SetAcquirer(a Acquirer) {
	d.acquirer = a
}

// door runs one door's unit under the scanner's lock.
func (d *Dispatcher) door(fn func()) {
	if d.acquirer == nil {
		fn()
		return
	}
	d.acquirer.Door(fn)
}

// CatchingUp is Acquirer.CatchingUp, false with no acquirer wired.
func (d *Dispatcher) CatchingUp() bool { return d.acquirer != nil && d.acquirer.CatchingUp() }

// acquireBorn asks for a just-born order's whole hand, once, from inside door.
// pick is the door's pre-INSERT pick when the acquire should use it (nil
// otherwise). The acquire parks what it cannot dispatch and tells the station.
// While Core catches up it asks nothing (Acquirer.CatchingUp).
// PIN: TestCatchingUp_ACancelBehindItsRequestSendsNoRobot (engine)
func (d *Dispatcher) acquireBorn(orderID int64, pick *SourceResult) {
	if d.acquirer == nil || d.CatchingUp() {
		return
	}
	d.acquirer.AcquireLocked(orderID, pick)
}

// AcquireStanding asks for the whole hand, once, of an order whose row is whole
// already, so the door is held for the acquire alone: an admitted Core ask (apart
// from AdmitCoreAsk, so the loader loop can tell the admit's failure from the
// acquire's), a set-down bin's return, a compound's resumed parent. It dispatches,
// or parks with its cause and its station is told; while Core catches up, neither.
// PIN: TestCatchingUp_ADigThatEndsSendsNoRobotBeforeItsOrdersCancelIsRead (engine)
func (d *Dispatcher) AcquireStanding(orderID int64) {
	d.door(func() { d.acquireBorn(orderID, nil) })
}

// parkBorn parks a just-born order whose door already knows it waits (a
// dropoff gate, a group with no free child, a finder wait): the cause is on the
// row, so the acquire would only ask the same questions again under the same
// lock. Tells the station once.
func (d *Dispatcher) parkBorn(order *orders.Order) {
	if err := d.ParkAndTell(order, "dispatcher"); err != nil {
		log.Printf("dispatch: park order %d at its door: %v", order.ID, err)
	}
}

// ParkAndTell moves a `pending` order whose cause is on its row to `queued`. The
// park's own write tells its station `queued` with that cause, in the write's
// transaction (store queueTellTx). An order already `queued` is left as it is and
// told nothing: its station heard when it parked, and hears a changed cause from
// the write that changes it (orders.WaitTells).
func (d *Dispatcher) ParkAndTell(order *orders.Order, actor string) error {
	return d.lifecycle.Park(order, actor)
}
