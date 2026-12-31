package dispatch

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// repoint_census_test.go — who writes a stored plan (orders.steps_json), found
// in the tree, so a new writer has to arrive here and say what it changes and
// what guards it.
//
// Two censuses, one below the other. The SQL census reads every statement in
// shingo-core that writes the column: the plan-change door's (one transaction,
// compare-and-set on the order as its writer read it, the station told), and
// the few that carry a guard of their own. The call census reads the callers
// of the door: repoint, which moves a step or replaces the rest of a route,
// and storePlan, the one write every plan writer in dispatch goes through.

// TestCensus_RepointIsTheOneStepNodeWriter pins the doors that move a step and
// the writers that store a plan through the door.
func TestCensus_RepointIsTheOneStepNodeWriter(t *testing.T) {
	t.Parallel()
	sources := scanCoreSources(t)
	sameSites(t, "the doors that move a step of a plan", callSites(t, sources, "repoint"), map[string]string{
		"dispatch/place_by_contents.go:repointAtRelease":  "after the splice: a carrier goes where it goes by what it holds, at the release that lifts it",
		"dispatch/lane_gate_choose.go:patchChosenDrop":    "after the splice: the lane gate's slot of its group, chosen when the robot stands at the group's spot",
		"dispatch/lane_gate_release.go:rebindGatedPickup": "after the splice: a dug bin's pickup, moved to the slot of the same lane it stands in",
		"dispatch/loader_place.go:setParkDestination":     "before the splice: a set-down at a dedicated loader member, placed on its spot, another home of its part, a buffer or a vacated slot",
		"dispatch/loader_place.go:placeForContainment":    "before the splice: a contained part's drop, diverted to containment",
		"dispatch/redirect_home.go:redirectClaimed":       "after the splice: the rest after a station wait replaced by one that takes the order's bins home",
	}, "A new door that moves a step goes through repoint and is named here; a step moved any other way after the "+
		"splice keeps waits spliced for where it was (the lane gate refuses that plan on every pass).")

	sameSites(t, "the writers of a stored plan", callSites(t, sources, "storePlan", "storePlanText"), map[string]string{
		"dispatch/repoint.go:repointStep":                    "repoint's: a moved step and the rest of the route",
		"dispatch/repoint.go:repointRest":                    "repoint's: the rest of the route replaced, its carts walked again",
		"dispatch/repoint.go:storePlan":                      "the door's write itself, for a plan not yet in its stored form",
		"dispatch/complex_dispatch.go:persistWidenedPlan":    "before the splice: the pass's group choices, widened pickups and the reserve's by-contents drop (placeByContentsAtReserve)",
		"dispatch/complex_fit.go:storeFitted":                "before the splice: the plan as fitted to the floor, as its robots are sent; the plan as sent rides on it",
		"dispatch/allocator.go:reserveComplexSlots":          "before the splice: a group drop put back to its group (a fungible revert)",
		"dispatch/lane_gate_dispatch.go:buildUnsealedCreate": "the splice itself: the spliced plan, persisted before the create",
		"dispatch/lane_gate_release.go:rebindWaitLane":       "the lane the wait the robot stands at names, never a step's node",
		"dispatch/order_carts.go:DropStoredPlan":             "a plain order's spliced plan, off its row: its robot was not sent and its bin has left the spot the plan lifts at",
		"dispatch/vacate_hold.go:storeHeldSteps":             "a held release's stamps, the turn's mark and the settle mark, never a node",
		"dispatch/vacated_slot.go:persistStepStamp":          "a vacated-slot stamp and its anchor, on a step repoint already moved",
		"dispatch/dig_dwell.go:bindDwellTail":                "a dwelling dig leg's tail, appended after its last wait, with its delivery node and open lift's drop: no step moves",
	}, "A new writer of steps_json goes through storePlan and says here what it writes. One that moves a step's node "+
		"goes through repoint instead.")

	sameSites(t, "the door's write", callSites(t, sources, "ChangePlan"), map[string]string{
		"dispatch/repoint.go:storePlanText": "the one caller: every plan write in dispatch reaches it through storePlan",
	}, "store.DB.ChangePlan is called from storePlanText alone, so every plan write carries the order as its writer "+
		"read it; call storePlan.")
}

// TestCensus_ThePlanIsWrittenThroughTheDoor pins every SQL statement in
// shingo-core that writes orders.steps_json, by the function holding it, and
// the guard each must still carry: the door's (orders.ChangePlanTx) is
// compare-and-set on the wait, the plan as read and a live status, as
// orders.ClaimAppend is; the claim exchange and a home clear's trade leg carry
// their own; the order's birth is not a plan change. A statement is found by
// the column being set, not compared, the way
// TestCensus_NoOrderTheFleetHasIsStillAPlan finds its column's writers.
// MUTATION: `UPDATE orders SET steps_json=$2 WHERE id=$1` in any function
// fails it, naming the file and the function.
func TestCensus_ThePlanIsWrittenThroughTheDoor(t *testing.T) {
	t.Parallel()
	setsPlan := regexp.MustCompile(`(SET\s+|,\s*|^\s*)steps_json\s*=`)
	funcName := regexp.MustCompile(`^func (\([^)]*\) )?(\w+)`)
	bodies := map[string]string{}
	var writers []string
	for p, src := range scanCoreSources(t) {
		p = filepath.ToSlash(p)
		fn := "<package>"
		for line := range strings.SplitSeq(src, "\n") {
			if m := funcName.FindStringSubmatch(line); m != nil {
				fn = m[2]
			}
			site := p + ": " + fn
			bodies[site] += line + "\n"
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if setsPlan.MatchString(line) || strings.Contains(line, "INSERT INTO orders ") {
				if !slices.Contains(writers, site) {
					writers = append(writers, site)
				}
			}
		}
	}
	slices.Sort(writers)

	guarded := map[string]struct {
		what  string
		guard []string
	}{
		"store/orders/plan_change.go: ChangePlanTx": {"the plan-change door: the order at the wait and with the plan its writer read, and live",
			[]string{"wait_index=$2", "steps_json=$3", "status NOT IN"}},
		"store/claim_exchange.go: exchangeHeldPickupTx": {"the claim exchange: the holder at its wait, updated_at and plan, and live; the digger with its plan, acquiring",
			[]string{"wait_index=$4 AND updated_at=$5 AND steps_json=$6 AND status NOT IN", "steps_json=$4 AND %s`, orders.AcquiringSQL"}},
		"store/orders/orders.go: BindTradeLegTx": {"a home clear's partial move becoming a trade leg: no fleet order yet, and live",
			[]string{"vendor_order_id = ''", "status NOT IN"}},
		"store/orders/orders.go: Create": {"the order's birth (the one INSERT, TestCensus_OrdersTableInsertStatements): not a plan change",
			[]string{"INSERT INTO orders ("}},
	}
	var named []string
	for site := range guarded {
		named = append(named, site)
	}
	slices.Sort(named)
	if !slices.Equal(writers, named) {
		var unnamed []string
		for _, w := range writers {
			if _, ok := guarded[w]; !ok {
				unnamed = append(unnamed, w)
			}
		}
		t.Errorf("the statements that write orders.steps_json are in\n  %s\nwant\n  %s\nNot named: %v. A plan "+
			"write goes through the plan-change door: dispatch.storePlan (store.DB.ChangePlan), which writes in one "+
			"transaction guarded on the order as its writer read it and tells the station. A statement that cannot "+
			"carries the door's guard (wait_index, steps_json as read, a live status) and is named here with it.",
			strings.Join(writers, "\n  "), strings.Join(named, "\n  "), unnamed)
	}
	for _, site := range named {
		for _, g := range guarded[site].guard {
			if body, ok := bodies[site]; ok && !strings.Contains(body, g) {
				t.Errorf("%s (%s) no longer carries its guard %q: put it back, or move the write onto the door",
					site, guarded[site].what, g)
			}
		}
	}
}
