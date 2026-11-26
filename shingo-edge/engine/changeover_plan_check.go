package engine

import (
	"fmt"
	"sort"

	"shingo/protocol"
	"shingoedge/engine/changeover"
)

// wholePlanDoubles is rule 12 of the changeover rules: across every order the
// plan makes, no line position is lifted twice and none is set down on twice.
// It returns one sentence per position that breaks it, sorted by position, and
// nil for a plan that keeps the rule.
//
// positions are the line positions of both styles (each claim's Positions()):
// a staging spot, a source or a destination may be visited by many orders and
// is not counted. A robot's own set-down and later pick-up at one node, in the
// same order (a park, or a relay through staging), counts as neither: the bin
// it set down there is the bin it takes away again.
//
// A retrieve sets down once on its delivery node; its staging hop, when it has
// one, is its own set-down and pick-up. Waits move nothing. Follow-on orders
// (FollowOns) are made after a lift and are not in the plan, so they are not
// counted here.
//
// Pure: it reads the plan and nothing else. Its reader is the changeover table
// (TestChangeoverRules_Table), which reports its count per row.
func wholePlanDoubles(plan changeover.Plan, positions []string) []string {
	line := make(map[string]bool, len(positions))
	for _, p := range positions {
		if p != "" {
			line[p] = true
		}
	}
	lifts, setDowns := map[string]int{}, map[string]int{}
	for _, a := range plan.Actions {
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			countOrderHandlings(spec, lifts, setDowns)
		}
	}
	var out []string
	for p := range line {
		if lifts[p] > 1 || setDowns[p] > 1 {
			out = append(out, fmt.Sprintf("%s lifted %d times, set down on %d times", p, lifts[p], setDowns[p]))
		}
	}
	sort.Strings(out)
	return out
}

// countOrderHandlings adds one order's lifts and set-downs by node, leaving out
// each set-down the same order later picks up from again.
func countOrderHandlings(spec *changeover.OrderSpec, lifts, setDowns map[string]int) {
	switch {
	case spec == nil:
	case spec.Retrieve != nil:
		if n := spec.Retrieve.DeliveryNode; n != "" {
			setDowns[n]++
		}
	case spec.Complex != nil:
		parked := map[string]int{}
		for _, st := range spec.Complex.Steps {
			if st.Node == "" {
				continue
			}
			switch st.Action {
			case protocol.ActionDropoff:
				setDowns[st.Node]++
				parked[st.Node]++
			case protocol.ActionPickup:
				if parked[st.Node] > 0 {
					parked[st.Node]--
					setDowns[st.Node]--
					continue
				}
				lifts[st.Node]++
			}
		}
	}
}
