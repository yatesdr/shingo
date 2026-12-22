package dispatch

import (
	"encoding/json"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/orders"
)

// repoint is the plan-change door, the one place that changes where a live
// order's plan goes (a step moved, or the rest of the route replaced). Its
// callers decide and it edits and writes, so the plan and what hangs off it
// move together:
//
//	the plan itself     steps_json, and before the splice the very slice the
//	                    pass goes on to send, so the create carries the choice
//	                    rather than waiting for a release to overlay it
//	the waits           after the splice, Core's waits on the rest of the route
//	                    are planned again by the splice (spliceCoreWaitsFrom):
//	                    a lane wait for the lane the step is now in, none for a
//	                    slot in no lane, a turn wait for a turn node; and a
//	                    station wait the robot stands under a moved pickup at
//	                    moves with it (moveStepAndItsWait)
//	the columns         delivery_node when the step is the trip's last drop,
//	                    source_node when it named the pickup moved
//	the carts           order_bins' step positions, moved with the plan, or
//	                    walked again over a rest that replaced steps
//	the station         told the plan it sees, when that changed (storePlan)
//
// Each write is storePlan's: one transaction guarded on the order as read. A
// drop moved after the splice without its waits is refused by the lane gate on
// every pass ("mis-spliced plan") or enters a marked lane ungated; a route the
// splice refuses writes nothing.
// PIN: TestCensus_RepointIsTheOneStepNodeWriter
// PIN: TestCensus_ThePlanIsWrittenThroughTheDoor

// planEdit is one change repoint makes to a plan: one step moved (stepMove),
// or the rest of the route replaced (planRest).
type planEdit interface{ planEdit() }

// stepMove is one step's new place: step at goes to node and carries group
// as its group stamp ("" when Core chose the place for the carrier, not from
// a group the gate may choose across again). action is what the caller holds
// step at to be; a step that is something else is a plan and a caller that
// disagree, and nothing is moved.
type stepMove struct {
	at     int
	action string
	node   string
	group  string
}

// planRest replaces the rest of the route: every step from the first the
// fleet has not been sent (the splice's after.at) is dropped and steps put in
// their place, so it drops steps, appends them, or both. claims names the bin
// each new pickup lifts, by its index in steps. A pickup it names no bin for
// lifts the bin this order set down at its node earlier in the plan (a relay),
// and a bin the robot holds at the wait is carried into the new rest
// (domain.Lifts). Core's waits in steps are planned again by the splice.
type planRest struct {
	steps  []resolvedStep
	claims map[int]int64
}

func (stepMove) planEdit() {}
func (planRest) planEdit() {}

// repoint makes edit to the order's plan and stores it (storePlan). after nil:
// the plan has not been spliced (the order is acquiring). after set: the fleet
// has every step before after.at, and spliceCoreWaitsFrom plans Core's waits
// from there with the robot in lane after.inside; the stored plan is returned.
// A write the door refuses (orders.ErrPlanChangeRefused: the order moved to
// another wait, its plan changed or it ended since the caller read it) writes
// nothing and is returned, wrapped; order is left as read.
func (d *Dispatcher) repoint(order *orders.Order, steps []resolvedStep, edit planEdit, after *spliceFrom) ([]resolvedStep, error) {
	switch e := edit.(type) {
	case stepMove:
		return d.repointStep(order, steps, e, after)
	case planRest:
		return d.repointRest(order, steps, e, after)
	}
	return nil, fmt.Errorf("repoint order %d: %T is not a plan edit", order.ID, edit)
}

// repointStep moves one step (repoint, stepMove). Before the splice, steps is
// edited in place so the create sends the moved step, and the step it is in the
// stored plan (plan.SentAt) moves with it (with the station wait under it for a
// pickup); only that step is written, since the stored plan may hold the
// pass's other choices in another form. After it, Core's waits from after.at
// are stripped, the step moved and the waits planned again; steps is
// unchanged.
func (d *Dispatcher) repointStep(order *orders.Order, steps []resolvedStep, mv stepMove, after *spliceFrom) ([]resolvedStep, error) {
	if mv.at < 0 || mv.at >= len(steps) || steps[mv.at].Action != mv.action {
		return nil, fmt.Errorf("repoint order %d: step %d is not the %s the caller names (%d steps)",
			order.ID, mv.at, mv.action, len(steps))
	}
	was := steps[mv.at].Node
	if after == nil {
		if order.StepsJSON == "" {
			// No stored plan (a row written before its plan): the column alone.
			if err := storePlanText(d.db, order, "", followMove(order, steps, mv, was, nil)); err != nil {
				return nil, fmt.Errorf("repoint order %d: %w", order.ID, err)
			}
			moveStepAndItsWait(steps, mv.at, 0, mv)
			return steps, nil
		}
		stored, ok := decodeSteps(order.StepsJSON)
		inStored := mv
		inStored.at = plan.SentAt(steps, mv.at)
		if !ok || inStored.at < 0 || inStored.at >= len(stored) || stored[inStored.at].Action != mv.action {
			return nil, fmt.Errorf("repoint order %d: its stored plan has no %s at step %d", order.ID, mv.action, inStored.at)
		}
		moveStepAndItsWait(stored, inStored.at, 0, mv)
		if err := storePlan(d.db, order, stored, followMove(order, stored, inStored, was, nil)); err != nil {
			return nil, fmt.Errorf("repoint order %d: %w", order.ID, err)
		}
		moveStepAndItsWait(steps, mv.at, 0, mv)
		return steps, nil
	}
	if mv.at < after.at {
		return nil, fmt.Errorf("repoint order %d: step %d is behind step %d, which the fleet already has", order.ID, mv.at, after.at)
	}
	plan := append(append(make([]resolvedStep, 0, len(steps)), steps[:after.at]...), withoutInsertedWaits(steps[after.at:])...)
	k := after.at
	for i := after.at; i < mv.at; i++ {
		if !isInsertedWait(steps[i]) {
			k++
		}
	}
	moveStepAndItsWait(plan, k, after.at, mv)
	out, _, _, err := d.spliceCoreWaitsFrom(d.db, plan, order.ID, *after)
	if err == nil {
		// The wait the robot stands at gates the first step of the new route:
		// it is checked with the waits the splice planned, which the splice
		// skips when the rest of the route enters no lane.
		err = d.assertEachWaitGatesItsEntryFrom(out, max(after.at-1, 0))
	}
	if err != nil {
		return nil, fmt.Errorf("repoint order %d: step %d to %s: the rest of the route cannot be planned: %w",
			order.ID, mv.at, mv.node, err)
	}
	shift := planShift(steps, out)
	if err := storePlan(d.db, order, out, followMove(order, out, mv, was, shift)); err != nil {
		return nil, fmt.Errorf("repoint order %d: %w", order.ID, err)
	}
	if len(shift) > 0 {
		if vErr := cartsPlanMismatch(out, order.Carts); vErr != nil {
			log.Printf("INVARIANT: order %d's carts do not describe the plan it will run after a re-plan: %v", order.ID, vErr)
		}
	}
	if waitsDiffer(steps[after.at:], out[after.at:]) {
		log.Printf("dispatch: order %d: %s moved from %s to %s; the rest of the route is planned again: %s → %s",
			order.ID, mv.action, was, mv.node, describeWaits(steps[after.at:]), describeWaits(out[after.at:]))
	}
	return out, nil
}

// repointRest replaces the rest of the order's route from after.at
// (repoint, planRest), which only a spliced plan has: the steps before it,
// which the fleet has, stay as they are with their waits; the new rest's waits
// are planned by the splice. delivery_node becomes the new plan's last drop.
// The carts are walked again over the new plan (domain.Lifts): each lift
// picked before after.at keeps its bin, a new pickup lifts the bin claims
// names for it, and each set-down is where the new plan puts it.
func (d *Dispatcher) repointRest(order *orders.Order, steps []resolvedStep, r planRest, after *spliceFrom) ([]resolvedStep, error) {
	if after == nil || after.at < 0 || after.at > len(steps) {
		return nil, fmt.Errorf("repoint order %d: a rest is replaced only from a step the fleet has not been sent", order.ID)
	}
	plan := append(make([]resolvedStep, 0, after.at+len(r.steps)), steps[:after.at]...)
	inPlan := map[int]int{} // index in r.steps → index in plan
	for i, s := range r.steps {
		if isInsertedWait(s) {
			continue
		}
		inPlan[i] = len(plan)
		plan = append(plan, s)
	}
	out, _, _, err := d.spliceCoreWaitsFrom(d.db, plan, order.ID, *after)
	if err == nil {
		err = d.assertEachWaitGatesItsEntryFrom(out, max(after.at-1, 0))
	}
	if err != nil {
		return nil, fmt.Errorf("repoint order %d: the new rest from step %d cannot be planned: %w", order.ID, after.at, err)
	}
	inOut := splicedPositions(out, after.at)
	claimed := map[int]int64{}
	for _, c := range order.Carts {
		if c.PickStep != nil && *c.PickStep < after.at {
			claimed[*c.PickStep] = c.BinID
		}
	}
	for i, bin := range r.claims {
		if p, ok := inPlan[i]; ok && r.steps[i].Action == protocol.ActionPickup {
			claimed[inOut[p]] = bin
		}
	}
	j, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("repoint order %d: marshal its plan: %w", order.ID, err)
	}
	planned := *order
	planned.StepsJSON = string(j)
	w := planWrite{bins: orders.BinRows{Replace: true, Rows: orders.CartRows(&planned, claimed)}}
	if last := lastDropIndex(out); last >= 0 {
		w.delivery = &out[last].Node
	}
	if err := storePlanText(d.db, order, string(j), w); err != nil {
		return nil, fmt.Errorf("repoint order %d: %w", order.ID, err)
	}
	log.Printf("dispatch: order %d: the rest of its route from step %d is replaced: %d step(s), %s, delivered at %s",
		order.ID, after.at, len(out)-after.at, describeWaits(out[after.at:]), order.DeliveryNode)
	return out, nil
}

// splicedPositions maps each step of the plan the splice was given to its
// index in the plan it returned (out): the steps before from are where they
// were, and from there the splice only inserted its waits, which the plan it
// was given carried none of.
func splicedPositions(out []resolvedStep, from int) map[int]int {
	pos := make(map[int]int, len(out))
	i := 0
	for j, s := range out {
		if j >= from && isInsertedWait(s) {
			continue
		}
		pos[i] = j
		i++
	}
	return pos
}

// moveStep is the edit itself. A moved drop is not the drop a vacate stamp
// was granted for.
func moveStep(s *resolvedStep, mv stepMove) {
	s.Node, s.Group, s.Vacate = mv.node, mv.group, nil
}

// moveStepAndItsWait moves steps[k] and, when it is a pickup with a station
// wait under it (waitsUnderItsLift: a 2-Robot Swap with No staging holds the
// robot under the bin it lifts), that wait too, so the robot is sent to stand
// where the bin now is. A wait before from is one the fleet already has, and
// it is not moved. The pickup re-point that needs it is the lane gate's
// re-bind of a bin a dig moved (rebindGatedPickup).
// PIN: TestDispatcher_ComplexOrder_AWaitInALaneMovesWithItsPickup
func moveStepAndItsWait(steps []resolvedStep, k, from int, mv stepMove) {
	if mv.action == protocol.ActionPickup && k-1 >= from && waitsUnderItsLift(steps, k-1) {
		steps[k-1].Node, steps[k-1].Group = mv.node, mv.group
	}
	moveStep(&steps[k], mv)
}

// followMove is what a moved step carries beside the plan stored (steps):
// delivery_node when the step is the trip's last drop (an interior drop moves
// in the plan alone), source_node when it named the pickup moved, and the
// carts' positions, shift old to new (nil when none moved).
func followMove(order *orders.Order, steps []resolvedStep, mv stepMove, was string, shift map[int]int) planWrite {
	var w planWrite
	switch {
	case mv.action == protocol.ActionDropoff && lastDropIndex(steps) == indexOfMoved(steps, mv, shift):
		w.delivery = &mv.node
	case mv.action == protocol.ActionPickup && order.SourceNode == was:
		w.source = &mv.node
	}
	w.bins.Shift = cartShift(order, shift)
	return w
}

// planWrite is what a plan write carries beside the plan: the columns that
// follow it (nil keeps a column) and what the order's bin rows do.
type planWrite struct {
	delivery, source *string
	bins             orders.BinRows
}

// storePlan is the one write of a live order's stored plan, the door's
// (store.DB.ChangePlan): steps become the plan, with w, in one transaction,
// compare-and-set on the order as its caller read it (order.WaitIndex,
// order.StepsJSON, a live status), and the station is told the plan it sees
// when that changed. On success order follows the write. Refused
// (orders.ErrPlanChangeRefused), nothing was written and order is as read:
// each caller re-reads and retries, or gives the write up, and says which.
func storePlan(db *store.DB, order *orders.Order, steps []resolvedStep, w planWrite) error {
	j, err := json.Marshal(steps)
	if err != nil {
		return fmt.Errorf("marshal order %d's plan: %w", order.ID, err)
	}
	return storePlanText(db, order, string(j), w)
}

// storePlanText is storePlan for a plan in its stored form; "" for an order
// written before its plan, whose columns alone are written.
func storePlanText(db *store.DB, order *orders.Order, stepsJSON string, w planWrite) error {
	if err := db.ChangePlan(orders.PlanChange{ID: order.ID, WaitIndex: order.WaitIndex, StepsWas: order.StepsJSON,
		StepsNow: stepsJSON, DeliveryNode: w.delivery, SourceNode: w.source, Bins: w.bins}); err != nil {
		return fmt.Errorf("store order %d's plan: %w", order.ID, err)
	}
	order.StepsJSON = stepsJSON
	if w.delivery != nil {
		order.DeliveryNode = *w.delivery
	}
	if w.source != nil {
		order.SourceNode = *w.source
	}
	switch {
	case w.bins.Replace:
		order.Carts = cartsOf(w.bins.Rows)
	case w.bins.OpenDropAt != nil:
		for i := range order.Carts {
			c := &order.Carts[i]
			if c.PickStep != nil && c.DropStep == nil && *c.PickStep < *w.bins.OpenDropAt {
				at := *w.bins.OpenDropAt
				c.DropStep = &at
			}
		}
	default:
		shiftCarts(order, w.bins.Shift)
	}
	return nil
}

// indexOfMoved is the moved step's index in the stored plan.
func indexOfMoved(steps []resolvedStep, mv stepMove, shift map[int]int) int {
	if to, ok := shift[mv.at]; ok {
		return to
	}
	return mv.at
}

// isInsertedWait reports whether s is a wait the splice inserts: a lane's or a
// turn's. Every other step is the plan's own.
func isInsertedWait(s resolvedStep) bool {
	return s.Action == protocol.ActionWait && (s.WaitKind == WaitKindLane || s.WaitKind == WaitKindTurn)
}

// planShift maps each step of before that the splice did not insert to its
// index in after, for the steps that moved: the same steps in the same order,
// with Core's waits between them changed.
func planShift(before, after []resolvedStep) map[int]int {
	shift := map[int]int{}
	j := 0
	for i, s := range before {
		if isInsertedWait(s) {
			continue
		}
		for j < len(after) && isInsertedWait(after[j]) {
			j++
		}
		if j < len(after) && i != j {
			shift[i] = j
		}
		j++
	}
	return shift
}

// waitsDiffer reports whether two routes carry different inserted waits.
func waitsDiffer(a, b []resolvedStep) bool {
	return describeWaits(a) != describeWaits(b)
}

// describeWaits names a route's inserted waits for the log: kind and node.
func describeWaits(steps []resolvedStep) string {
	out := ""
	for _, s := range steps {
		if !isInsertedWait(s) {
			continue
		}
		if out != "" {
			out += ", "
		}
		out += s.WaitKind + " wait at " + s.Node
	}
	if out == "" {
		return "no wait"
	}
	return out
}
