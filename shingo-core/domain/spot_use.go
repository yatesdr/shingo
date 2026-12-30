package domain

import "shingo/protocol"

// SpotUse is what a live order's robot still has to do at one node, read from
// the order's plan. Two questions are asked of it, and they are not the same:
// "will a bin be set down here" is SetsDown, and "will the order take the spot" is
// Takes. A line that waited for the bin on a robot that only holds would wait for
// one that never lands. orders.takingSpotSQL is its SQL twin.
// PIN: TestTakingSpot_TheSQLAndTheGoAgree (store/orders)
type SpotUse struct {
	// Lifts is that it lifts a bin there before it sets one down.
	Lifts bool
	// SetsDown is that it sets a bin down there.
	SetsDown bool
	// Holds is that its robot stands there with a bin on it until the station
	// releases it (HoldsBin).
	Holds bool
}

// Takes reports whether the order takes the spot: no other bin has room there
// until it is done.
func (u SpotUse) Takes() bool { return u.SetsDown || u.Holds }

// SpotUseOf is what order o still has to do at node, by what has run: a lift or a
// set-down until its block is done (steps_done), a wait until it is released
// (wait_index). The set-down that ends the order is still to come until the order
// is delivered, whatever steps_done says: that is when its bin is recorded there
// (the engine's recordSetDown).
func SpotUseOf(o *Order, node string) SpotUse {
	var u SpotUse
	if o == nil || o.Status == protocol.StatusDelivered {
		return u
	}
	steps := OrderPlan(o)
	done, waits := min(max(o.StepsDone, 0), len(steps)-1), 0
	for i, s := range steps {
		at := s.Node == node
		switch s.Action {
		case protocol.ActionPickup:
			u.Lifts = u.Lifts || at && i >= done && !u.SetsDown
		case protocol.ActionDropoff:
			u.SetsDown = u.SetsDown || at && i >= done
		case protocol.ActionWait:
			u.Holds = u.Holds || at && waits >= o.WaitIndex && HoldsBin(steps, i)
			waits++
		}
	}
	return u
}

// HoldsBin reports whether step i of a plan is a wait for the station that the
// robot stands through with a bin on it: a lift, and no set-down since. The node
// it stands at takes no other bin meanwhile. A wait in front of the lift is none:
// the robot stands there empty, under the bin it will take.
// PIN: TestHoldsBin
func HoldsBin(steps []PlanStep, i int) bool {
	if steps[i].Action != protocol.ActionWait || steps[i].Node == "" || !protocol.IsStationWaitKind(steps[i].WaitKind) {
		return false
	}
	for j := i - 1; j >= 0; j-- {
		switch steps[j].Action {
		case protocol.ActionPickup:
			return true
		case protocol.ActionDropoff:
			return false
		}
	}
	return false
}
