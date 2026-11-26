package engine

import (
	"fmt"
	"sort"

	"shingo/protocol"
	"shingoedge/engine/changeover"
)

// changeover_plan_check.go — rule 12 of the changeover rules: across every
// order a changeover's plan makes, no line position is lifted twice and none is
// set down on twice. A robot's own set-down and later pick-up at one node, in
// the same order (a park, or a relay through staging), counts as neither: the
// bin it set down there is the bin it takes away again. A plan that breaks the
// rule is refused under rule 13 (refuseDoubledPositions): START places no order.
//
// A retrieve sets down once on its delivery node; its staging hop, when it has
// one, is its own set-down and pick-up. Waits move nothing. Follow-on orders
// (FollowOns) are made after a lift and are not in the plan, so they are not
// counted.

// handling is how many times a plan lifts a node and sets down on it.
type handling struct {
	lifts, setDowns int
}

// doubledPositions is every line position (positions: a set of both styles'
// positions) the plan lifts more than once or sets down on more than once.
func doubledPositions(plan changeover.Plan, positions map[string]bool) map[string]handling {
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
	out := map[string]handling{}
	for node, h := range all {
		if positions[node] && (h.lifts > 1 || h.setDowns > 1) {
			out[node] = h
		}
	}
	return out
}

// wholePlanDoubles is doubledPositions as sentences, one per position, sorted:
// the table's check: column (TestChangeoverRules_Table).
func wholePlanDoubles(plan changeover.Plan, positions []string) []string {
	set := make(map[string]bool, len(positions))
	for _, p := range positions {
		if p != "" {
			set[p] = true
		}
	}
	var out []string
	for p, h := range doubledPositions(plan, set) {
		out = append(out, fmt.Sprintf("%s lifted %d times, set down on %d times", p, h.lifts, h.setDowns))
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

// refuseDoubledPositions puts every action whose orders handle a doubled line
// position in error, naming the position, so the plan orders none of them and
// START refuses it whole (rule 13). positions nil checks nothing (a plan built
// with no places of either style).
func refuseDoubledPositions(plan *changeover.Plan, positions map[string]bool) {
	doubled := doubledPositions(*plan, positions)
	if len(doubled) == 0 {
		return
	}
	for i := range plan.Actions {
		a := &plan.Actions[i]
		if a.Err != nil {
			continue
		}
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			for node := range orderHandlings(spec) {
				if h, ok := doubled[node]; ok && a.Err == nil {
					a.Err = &doubledPositionError{Node: node, handling: h}
				}
			}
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
