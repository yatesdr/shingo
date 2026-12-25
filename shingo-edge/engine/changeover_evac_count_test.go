package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// TestChangeoverEvac_TheCountIsTheSeatsOrTheReleaseIsRefused: with no
// operator count, a changeover evac sends back the seat's count (the landing
// seeds it from Core's, the ticks count it down). The door reads the seat for
// the mode and sends no count: the release declares the seat's count at the
// commit, in the fence's instant, not the count this read saw when the
// changeover's release was loaded. When the seat cannot be read the count is
// unknown: the release is refused rather than sent as release_empty, which
// would clear a carrier that may be full.
func TestChangeoverEvac_TheCountIsTheSeatsOrTheReleaseIsRefused(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "EVAC-COUNT", PayloadCode: "EVAC-PART", UOPCapacity: 20, InitialUOP: 13})
	eng := testEngine(t, db)

	got, err := evacDispositionForTask(eng, processes.NodeTask{ProcessNodeID: nodeID, NodeName: "EVAC-COUNT"}, ReleaseDisposition{})
	if err != nil || got.Mode != DispositionSendPartialBack || got.PartialCount != nil || !got.CountFromSeat() {
		t.Errorf("a counted seat: %+v (%v), want send_partial_back with no count: the seat's, at the commit", got, err)
	}
	got, err = evacDispositionForTask(eng, processes.NodeTask{ProcessNodeID: nodeID + 1000, NodeName: "UNREAD"}, ReleaseDisposition{})
	if err == nil {
		t.Errorf("an unread seat: %+v, want the release refused, not %s", got, got.Mode)
	}
}

// releasesAtLine renders what each release of a leg does at the line node
// LINE, by ordinal: its wait's purpose, then lifts (it picks the line's cart
// up) and sets-down (it leaves a bin there), or "-".
func releasesAtLine(steps []protocol.ComplexOrderStep) string {
	f := release.FactsFromSteps(steps, "LINE")
	var out []string
	for k := range f.Purposes {
		var does []string
		if f.LiftsAt(k, "LINE") {
			does = append(does, "lifts")
		}
		if f.SetsDownAt(k, "LINE") {
			does = append(does, "sets-down")
		}
		if len(does) == 0 {
			does = []string{"-"}
		}
		out = append(out, string(f.PurposeAt(k))+":"+strings.Join(does, ","))
	}
	return strings.Join(out, " ")
}

// builderLegs is the steps every builder writes for a line LINE, its second
// position B: each swap type's part change, the tool change's legs and holds,
// and the shared vectors' steady and changeover legs.
func builderLegs(t *testing.T) map[string][]protocol.ComplexOrderStep {
	t.Helper()
	claim := func(mode protocol.SwapMode, part string) *processes.NodeClaim {
		c := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: protocol.ClaimRoleConsume, InboundSource: "IN",
			InboundStaging: "IN-STG", OutboundStaging: "OUT-STG", OutboundDestination: "OUT", PayloadCode: part}
		if mode != protocol.SwapModeSingleRobot && mode != pressPositionSwapMode {
			c.PairedCoreNode = "B"
		}
		return c
	}
	swap := func(mode protocol.SwapMode) changeoverOrders {
		return BuildSwapChangeoverSteps(claim(mode, "PART"), claim(mode, "NEXT"), "B", "LINE")
	}
	held := func(steps []protocol.ComplexOrderStep, staging string) []protocol.ComplexOrderStep {
		spec := complexSpecWithPayload("LINE", "LINE", append([]protocol.ComplexOrderStep(nil), steps...), true, "")
		holdComplexInbound(spec, "LINE", staging, "")
		return spec.Complex.Steps
	}
	retrieve := func(staging string) []protocol.ComplexOrderStep {
		a := changeover.NodeAction{CoreNodeName: "LINE", SupplyOrder: &changeover.OrderSpec{
			Retrieve: &changeover.RetrieveOrderSpec{SourceNode: "IN", DeliveryNode: "LINE"}}}
		holdInbound(&a, staging, "")
		return a.SupplyOrder.Complex.Steps
	}
	carry := changeover.NodeAction{CoreNodeName: "LINE"}
	setCarryoverRoundTrip(&carry, "OUT-STG", claim(protocol.SwapModeTwoRobotPressIndex, "PART"), claim(protocol.SwapModeTwoRobotPressIndex, "PART"))
	from, to := claim(protocol.SwapModeTwoRobotPressIndex, "PART"), claim(protocol.SwapModeTwoRobotPressIndex, "NEXT")
	cases := map[string][]protocol.ComplexOrderStep{
		"buildToolingEvacSteps, held at staging":              buildToolingEvacSteps(toolChangeTrip{position: "LINE", from: from, to: to, holdAt: "IN-STG"}),
		"buildToolingEvacSteps, held at source":               buildToolingEvacSteps(toolChangeTrip{position: "LINE", from: from, to: to}),
		"setCarryoverRoundTrip":                               carry.SupplyOrder.Complex.Steps,
		"holdInbound, at staging":                             retrieve("IN-STG"),
		"holdInbound, at source":                              retrieve(""),
		"holdComplexInbound at its source, one robot":         held(swap(protocol.SwapModeSingleRobot).EvacSteps(), ""),
		"holdComplexInbound after a READY, one robot":         held(swap(protocol.SwapModeSingleRobot).EvacSteps(), "IN-STG"),
		"holdComplexInbound after a READY, two robots supply": held(swap(protocol.SwapModeTwoRobot).SupplySteps(), "IN-STG"),
	}
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot,
		protocol.SwapModeTwoRobotPressIndex, protocol.SwapModeSequential, pressPositionSwapMode} {
		d := swap(mode)
		if steps := d.EvacSteps(); len(steps) > 0 {
			cases[fmt.Sprintf("swap %s, evac", mode)] = steps
		}
		if steps := d.SupplySteps(); len(steps) > 0 {
			cases[fmt.Sprintf("swap %s, supply", mode)] = steps
		}
	}
	vectors, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	for _, c := range vectors {
		var steps []protocol.ComplexOrderStep
		if json.Unmarshal(c.Steps, &steps) == nil && len(steps) > 0 && !strings.HasPrefix(c.Name, "plain/") {
			cases["vector "+c.Name] = steps
		}
	}
	return cases
}

// TestRelease_NoWaitFollowsTheLastWorkAtTheLine: in every leg a builder writes,
// each wait for the station comes before a lift or a set-down at one of the
// line's positions. So an order whose robot has done its last there, which is
// one a changeover leaves to finish (a leg off the line, orderWorksTheCell),
// never needs another RELEASE, and refusing one while the changeover clears the
// position holds no robot for good.
func TestRelease_NoWaitFollowsTheLastWorkAtTheLine(t *testing.T) {
	t.Parallel()
	line := []string{"LINE", "B", "PAIR", "PRESS", "PRESS-B", "INDEX-B"}
	// late is the first wait for the station after the last lift or set-down at
	// the line, -1 for none.
	late := func(steps []protocol.ComplexOrderStep) int {
		at := -1
		for i, s := range steps {
			switch {
			case s.Action != protocol.ActionWait && slices.Contains(line, s.Node):
				at = -1
			case s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) && at < 0:
				at = i
			}
		}
		return at
	}
	legs := builderLegs(t)
	from := &processes.NodeClaim{CoreNodeName: "PRESS", Role: protocol.ClaimRoleConsume, InboundSource: "MARKET",
		InboundStaging: "IN-STAGING", OutboundStaging: "OUT-STAGING", OutboundDestination: "OUT", PairedCoreNode: "INDEX-B"}
	to := *from
	to.CoreNodeName = "PRESS-B"
	for name, steps := range keepStagedLegs(from, from, &to) {
		legs[name] = steps
	}
	legs["the direct release"] = BuildReleaseSteps(from)
	legs["the staged release"] = BuildStagedReleaseSteps(from)
	legs["the sequential backfill"] = BuildSequentialBackfillSteps(from)
	for _, c := range buildParkVectors(t) {
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		legs["park "+c.Name] = steps
	}
	waits := 0
	for name, steps := range legs {
		for _, s := range steps {
			if s.Action == protocol.ActionWait {
				waits++
			}
		}
		if i := late(steps); i >= 0 {
			t.Errorf("%s: its wait at step %d comes after its last lift or set-down at the line: a changeover would leave "+
				"that robot waiting for a RELEASE nobody is offered. Steps: %+v", name, i, steps)
		}
	}
	if len(legs) < 40 || waits < 40 {
		t.Fatalf("%d legs with %d waits walked: the fixtures no longer reach the builders", len(legs), waits)
	}
	if made := append(BuildSingleSwapSteps(from), stationWait("OUT", release.PurposeSwap)); late(made) != len(made)-1 {
		t.Errorf("a wait made after the last work at the line is not found (%d)", late(made))
	}
}

// TestRelease_EachBuildersReleasesSayWhatTheyLiftAndSetDown is the release
// facts over the steps every builder writes: for each station wait, by
// ordinal, whether its release lifts the line's cart and whether it sets a bin
// down there. The count ships at the release that lifts (liftsCartAt), so a
// leg with two waits answers for each: a one-robot part change held for the
// tooling lifts at READY and only sets down at Tooling done.
func TestRelease_EachBuildersReleasesSayWhatTheyLiftAndSetDown(t *testing.T) {
	t.Parallel()
	cases := builderLegs(t)
	want := map[string]string{
		"buildToolingEvacSteps, held at source":                          "tooling_done:sets-down",
		"buildToolingEvacSteps, held at staging":                         "tooling_done:sets-down",
		"holdComplexInbound at its source, one robot":                    "ready:lifts tooling_done:sets-down",
		"holdComplexInbound after a READY, one robot":                    "ready:lifts tooling_done:sets-down",
		"holdComplexInbound after a READY, two robots supply":            "ready:- tooling_done:sets-down",
		"holdInbound, at source":                                         "tooling_done:sets-down",
		"holdInbound, at staging":                                        "tooling_done:sets-down",
		"setCarryoverRoundTrip":                                          "tooling_done:sets-down",
		"swap press_position, supply":                                    "ready:lifts,sets-down",
		"swap sequential, supply":                                        "ready:lifts,sets-down",
		"swap single_robot, evac":                                        "ready:lifts,sets-down",
		"swap two_robot, evac":                                           "ready:lifts",
		"swap two_robot, supply":                                         "ready:sets-down",
		"swap two_robot_press_index, evac":                               "ready:lifts",
		"swap two_robot_press_index, supply":                             "ready:sets-down",
		"vector sequential/consume/changeover/A":                         "ready:lifts,sets-down",
		"vector sequential/consume/steady/A":                             "swap:lifts",
		"vector sequential/produce/changeover/A":                         "ready:lifts,sets-down",
		"vector sequential/produce/steady/A":                             "swap:lifts",
		"vector single_robot/consume/changeover/B":                       "ready:lifts,sets-down",
		"vector single_robot/consume/steady/A":                           "swap:lifts,sets-down",
		"vector single_robot/produce/changeover/B":                       "ready:lifts,sets-down",
		"vector single_robot/produce/steady/A":                           "swap:lifts,sets-down",
		"vector two_robot/consume/changeover/evac":                       "ready:lifts",
		"vector two_robot/consume/changeover/supply":                     "ready:sets-down",
		"vector two_robot/consume/steady/A":                              "swap:sets-down",
		"vector two_robot/consume/steady/B":                              "swap:lifts",
		"vector two_robot/produce/changeover/evac":                       "ready:lifts",
		"vector two_robot/produce/changeover/supply":                     "ready:sets-down",
		"vector two_robot/produce/steady/A":                              "swap:sets-down",
		"vector two_robot/produce/steady/B":                              "swap:lifts",
		"vector two_robot_press_index/consume/changeover/evac":           "ready:lifts",
		"vector two_robot_press_index/consume/changeover/supply":         "ready:sets-down",
		"vector two_robot_press_index/consume/flipped/changeover/evac":   "ready:lifts",
		"vector two_robot_press_index/consume/flipped/changeover/supply": "ready:sets-down",
		"vector two_robot_press_index/consume/flipped/steady/A":          "swap:lifts",
		"vector two_robot_press_index/consume/flipped/steady/B":          "swap:sets-down",
		"vector two_robot_press_index/consume/steady/A":                  "swap:lifts",
		"vector two_robot_press_index/consume/steady/B":                  "swap:sets-down",
		"vector two_robot_press_index/produce/changeover/evac":           "ready:lifts",
		"vector two_robot_press_index/produce/changeover/supply":         "ready:sets-down",
		"vector two_robot_press_index/produce/flipped/changeover/evac":   "ready:lifts",
		"vector two_robot_press_index/produce/flipped/changeover/supply": "ready:sets-down",
		"vector two_robot_press_index/produce/flipped/steady/A":          "swap:lifts",
		"vector two_robot_press_index/produce/flipped/steady/B":          "swap:sets-down",
		"vector two_robot_press_index/produce/steady/A":                  "swap:lifts",
		"vector two_robot_press_index/produce/steady/B":                  "swap:sets-down",
	}
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		got := releasesAtLine(cases[name])
		if w, ok := want[name]; !ok || got != w {
			t.Errorf("%s: releases %q, want %q", name, got, w)
		}
	}
	for name := range want {
		if _, ok := cases[name]; !ok {
			t.Errorf("%s is in the table but no builder wrote it", name)
		}
	}
}

// TestChangeoverLift_EachModesLifterIsToldFromItsSteps is the table the
// changeover's release rule reads: per swap mode, the one release that lifts
// the line's cart, as leg (task pointer, assignSwap) @ its wait's purpose
// (liftsCartAt asks the release the leg is at). On a consume release that leg
// carries the count (evacDispositionForTask); every other release carries none.
// Swap legs are the shared vectors' (shared/comingvectors); tooling, held and
// per-position shapes the builders'. Sequential's lifter is its one order. A
// tool change lifts at START, before its only wait: "none". A part change held
// for the tooling (holdComplexInbound after a READY) gives a leg two station
// waits: it lifts at READY, and its Tooling done lifts nothing.
func TestChangeoverLift_EachModesLifterIsToldFromItsSteps(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"single_robot/swap":          "B (evac)@ready",
		"sequential/swap":            "A (supply)@ready",
		"two_robot/swap":             "evac (evac)@ready",
		"two_robot_press_index/swap": "evac (evac)@ready",
		"press_position/swap":        "A (supply)@ready",
		"tool_change":                "none",
		"single_robot/held":          "B (evac)@ready",
		"two_robot/held":             "evac (evac)@ready",
	}
	pointer := map[string]string{"A": "supply", "B": "evac", "evac": "evac", "supply": "supply"}
	lifters := map[string][]string{} // a shape (mode, role, geometry, situation) → its lifting releases
	shapes := map[string]string{}    // a shape → its row of the table
	leg := func(shape, row, name string, steps []protocol.ComplexOrderStep) {
		shapes[shape] = row
		f := release.FactsFromSteps(steps, "LINE")
		for k := range f.Purposes {
			if f.LiftsAt(k, "LINE") {
				lifters[shape] = append(lifters[shape], name+" ("+pointer[name]+")@"+string(f.PurposeAt(k)))
			}
		}
	}
	held := func(steps []protocol.ComplexOrderStep) []protocol.ComplexOrderStep {
		if len(steps) == 0 {
			return nil
		}
		spec := complexSpecWithPayload("LINE", "LINE", append([]protocol.ComplexOrderStep(nil), steps...), true, "")
		holdComplexInbound(spec, "LINE", "IN-STG", "")
		return spec.Complex.Steps
	}
	twoWaits := map[string]bool{} // a held shape → one of its legs has two station waits
	cases, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	for _, c := range cases {
		parts := strings.Split(c.Name, "/")
		if len(parts) < 4 || parts[len(parts)-2] != "changeover" {
			continue
		}
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		leg(strings.Join(parts[:len(parts)-1], "/"), parts[0]+"/swap", parts[len(parts)-1], steps)
	}
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot,
		protocol.SwapModeTwoRobotPressIndex, protocol.SwapModeSequential, pressPositionSwapMode} {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
			from := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: role, InboundSource: "IN",
				InboundStaging: "IN-STG", OutboundStaging: "OUT-STG", OutboundDestination: "OUT", PayloadCode: "PART"}
			if mode != protocol.SwapModeSingleRobot && mode != pressPositionSwapMode {
				from.PairedCoreNode = "B"
			}
			to := *from
			to.PayloadCode = "NEXT"
			tool := clearingAction(from, &to, "LINE", "IN-STG")
			leg(fmt.Sprintf("tool_change/%s/%s", mode, role), "tool_change", "A", tool.SupplyOrder.Complex.Steps)
			if mode == protocol.SwapModeSingleRobot || mode == protocol.SwapModeTwoRobot {
				shape, row, d := fmt.Sprintf("%s/%s/held", mode, role), string(mode)+"/held",
					BuildSwapChangeoverSteps(from, &to, "B", "LINE")
				names, legs := []string{"A", "B"}, [][]protocol.ComplexOrderStep{held(d.SupplySteps()), held(d.EvacSteps())}
				if d.supply != nil && d.evac != nil {
					names = []string{"supply", "evac"}
				}
				for i, steps := range legs {
					leg(shape, row, names[i], steps)
					twoWaits[shape] = twoWaits[shape] || len(release.FactsFromSteps(steps, "LINE").Purposes) == 2
				}
				if !twoWaits[shape] {
					t.Errorf("%s: no leg has two station waits: the held shape is not built", shape)
				}
			}
			if mode != pressPositionSwapMode {
				continue
			}
			shape, row, d := fmt.Sprintf("%s/%s/swap", mode, role), string(mode)+"/swap",
				BuildSwapChangeoverSteps(from, &to, "B", "LINE")
			if d.supply != nil && d.evac != nil {
				leg(shape, row, "evac", d.EvacSteps())
				leg(shape, row, "supply", d.SupplySteps())
				continue
			}
			leg(shape, row, "A", d.SupplySteps())
			leg(shape, row, "B", d.EvacSteps())
		}
	}
	names := make([]string, 0, len(shapes))
	for shape := range shapes {
		names = append(names, shape)
	}
	sort.Strings(names)
	rows := map[string]bool{}
	for _, shape := range names {
		row, got := shapes[shape], "none"
		rows[row] = true
		switch len(lifters[shape]) {
		case 0:
		case 1:
			got = lifters[shape][0]
		default:
			t.Errorf("%s: %d releases lift the line's cart (%v): the count cannot be told to one", shape,
				len(lifters[shape]), lifters[shape])
			continue
		}
		if got != want[row] {
			t.Errorf("%s: the line's cart is lifted by %s; the table says %s (row %s)", shape, got, want[row], row)
		}
	}
	for row := range want {
		if !rows[row] {
			t.Errorf("row %s is in the table but no shape reached it", row)
		}
	}
}
