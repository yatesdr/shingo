package engine

import (
	"fmt"
	"sort"

	"shingo/protocol"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// changeover_plan_check.go — rule 12 of the changeover rules: the whole plan
// is checked. Across every order a changeover's plan makes:
//
//   - no line position is lifted twice or set down on twice (doubledPositions);
//   - every position the entering style wants a bin on ends with one: the plan
//     sets one down there, a follow-on brings it, the bin standing there
//     stays, untouched, or a live order is bringing it one the entering claim
//     takes (omittedPositions, "left bare");
//   - nothing is set down on a position of the leaving style whose bin the
//     plan does not lift (omittedPositions, "set down on over its bin"). A bin
//     the one answer reads on a position only the entering style uses
//     (binOnNode) is not the plan's to lift: a delivery there meets Core's capacity check for the
//     node, as it always has (PlanPressPositions makes a press position with a
//     bin bound there its own swap; a plain delivery is planned elsewhere, and
//     34 plant pairs, every node seated, plan that today).
//
// A robot's own set-down and later pick-up at one node, in the same order (a
// park, or a relay through staging), counts as neither: the bin it set down
// there is the bin it takes away again. A plan that breaks the rule is refused
// under rule 13 (refuseUnsoundPlan): START places no order.
//
// A retrieve sets down once on its delivery node; its staging hop, when it has
// one, is its own set-down and pick-up. Waits move nothing. Follow-on orders
// are made after a lift and are not in the plan: a position an action owes one
// (NodeAction.FollowOnPositions) counts as set down on for the omissions, and
// not for the doubles.

// handling is how many times a plan lifts a node and sets down on it.
type handling struct {
	lifts, setDowns int
}

// planHandlings is the whole plan's lifts and set-downs by node.
func planHandlings(plan changeover.Plan) map[string]handling {
	all := map[string]handling{}
	for _, a := range plan.Actions {
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			for node, h := range orderHandlings(spec) {
				t := all[node]
				t.lifts, t.setDowns = t.lifts+h.lifts, t.setDowns+h.setDowns
				all[node] = t
			}
		}
	}
	return all
}

// doubledPositions is every line position (positions: a set of both styles'
// positions) the plan lifts more than once or sets down on more than once.
func doubledPositions(plan changeover.Plan, positions map[string]bool) map[string]handling {
	out := map[string]handling{}
	for node, h := range planHandlings(plan) {
		if positions[node] && (h.lifts > 1 || h.setDowns > 1) {
			out[node] = h
		}
	}
	return out
}

// omittedPositions is every position the plan leaves without the bin the
// entering style wants there, or sets a bin down on over the leaving style's
// bin, as places reads the line at START (withLine): position → what is wrong.
// A position is left bare when the entering style wants a bin on it, nothing
// sets one down and no follow-on is owed it, and either no bin stands there or
// the plan lifts it. A bin a live order will set down there, which the
// entering claim takes, counts as standing (places.arriving: its own swap
// mid-flight). places with no reading of the line (a plan of one position)
// checks nothing.
func omittedPositions(plan changeover.Plan, places changeoverPlaces) map[string]string {
	if places.wanted == nil {
		return nil
	}
	h := planHandlings(plan)
	owed := map[string]bool{}
	for _, a := range plan.Actions {
		for _, p := range a.FollowOnPositions {
			owed[p] = true
		}
	}
	out := map[string]string{}
	for p := range places.wanted {
		standing := places.standing[p] || places.arriving[p]
		if h[p].setDowns < 1 && !owed[p] && (!standing || h[p].lifts > 0) {
			out[p] = "left bare"
		}
	}
	for p := range places.leaving {
		if h[p].setDowns > 0 && h[p].lifts == 0 {
			out[p] = "set down on over its bin"
		}
	}
	return out
}

// wholePlanFindings is rule 12's findings as sentences, one per position,
// sorted: the table's check: column (TestChangeoverRules_Table).
func wholePlanFindings(plan changeover.Plan, places changeoverPlaces) []string {
	var out []string
	for p, h := range doubledPositions(plan, places.line) {
		out = append(out, fmt.Sprintf("%s lifted %d times, set down on %d times", p, h.lifts, h.setDowns))
	}
	for p, what := range omittedPositions(plan, places) {
		out = append(out, p+" "+what)
	}
	sort.Strings(out)
	return out
}

// doubledPositionError is a position the plan handles twice (rule 12).
type doubledPositionError struct {
	Node string
	handling
}

func (d *doubledPositionError) Error() string {
	return fmt.Sprintf("node %s: the plan handles it twice (lifted %d times, set down on %d times)", d.Node, d.lifts,
		d.setDowns)
}

// omittedPositionError is a position the plan leaves without its bin or sets
// a bin down on over the one standing there (rule 12).
type omittedPositionError struct {
	Node, What string
}

func (o *omittedPositionError) Error() string {
	return fmt.Sprintf("node %s: the plan leaves it wrong (%s)", o.Node, o.What)
}

// refuseUnsoundPlan puts every action whose orders handle a position rule 12
// finds wrong in error, naming the position, so the plan orders none of them
// and START refuses it whole (rule 13). A position no action handles (a bare
// one nothing was planned at) gets an action of its own in error, when it is a
// process node. places.line nil checks no double; places with no reading of
// the line checks no omission.
func refuseUnsoundPlan(plan *changeover.Plan, places changeoverPlaces, nodes []processes.Node) {
	wrong := map[string]error{}
	for node, h := range doubledPositions(*plan, places.line) {
		wrong[node] = &doubledPositionError{Node: node, handling: h}
	}
	for node, what := range omittedPositions(*plan, places) {
		if wrong[node] == nil {
			wrong[node] = &omittedPositionError{Node: node, What: what}
		}
	}
	if len(wrong) == 0 {
		return
	}
	handled := map[string]bool{}
	for i := range plan.Actions {
		a := &plan.Actions[i]
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			for node := range orderHandlings(spec) {
				err, ok := wrong[node]
				if !ok {
					continue
				}
				handled[node] = true
				if a.Err == nil {
					a.Err = err
				}
			}
		}
	}
	names := make([]string, 0, len(wrong))
	for node := range wrong {
		if !handled[node] {
			names = append(names, node)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if n := findNodeByCoreName(nodes, name); n != nil {
			plan.Actions = append(plan.Actions, changeover.NodeAction{NodeID: n.ID, NodeName: n.Name, CoreNodeName: name,
				Situation: string(SituationAdd), Err: wrong[name]})
		}
	}
}

// orderHandlings is one order's lifts and set-downs by node, leaving out each
// set-down the same order later picks up from again.
func orderHandlings(spec *changeover.OrderSpec) map[string]handling {
	out := map[string]handling{}
	switch {
	case spec == nil:
	case spec.Retrieve != nil:
		if n := spec.Retrieve.DeliveryNode; n != "" {
			out[n] = handling{setDowns: 1}
		}
	case spec.Complex != nil:
		parked := map[string]int{}
		for _, st := range spec.Complex.Steps {
			if st.Node == "" {
				continue
			}
			h := out[st.Node]
			switch st.Action {
			case protocol.ActionDropoff:
				h.setDowns++
				parked[st.Node]++
			case protocol.ActionPickup:
				if parked[st.Node] > 0 {
					parked[st.Node]--
					h.setDowns--
				} else {
					h.lifts++
				}
			}
			out[st.Node] = h
		}
	}
	return out
}
