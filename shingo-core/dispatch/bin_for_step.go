package dispatch

import (
	"encoding/json"
	"errors"

	"shingo/protocol"
	"shingocore/store/orders"
)

// ErrPickupNotInLane is a definite answer: the bin this pickup is for exists
// and is not in this lane. A sentinel, so callers tell it from an unreadable
// one: "not here" is a fact a gate refuses on, with a cause and a releaser; "I
// could not tell" fails closed.
// PIN: TestPickupSlot_BinElsewhereIsARefusalNotAnError
var ErrPickupNotInLane = errors.New("pickup bin is not in this lane")

// stepBin is which cart a plan step moves, per step: a complex order touches
// several carts, so there is no single cart it is owed. Every lift is a row
// (domain.Lifts writes a relay's re-lift too), so a step no row names moves no
// cart this order holds. It says which cart, not where it is
// (pickupSlotNow).
// PIN: TestPickupSlot_AsksWhichBinTHISSTEPWants
type stepBin struct {
	// binID is the cart this step moves.
	binID int64
	// known is false when no row of the order names this step.
	known bool
}

// binForStep is the cart plan step stepIndex of the order moves, read off the
// order's own rows (Order.Carts, loaded with the order).
func binForStep(order *orders.Order, stepIndex int) stepBin {
	if order == nil {
		return stepBin{}
	}
	for _, c := range order.Carts {
		if (c.PickStep != nil && *c.PickStep == stepIndex) || (c.DropStep != nil && *c.DropStep == stepIndex) {
			return stepBin{binID: c.BinID, known: true}
		}
	}
	return stepBin{}
}

// wantedBin is the cart an order's current lane entry is for: the cart of the
// step entryStepIndex names. Unknown when that step moves no cart of this
// order's; the caller then asks the step's node. An order with no stored plan,
// or an unparseable one, asks about step 0, the lift of the plan its endpoints
// imply (domain.OrderPlan).
func wantedBin(order *orders.Order) stepBin {
	if order == nil {
		return stepBin{}
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil || len(steps) == 0 {
		return binForStep(order, 0)
	}
	idx, ok := entryStepIndex(order, steps)
	if !ok {
		return stepBin{}
	}
	return binForStep(order, idx)
}

// entryStepIndex is which step of an order's plan its next lane entry is for.
// A pre-dispatch order (PreDispatch: no robot sent, so no wait reached) enters
// at its plan's first step: its wait_index 0 is the column's zero value, not
// "parked at wait 0", and reading it as a wait asked a pre-dispatch swap about
// the bin at the machine and refused it forever. Every other order keeps
// laneEntryAfterWait.
// PIN: TestWantedBin_PreDispatchSwapWantsItsFirstStepNotThePostWaitPickup
func entryStepIndex(order *orders.Order, steps []resolvedStep) (int, bool) {
	if order.PreDispatch() {
		for i, s := range steps {
			switch s.Action {
			case protocol.ActionPickup, protocol.ActionDropoff:
				return i, true
			}
		}
		return -1, false
	}
	_, idx, _, ok := laneEntryAfterWait(steps, order.WaitIndex)
	return idx, ok
}
