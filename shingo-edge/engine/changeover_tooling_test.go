package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// ---------------------------------------------------------------------------
// TOOLING IS A DECORATOR, NOT A COMPETITOR.
//
// AND SHINGO NEVER TOUCHES TOOLING. The tool change is human work done at the
// asset — press, weld cell, whatever it is. What shingo owes it is FLOOR SPACE
// and TIMING: get the material off the marked positions quickly so the people have
// room to set up, and hold the incoming material somewhere out of the cell
// until they say they are done, instead of delivering it to line nodes a human
// is standing in. Some cells change over without evacuating at all, because
// their tool change happens internally.
//
// So a marked press ALWAYS gets tooling treatment, and treatment means exactly
// two things: its marked positions are CLEARED, and every bin coming back to the
// press waits at inbound staging until the operator marks the change done.
// Bin type never disqualifies it, and neither does the incoming style running
// on different nodes.
//
// CLEARED MEANS NORMAL ROUTING. A marked position's bin goes wherever that cell's
// bins ordinarily go — its unloader, its buffer, its market: the outgoing
// claim's outbound — and the leg the pipeline already planned is left alone.
// There is no destination of the tool change's own, and no bay.
//
// The three shapes below are the three ways a changeover can present that
// rule. Before the decorator, the first two produced NO tooling behaviour at
// all — the same-bin-type case was the only one that worked, because it was
// the only one whose diff still carried two_robot_press_index by the time the
// staged fan-out's predicate looked at it.
// ---------------------------------------------------------------------------

// stepString renders one order's steps as "pickup@A,dropoff@B" so a shape
// mismatch reads as a diff rather than as a struct dump.
func stepString(spec *changeover.OrderSpec) string {
	if spec == nil {
		return "<nil>"
	}
	if spec.Retrieve != nil {
		return fmt.Sprintf("retrieve(source=%s,delivery=%s)", spec.Retrieve.SourceNode, spec.Retrieve.DeliveryNode)
	}
	if spec.Complex == nil {
		return "<empty>"
	}
	parts := make([]string, 0, len(spec.Complex.Steps))
	for _, s := range spec.Complex.Steps {
		p := s.Action + "@" + s.Node
		if s.Action == "wait" && s.Node == "" {
			p = "wait@<bare>"
		}
		if s.Empty {
			p += "(empty)"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ",")
}

// actionFor finds the planned action for a core node.
func actionFor(t *testing.T, p changeover.Plan, coreNode string) changeover.NodeAction {
	t.Helper()
	for _, a := range p.Actions {
		if a.CoreNodeName == coreNode {
			return a
		}
	}
	var have []string
	for _, a := range p.Actions {
		have = append(have, a.CoreNodeName)
	}
	t.Fatalf("no action planned for %s — plan covers %s", coreNode, strings.Join(have, ","))
	return changeover.NodeAction{}
}

// allSteps is every step of both of an action's orders, for the "does this
// shape mention X anywhere" assertions.
func allSteps(a changeover.NodeAction) string {
	return stepString(a.SupplyOrder) + " | " + stepString(a.EvacOrder)
}

// outboundOf is where this action disposes of the bin it lifts off its own
// position: the first dropoff after the pickup at the position, across both orders.
//
// It exists because "did the decorator steer the outbound leg" is now a
// question about ONE step, and comparing whole shapes cannot answer it — a
// marked and an unmarked position differ on the inbound half by design.
func outboundOf(t *testing.T, a changeover.NodeAction) string {
	t.Helper()
	for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		seen := false
		for _, s := range spec.Complex.Steps {
			if s.Action == protocol.ActionPickup && s.Node == a.CoreNodeName {
				seen = true
				continue
			}
			if seen && s.Action == protocol.ActionDropoff {
				return s.Node
			}
		}
	}
	return "<none>"
}

// toolingTestPlan runs the changeover pipeline exactly as planChangeover does —
// every diff post-processor, then the plan build — and returns the finished
// plan. This is the seam the decorator has to work at: whatever the pipeline
// produced, tooling edits it.
func toolingTestPlan(t *testing.T, from, to []processes.NodeClaim, binTypes map[string]string, nodeNames ...string) changeover.Plan {
	t.Helper()
	return toolingTestPlanSeated(t, from, to, binTypes, nil, nodeNames...)
}

// toolingTestPlanSeated is toolingTestPlan with the seats the planner reads
// (nodeStateAt): the vacancy fan-out and ApplyNodeState run as planChangeover
// runs them. nil reads no seat, which changes nothing.
func toolingTestPlanSeated(t *testing.T, from, to []processes.NodeClaim, binTypes map[string]string,
	state func(string) NodeState, nodeNames ...string) changeover.Plan {
	t.Helper()
	diffs := DiffStyleClaims(from, to)
	diffs = PlanPressPositions(diffs, binTypes, state)
	diffs = ApplyNodeState(diffs, state)

	nodes := make([]processes.Node, 0, len(nodeNames))
	for i, n := range nodeNames {
		nodes = append(nodes, processes.Node{ID: int64(i + 1), CoreNodeName: n, Name: n})
	}
	return BuildChangeoverPlan(diffs, nodes, false, nil, planToolingChangeover(from, to), changeoverPlaces{})
}

// pressClaim builds a press-index claim. Marks belong on the OUTGOING claim;
// inboundStaging on the INCOMING one.
func pressClaim(node, paired, payload string) processes.NodeClaim {
	return processes.NodeClaim{
		CoreNodeName:        node,
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         payload,
		PairedCoreNode:      paired,
		OutboundDestination: "MARKET",
		InboundSource:       "EMPTIES",
	}
}

// ---------------------------------------------------------------------------
// SHAPE 1 — marked + same node + different bin type. THE N1 CASE.
// ---------------------------------------------------------------------------

// TestToolingBeatsRelabel is the contract in one sentence: a marked position gets
// tooling treatment even when the changeover also changes bin type.
//
// The bin-type fan-out rewrites the diff's SwapMode to press_position, and the
// staged fan-out's predicate required two_robot_press_index — so the press that
// most needs a tool change (its carriers are physically different) was the one
// shape that silently got none. Marked beats relabel.
func TestToolingBeatsRelabel(t *testing.T) {
	t.Parallel()
	from := pressClaim("PRESS", "PRESS_B", "PART-A")
	from.ChangeoverEvacNodes = []string{"PRESS"}

	to := pressClaim("PRESS", "PRESS_B", "PART-B")
	to.InboundStaging = "IN-STAGE"

	binTypes := map[string]string{"PART-A": "BIG", "PART-B": "SMALL"}
	plan := toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
		binTypes, "PRESS", "PRESS_B")

	// The MARKED position: cleared by NORMAL ROUTING, and its replacement holds at
	// staging until the operator marks the change done.
	marked := actionFor(t, plan, "PRESS")
	got := allSteps(marked)
	if !strings.Contains(got, "wait@IN-STAGE") {
		t.Errorf("marked position PRESS does not hold its incoming bin at inbound staging.\n"+
			"steps = %s\n"+
			"Tooling is literally just adding a staging step for inbound: the new bin waits "+
			"out of the cell while a human is inside it.", got)
	}
	if !strings.Contains(got, "dropoff@MARKET") {
		t.Errorf("marked position PRESS lost its ordinary clearance destination.\n"+
			"steps = %s\n"+
			"A marked position is cleared by NORMAL ROUTING — wherever this cell's bins "+
			"ordinarily go. The decorator does not own the outbound side.", got)
	}

	// An UNMARKED position of the marked press is not part of the tool change:
	// it gets its ordinary changeover, released by its own Ready press, and its
	// carrier is not held for Tooling done. The engineer marks what must be clear.
	unmarked := actionFor(t, plan, "PRESS_B")
	ugot := allSteps(unmarked)
	if strings.Contains(ugot, "wait@IN-STAGE") || !strings.Contains(ugot, "wait@PRESS_B") {
		t.Errorf("unmarked position PRESS_B is not its ordinary changeover.\n"+
			"steps = %s\n"+
			"It opens with its own Ready wait and holds nothing for Tooling done.", ugot)
	}

	// The OUTBOUND half of a marked position is indistinguishable from an
	// unmarked one. That is by design: clearing a position is not a different
	// journey, it is the same journey done now.
	if outboundOf(t, marked) != outboundOf(t, unmarked) {
		t.Errorf("marked position PRESS clears to %q but unmarked PRESS_B to %q.\n"+
			"Both are ordinary evacuations to the same place; a difference here means the "+
			"decorator is steering the outbound leg.",
			outboundOf(t, marked), outboundOf(t, unmarked))
	}
}

// ---------------------------------------------------------------------------
// SHAPE 2 — marked + DISJOINT nodes. The incoming style runs elsewhere.
// ---------------------------------------------------------------------------

// TestToolingAcrossDisjointNodes pins the owner's second shape: style 1 on
// PLN_001/PLN_002, style 2 on PLN_005/PLN_006. No node is in both styles, so
// the marked positions are Drops and the new positions are Adds, and the old staged
// fan-out — which required FromClaim AND ToClaim on one diff — contributed
// nothing at all: the tooling bins went to the ordinary evac destination and
// the new material was delivered straight to lineside with no hold.
//
// THIS IS ALSO THE CROSS-MODE PIN. DiffStyleClaims produces only PLN_001(drop)
// and PLN_005(add) — the two claim ROWS. The extension positions PLN_002(drop) and
// PLN_006(add) exist solely because PlanPressPositions synthesizes them,
// verified by tracing the passes. So the assertions below on PLN_002 and
// PLN_006 are assertions that the decorator correctly edits legs planned from
// its synthesized diffs — the one ordering interaction the two have, and it is
// safe by construction: the press positions make diffs, the decorator edits
// the plan those diffs produced, so neither can preempt the other. PLN_006 has
// never had a carrier leave it, so it is an Add, not a swap that would lift
// at a node nothing is known to stand on.
func TestToolingAcrossDisjointNodes(t *testing.T) {
	t.Parallel()
	from := pressClaim("PLN_001", "PLN_002", "PART-A")
	from.ChangeoverEvacNodes = []string{"PLN_001", "PLN_002"}

	to := pressClaim("PLN_005", "PLN_006", "PART-A")
	to.InboundStaging = "IN-STAGE"

	binTypes := map[string]string{"PART-A": "BIG"}
	plan := toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
		binTypes, "PLN_001", "PLN_002", "PLN_005", "PLN_006")

	// Both marked positions are CLEARED, by normal routing. The point of the shape
	// is that they are cleared AT ALL: the old fan-out required FromClaim AND
	// ToClaim on one diff, so on disjoint nodes it contributed nothing — no
	// clearance guarantee on this side and no hold on the other.
	for _, position := range []string{"PLN_001", "PLN_002"} {
		a := actionFor(t, plan, position)
		got := allSteps(a)
		if !strings.Contains(got, "pickup@"+position) {
			t.Errorf("marked position %s is never cleared.\nsteps = %s\n"+
				"The rule holds across every changeover shape — the incoming style running on "+
				"different nodes does not make these bins any less in the way of the setup.",
				position, got)
		}
		if dest := outboundOf(t, a); dest != "MARKET" {
			t.Errorf("marked position %s clears to %q, not to its ordinary destination.\nsteps = %s\n"+
				"With no override, clearance is normal routing.", position, dest, got)
		}
	}

	// Every new position is a delivery, and it holds behind tooling-done.
	// Nothing is known to stand on either (no seat is read here), so neither
	// lifts first: a lift at an empty node holds the order at Core. The press's
	// own node holds at its inbound staging; its paired position has no spot of
	// its own, so its carrier waits at its source and is lifted on the release
	// (owner, fifth answers, 2026-11-28, rule 1).
	for position, hold := range map[string]string{"PLN_005": "wait@IN-STAGE", "PLN_006": "wait@EMPTIES,pickup@EMPTIES"} {
		a := actionFor(t, plan, position)
		got := allSteps(a)
		if a.Situation != string(SituationAdd) || strings.Contains(got, "pickup@"+position) {
			t.Errorf("new position %s planned %s.\nsteps = %s\nA position only the incoming style uses "+
				"is a delivery unless a bin is known to be bound there.", position, a.Situation, got)
		}
		if !strings.Contains(got, hold) {
			t.Errorf("new position %s takes delivery with no tooling hold (want %s).\nsteps = %s\n"+
				"A human is inside the cell. Material must wait (at its staging, else at its source) and move in "+
				"on the operator's release, not drive straight to lineside.", position, hold, got)
		}
	}
}

// ---------------------------------------------------------------------------
// SHAPE 3 — REGRESSION PIN. Marked + same node + SAME bin type.
// ---------------------------------------------------------------------------

// TestToolingSameBinTypeKeepsTheProvenShape is the pin on the one shape that
// already worked. The sim proved it end to end on 2026-08-24:
//
//	pickup@POSITION -> dropoff@EVAC-DEST -> pickup@SRC -> wait@STAGE -> dropoff@POSITION
//
// on the press's own node. Its paired position has no spot of its own, so its
// carrier waits at its source and is lifted on the release (owner, fifth
// answers, 2026-11-28, rule 1; before it the paired position held at the
// press's staging too, a second carrier on one node):
//
//	pickup@POSITION -> dropoff@EVAC-DEST -> wait@SRC -> pickup@SRC -> dropoff@POSITION
//
// The decorator refactor must not change it. This is also the case that proves
// per-position granularity is not optional: the whole-cell press-index builder
// evacuates only the FRONT position and INDEXES the paired bin forward onto it,
// which is exactly the motion a tool change forbids. So a marked press has to
// reach one action per marked position however it got here.
func TestToolingSameBinTypeKeepsTheProvenShape(t *testing.T) {
	t.Parallel()
	from := pressClaim("PRESS", "PRESS_B", "PART-A")
	from.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}

	to := pressClaim("PRESS", "PRESS_B", "PART-A")
	to.InboundStaging = "IN-STAGE"

	binTypes := map[string]string{"PART-A": "BIG"}
	plan := toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
		binTypes, "PRESS", "PRESS_B")

	want := map[string]string{
		"PRESS":   "pickup@PRESS,dropoff@MARKET,pickup@EMPTIES(empty),wait@IN-STAGE,dropoff@PRESS",
		"PRESS_B": "pickup@PRESS_B,dropoff@MARKET,wait@EMPTIES,pickup@EMPTIES(empty),dropoff@PRESS_B",
	}
	for position, wantSteps := range want {
		a := actionFor(t, plan, position)
		if a.Err != nil {
			t.Fatalf("%s: planning failed: %v", position, a.Err)
		}
		if got := stepString(a.SupplyOrder); got != wantSteps {
			t.Errorf("%s supply steps =\n  %s\nwant\n  %s\n"+
				"This is the shape the sim proved on the floor; the refactor must reproduce it "+
				"exactly, and it must come out of the decorator rather than a second mechanism.",
				position, got, wantSteps)
		}
		if a.EvacOrder != nil {
			t.Errorf("%s: a staged position evacuation is ONE robot's order; got a second: %s",
				position, stepString(a.EvacOrder))
		}
	}
	// Exactly two actions — one per marked position, and no leftover whole-cell
	// action for the press itself.
	if n := len(plan.Actions); n != 2 {
		var have []string
		for _, a := range plan.Actions {
			have = append(have, a.CoreNodeName+"("+a.LogTag+")")
		}
		t.Errorf("plan has %d actions (%s), want exactly 2 — one per marked position.\n"+
			"A leftover whole-cell action means the press is being evacuated twice, once with "+
			"the index motion a tool change forbids.", n, strings.Join(have, ","))
	}
}

// TestToolChange_ThePairedPositionWaitsAtItsPick pins rule 2 of the owner's
// fifth answers (2026-11-28, the picker): an Index Swap's paired position's new
// bin waits where the plant picked for it (changeover_paired_staging), else at
// its source; its own node at its inbound staging, as before. The pick is the
// marking claim's, and the entering claim's when it picks for the same
// position, as the own node's inbound staging is read (toolChangeHoldAt).
func TestToolChange_ThePairedPositionWaitsAtItsPick(t *testing.T) {
	t.Parallel()
	from := pressClaim("PRESS", "PRESS_B", "PART-A")
	from.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}
	from.InboundStaging, from.ChangeoverPairedStaging = "IN-STAGE", "BACK-STAGE"
	to := pressClaim("PRESS", "PRESS_B", "PART-A")
	steps := func(to processes.NodeClaim) map[string]string {
		plan := toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
			map[string]string{"PART-A": "BIG"}, "PRESS", "PRESS_B")
		out := map[string]string{}
		for _, n := range []string{"PRESS", "PRESS_B"} {
			a := actionFor(t, plan, n)
			if a.Err != nil {
				t.Fatalf("%s: planning failed: %v", n, a.Err)
			}
			out[n] = stepString(a.SupplyOrder)
		}
		return out
	}
	want := map[string]string{
		"PRESS":   "pickup@PRESS,dropoff@MARKET,pickup@EMPTIES(empty),wait@IN-STAGE,dropoff@PRESS",
		"PRESS_B": "pickup@PRESS_B,dropoff@MARKET,pickup@EMPTIES(empty),wait@BACK-STAGE,dropoff@PRESS_B",
	}
	for n, got := range steps(to) {
		if got != want[n] {
			t.Errorf("the marking claim picks BACK-STAGE for PRESS_B: %s steps =\n  %s\nwant\n  %s", n, got, want[n])
		}
	}
	to.ChangeoverPairedStaging = "TO-BACK-STAGE"
	want["PRESS_B"] = "pickup@PRESS_B,dropoff@MARKET,pickup@EMPTIES(empty),wait@TO-BACK-STAGE,dropoff@PRESS_B"
	if got := steps(to)["PRESS_B"]; got != want["PRESS_B"] {
		t.Errorf("the entering claim picks TO-BACK-STAGE for PRESS_B too: steps =\n  %s\nwant\n  %s", got, want["PRESS_B"])
	}
	from.ChangeoverPairedStaging, to.ChangeoverPairedStaging = "", ""
	want["PRESS_B"] = "pickup@PRESS_B,dropoff@MARKET,wait@EMPTIES,pickup@EMPTIES(empty),dropoff@PRESS_B"
	if got := steps(to)["PRESS_B"]; got != want["PRESS_B"] {
		t.Errorf("nothing picked for PRESS_B: it waits at its source: steps =\n  %s\nwant\n  %s", got, want["PRESS_B"])
	}
}

// TestToolChange_ThePreviewSaysWhereEachNewBinWaits: the preview's hold
// (changeover.PreviewSpec.Hold, the Go screen's sentence) read off the legs the
// planner builds, on each shape a tool change has: the own node held at its
// pick, the paired position at its source, the same bin out and back, the
// positions an incoming style adds, and no hold on a leg no tool change
// touches (owner, sixth answers, 2026-11-28, item 7).
func TestToolChange_ThePreviewSaysWhereEachNewBinWaits(t *testing.T) {
	t.Parallel()
	holdAt := func(plan changeover.Plan, node string) *changeover.PreviewHold {
		t.Helper()
		a := actionFor(t, plan, node)
		if a.Err != nil {
			t.Fatalf("%s: planning failed: %v", node, a.Err)
		}
		if a.EvacOrder != nil && changeover.ToPreviewSpec(a.EvacOrder).Hold != nil {
			t.Errorf("%s: the evac order carries a hold: %s", node, stepString(a.EvacOrder))
		}
		return changeover.ToPreviewSpec(a.SupplyOrder).Hold
	}
	check := func(what string, plan changeover.Plan, want map[string]*changeover.PreviewHold) {
		t.Helper()
		for node, w := range want {
			got := holdAt(plan, node)
			if (got == nil) != (w == nil) || (got != nil && *got != *w) {
				t.Errorf("%s: %s hold = %+v, want %+v\nsteps = %s", what, node, got, w,
					stepString(actionFor(t, plan, node).SupplyOrder))
			}
		}
	}
	part := map[string]string{"PART-A": "BIG"}

	from := pressClaim("PRESS", "PRESS_B", "PART-A")
	from.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}
	to := pressClaim("PRESS", "PRESS_B", "PART-A")
	to.InboundStaging = "IN-STAGE"
	check("the proven shape", toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to}, part, "PRESS", "PRESS_B"),
		map[string]*changeover.PreviewHold{
			"PRESS":   {At: "IN-STAGE", From: "EMPTIES", ClearedTo: "MARKET"},
			"PRESS_B": {At: "EMPTIES", AtSource: true, From: "EMPTIES", ClearedTo: "MARKET"},
		})

	out, in := carryoverPress(domain.CarryoverOutboundStaging)
	check("out and back", toolingTestPlan(t, []processes.NodeClaim{out}, []processes.NodeClaim{in}, part, "PRESS", "PRESS_B"),
		map[string]*changeover.PreviewHold{"PRESS": {At: "OUT-STAGE", From: "PRESS"}})

	left := pressClaim("PLN_001", "PLN_002", "PART-A")
	left.ChangeoverEvacNodes = []string{"PLN_001", "PLN_002"}
	added := pressClaim("PLN_005", "PLN_006", "PART-A")
	added.InboundStaging = "IN-STAGE"
	check("the positions an incoming style adds",
		toolingTestPlan(t, []processes.NodeClaim{left}, []processes.NodeClaim{added}, part, "PLN_001", "PLN_002", "PLN_005", "PLN_006"),
		map[string]*changeover.PreviewHold{
			"PLN_005": {At: "IN-STAGE", From: "EMPTIES"},
			"PLN_006": {At: "EMPTIES", AtSource: true, From: "EMPTIES"},
		})

	unmarked := pressClaim("PRESS", "PRESS_B", "PART-A")
	unmarked.ChangeoverEvacNodes = []string{"PRESS"}
	relabel := pressClaim("PRESS", "PRESS_B", "PART-B")
	relabel.InboundStaging = "IN-STAGE"
	check("an unmarked position of a marked line",
		toolingTestPlan(t, []processes.NodeClaim{unmarked}, []processes.NodeClaim{relabel},
			map[string]string{"PART-A": "BIG", "PART-B": "SMALL"}, "PRESS", "PRESS_B"),
		map[string]*changeover.PreviewHold{"PRESS_B": nil})
}

// TestToolChangeHolds_TheMarkingRowAnswersAsThePlan pins item 1 of the owner's
// sixth answers (2026-11-28): the marking style's Tool change row says where
// each marked position's new bin waits and that an incoming style's pick comes
// first, one answer with the planner's (toolChangeHoldAt). It plans the tool
// change from each marking style of the fixture into every other style,
// through the pipeline planChangeover runs (toolingTestPlan), reads off the
// planned legs where each marked position's new bin waits (planHoldAt), and
// holds the result to testdata/tool-change-holds.golden.json beside the
// styles as the composer reads them. composer-model.test.js asks the model
// (markedHolds) for every row of the same file, so the screen and the plan
// cannot disagree on it. Regenerate: go test ./engine -run
// TestToolChangeHolds_TheMarkingRowAnswersAsThePlan -update-tool-change-holds
func TestToolChangeHolds_TheMarkingRowAnswersAsThePlan(t *testing.T) {
	t.Parallel()
	fixture := toolChangeHoldFixture()
	golden := struct {
		Styles []toolChangeHoldStyle `json:"styles"`
		Holds  []toolChangeHoldRow   `json:"holds"`
	}{}
	binTypes := map[string]string{}
	for i, st := range fixture {
		hs := toolChangeHoldStyle{ID: int64(i + 1), Name: st.name, Advanced: map[string]domain.FlowAdvanced{}}
		for _, c := range st.claims {
			binTypes[c.PayloadCode] = "BIG"
			hs.Claims = append(hs.Claims, domain.Collapse(c))
			hs.Advanced[c.CoreNodeName] = *domain.AdvancedOf(&c)
		}
		golden.Styles = append(golden.Styles, hs)
	}
	nodes := []string{"SYN-HX", "SYN-HXB", "SYN-H2"}
	for _, from := range fixture {
		var marked []string
		for i := range from.claims {
			marked = append(marked, domain.MarkedEvacNodes(&from.claims[i])...)
		}
		for _, to := range fixture {
			if len(marked) == 0 || to.name == from.name {
				continue
			}
			plan := toolingTestPlan(t, from.claims, to.claims, binTypes, nodes...)
			for _, m := range marked {
				golden.Holds = append(golden.Holds, toolChangeHoldRow{From: from.name, To: to.name, Position: m, At: planHoldAt(plan, m)})
			}
		}
	}
	got, err := json.MarshalIndent(golden, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "tool-change-holds.golden.json")
	if *updateToolChangeHolds {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s is not what the planner answers (%v); regenerate: go test ./engine -run "+
			"TestToolChangeHolds_TheMarkingRowAnswersAsThePlan -update-tool-change-holds, then run "+
			"go test ./www -run TestComposerModelCharacterization", path, err)
	}
}

// planHoldAt is where the plan holds position m's new bin for Tooling done:
// the staging node the leg setting a bin down on m waits at, "source" where it
// waits under the bin at the node it lifts it from, "out_and_back:<node>"
// where the bin lifted off m steps out to node and comes back (the carry-over),
// "" where no leg sets a bin down on m (its part is kept, or nothing comes
// back) or one does with no Tooling done wait, and "error" where m's action
// failed to plan.
func planHoldAt(plan changeover.Plan, m string) string {
	tooling := func(s protocol.ComplexOrderStep) bool {
		return s.Action == protocol.ActionWait && s.Purpose == string(release.PurposeToolingDone)
	}
	for _, a := range plan.Actions {
		if a.CoreNodeName == m && a.Err != nil {
			return "error"
		}
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			if spec == nil || spec.Complex == nil {
				continue
			}
			steps := spec.Complex.Steps
			last, pick := -1, -1
			for i, s := range steps {
				if s.Action == protocol.ActionDropoff && s.Node == m {
					last = i
				}
			}
			for i := last - 1; i >= 0; i-- {
				if steps[i].Action == protocol.ActionPickup {
					pick = i
					break
				}
			}
			if pick < 0 {
				continue
			}
			for _, s := range steps[pick+1 : last] {
				if tooling(s) {
					return s.Node
				}
			}
			at := steps[pick].Node
			if pick == 0 || !tooling(steps[pick-1]) || steps[pick-1].Node != at {
				return ""
			}
			if steps[0].Action == protocol.ActionPickup && steps[0].Node == m {
				for _, s := range steps[1 : pick-1] {
					if s.Action == protocol.ActionDropoff && s.Node == at {
						return "out_and_back:" + at
					}
				}
			}
			return "source"
		}
	}
	return ""
}

// updateToolChangeHolds rewrites testdata/tool-change-holds.golden.json from
// the planner.
var updateToolChangeHolds = flag.Bool("update-tool-change-holds", false,
	"rewrite testdata/tool-change-holds.golden.json from the planner")

// toolChangeHoldStyle is one style of the holds fixture as the composer reads
// it: its claims as the desktop's model is handed them (domain.Collapse, the
// composer read's cells) and each claim's Advanced (domain.AdvancedOf).
type toolChangeHoldStyle struct {
	ID       int64                          `json:"id"`
	Name     string                         `json:"name"`
	Claims   []domain.FlowCell              `json:"claims"`
	Advanced map[string]domain.FlowAdvanced `json:"advanced"`
}

// toolChangeHoldRow is where one marked position's new bin waits for Tooling
// done in the changeover From to To, read off the planned legs (planHoldAt).
type toolChangeHoldRow struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Position string `json:"position"`
	At       string `json:"at"`
}

// toolChangeHoldFixture is the holds fixture's styles, every claim on one
// process: SYN-HX an Index Swap on its back SYN-HXB, SYN-H2 a 2-Robot Swap.
// RUN marks all three, picks SYN-SLN-H1 for SYN-HX and SYN-SLN-H2 for
// SYN-HXB, SYN-SLN-H3 for SYN-H2, and walks a part that stays out to
// SYN-SLN-H9 and back; BARE marks SYN-HX and SYN-HXB and picks nothing. The
// others are what a tool change may bring in: ALT picks its own SYN-HX
// staging and none for its back or SYN-H2, AGREE picks RUN's, RETOOL runs
// RUN's parts (the carry-over), SEQ is a Sequential A/B pair on SYN-HX and
// SYN-HXB each with its own staging, AWAY stands on neither (nothing comes
// back), and PAIRED picks its own spot for the back.
func toolChangeHoldFixture() []struct {
	name   string
	claims []processes.NodeClaim
} {
	ix := func(part, staging, paired string) processes.NodeClaim {
		c := pressClaim("SYN-HX", "SYN-HXB", part)
		c.InboundStaging, c.ChangeoverPairedStaging = staging, paired
		return c
	}
	two := func(part, staging string) processes.NodeClaim {
		return processes.NodeClaim{CoreNodeName: "SYN-H2", Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: part, InboundStaging: staging, InboundSource: "EMPTIES", OutboundDestination: "MARKET"}
	}
	seq := func(node, partner, part, staging string) processes.NodeClaim {
		return processes.NodeClaim{CoreNodeName: node, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSequential,
			PayloadCode: part, PairedCoreNode: partner, InboundStaging: staging, InboundSource: "EMPTIES", OutboundDestination: "MARKET"}
	}
	run := ix("SYN-P-A", "SYN-SLN-H1", "SYN-SLN-H2")
	run.ChangeoverEvacNodes = []string{"SYN-HX", "SYN-HXB"}
	run.OutboundStaging, run.ChangeoverCarryoverDisposition = "SYN-SLN-H9", domain.CarryoverOutboundStaging
	run2 := two("SYN-P-C", "SYN-SLN-H3")
	run2.ChangeoverEvacNodes = []string{"SYN-H2"}
	bare := ix("SYN-P-H", "", "")
	bare.ChangeoverEvacNodes = []string{"SYN-HX", "SYN-HXB"}
	return []struct {
		name   string
		claims []processes.NodeClaim
	}{
		{"SYN-RUN", []processes.NodeClaim{run, run2}},
		{"SYN-BARE", []processes.NodeClaim{bare, two("SYN-P-C", "SYN-SLN-H3")}},
		{"SYN-ALT", []processes.NodeClaim{ix("SYN-P-B", "SYN-SLN-H7", ""), two("SYN-P-D", "")}},
		{"SYN-AGREE", []processes.NodeClaim{ix("SYN-P-E", "SYN-SLN-H1", "SYN-SLN-H2"), two("SYN-P-F", "SYN-SLN-H3")}},
		{"SYN-RETOOL", []processes.NodeClaim{ix("SYN-P-A", "", ""), two("SYN-P-C", "SYN-SLN-H8")}},
		{"SYN-SEQ", []processes.NodeClaim{seq("SYN-HX", "SYN-HXB", "SYN-P-G", "SYN-SLN-H5"), seq("SYN-HXB", "SYN-HX", "SYN-P-J", "SYN-SLN-H6")}},
		{"SYN-AWAY", []processes.NodeClaim{two("SYN-P-K", "SYN-SLN-H4")}},
		{"SYN-PAIRED", []processes.NodeClaim{ix("SYN-P-L", "", "SYN-SLN-H6"), two("SYN-P-C", "")}},
	}
}

// seats is a seat reader over named seats; a node not named reads unknown.
func seats(at map[string]Seat) func(string) NodeState {
	// An empty seat is empty by the one answer too (binOnNode).
	return func(n string) NodeState { return NodeState{Seat: at[n], Empty: at[n] == SeatEmpty} }
}

// TestTooling_AVacantMarkedPositionIsBroughtItsBinOnly: a marked position whose
// seat says its carrier has gone is not lifted. Its clearance would wait at
// Core for a bin that is not coming, and the changeover with it (the press
// tranche's sim, 2026-10-23: SEND BACK dry, then START, left the outside
// so). It is brought the incoming style's bin, held at inbound staging as every
// inbound leg of the cell is. Its occupied partner is cleared as before. With
// the same carrier the vacancy splits the press; with another the bin type
// already has. A seat that cannot say keeps the lift.
func TestTooling_AVacantMarkedPositionIsBroughtItsBinOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		toPart   string
		binTypes map[string]string
	}{
		{"same carrier", "PART-A", map[string]string{"PART-A": "BIG"}},
		{"another carrier", "PART-B", map[string]string{"PART-A": "BIG", "PART-B": "SMALL"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			from := pressClaim("PRESS", "PRESS_B", "PART-A")
			from.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}
			to := pressClaim("PRESS", "PRESS_B", tc.toPart)
			to.InboundStaging = "IN-STAGE"
			plan := toolingTestPlanSeated(t, []processes.NodeClaim{from}, []processes.NodeClaim{to}, tc.binTypes,
				seats(map[string]Seat{"PRESS": SeatBin, "PRESS_B": SeatEmpty}), "PRESS", "PRESS_B")

			vacant := allSteps(actionFor(t, plan, "PRESS_B"))
			if strings.Contains(vacant, "pickup@PRESS_B") {
				t.Errorf("the vacant marked position is lifted: %s\nThe lift waits at Core for good.", vacant)
			}
			// Its hold is at its source: the press's paired position has no spot
			// of its own (owner, fifth answers, 2026-11-28, rule 1).
			if !strings.Contains(vacant, "wait@EMPTIES,pickup@EMPTIES") || !strings.Contains(vacant, "PRESS_B") {
				t.Errorf("the vacant marked position is not brought its bin, held at its source: %s", vacant)
			}
			occupied := allSteps(actionFor(t, plan, "PRESS"))
			if !strings.Contains(occupied, "pickup@PRESS,") || !strings.Contains(occupied, "wait@IN-STAGE") {
				t.Errorf("the occupied marked position is not cleared and refilled as before: %s", occupied)
			}
		})
	}
	t.Run("a seat that cannot say", func(t *testing.T) {
		t.Parallel()
		from := pressClaim("PRESS", "PRESS_B", "PART-A")
		from.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}
		to := pressClaim("PRESS", "PRESS_B", "PART-B")
		to.InboundStaging = "IN-STAGE"
		plan := toolingTestPlanSeated(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
			map[string]string{"PART-A": "BIG", "PART-B": "SMALL"},
			seats(map[string]Seat{"PRESS": SeatBin, "PRESS_B": SeatUnknown}), "PRESS", "PRESS_B")
		if got := allSteps(actionFor(t, plan, "PRESS_B")); !strings.Contains(got, "pickup@PRESS_B") {
			t.Errorf("an unknown seat lost its lift: %s", got)
		}
	})
}

// ---------------------------------------------------------------------------
// Nothing picked: the source (the owner's fifth answers, rule 2).
// ---------------------------------------------------------------------------

// TestToolChange_NothingPickedWaitsAtTheSource pins that a tool change with no
// staging picked anywhere plans, every new bin held at its source until
// Tooling done, where START refused it before ("set inbound staging on the
// claim"): the marked press's own positions, and the positions an incoming
// press adds to the process (the disjoint shape), which were not held at all.
func TestToolChange_NothingPickedWaitsAtTheSource(t *testing.T) {
	t.Parallel()
	same := func(n string) processes.NodeClaim {
		c := pressClaim("PRESS", "PRESS_B", "PART-A")
		if n != "" {
			c.ChangeoverEvacNodes = []string{"PRESS", "PRESS_B"}
		}
		return c
	}
	plan := toolingTestPlan(t, []processes.NodeClaim{same("marked")}, []processes.NodeClaim{same("")},
		map[string]string{"PART-A": "BIG"}, "PRESS", "PRESS_B")
	for _, n := range []string{"PRESS", "PRESS_B"} {
		want := "pickup@" + n + ",dropoff@MARKET,wait@EMPTIES,pickup@EMPTIES(empty),dropoff@" + n
		if got := stepString(actionFor(t, plan, n).SupplyOrder); got != want {
			t.Errorf("same node, nothing picked: %s steps =\n  %s\nwant\n  %s", n, got, want)
		}
	}
	from := pressClaim("PLN_001", "PLN_002", "PART-A")
	from.ChangeoverEvacNodes = []string{"PLN_001", "PLN_002"}
	to := pressClaim("PLN_005", "PLN_006", "PART-A")
	plan = toolingTestPlan(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
		map[string]string{"PART-A": "BIG"}, "PLN_001", "PLN_002", "PLN_005", "PLN_006")
	for _, n := range []string{"PLN_005", "PLN_006"} {
		if got := allSteps(actionFor(t, plan, n)); !strings.Contains(got, "wait@EMPTIES,pickup@EMPTIES") {
			t.Errorf("a position the incoming style adds, nothing picked: %s takes delivery with no hold at its source.\n"+
				"steps = %s\nA human is inside the cell: the bin waits at its source until Tooling done.", n, got)
		}
	}
}

// ── Press-index: the press seat pulls for the pair's life ─────────────────
//
// active_pull is written in two places only: writePullSide (from commitFlip,
// which loadFlip applies to sequential pairs alone) and
// clearActivePullForEvacuate. The column defaults to 1 (store/schema:
// active_pull INTEGER NOT NULL DEFAULT 1). A press-index pair has no parked
// side: the index swaps carriers under the one press position, so its front is
// where the line pulls for the pair's whole life, and nothing has to write the
// bit there. The tick path skips a dark seat on a sequential pair only
// (isInactivePairedNode), and a tooling evacuate darkens a sequential pair only
// (the release guards that read the bit, loadFlip and linePullsFrom, read it on
// sequential alone).

func charSPActivePull(h *relHarness) bool {
	h.t.Helper()
	return runtimeOf(h.t, h.eng, h.nodeID).ActivePull
}

// seatSum is a seat's count plus its hold: where a tick lands, bound or held.
func seatSum(t *testing.T, h *relHarness, nodeID int64) int64 {
	t.Helper()
	rt := runtimeOf(t, h.eng, nodeID)
	return int64(rt.RemainingUOPCached) + rt.PendingUOPDelta
}

// TestPressIndex_ThePressSeatPullsForThePairsLife — the requirement strict pack
// rests on at a press-index press: the press seat of a two_robot_press_index
// pair has active_pull set at steady state, nothing on the pair writes it, a
// pair click (R1 out, R2 indexes) leaves it set, and produce ticks land before
// and after the release.
func TestPressIndex_ThePressSeatPullsForThePairsLife(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobotPressIndex}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	style := activeStyleOf(t, h.eng, h.processID)
	if !charSPActivePull(h) {
		t.Fatal("press seat active_pull = false at steady state, want the column default (true)")
	}
	charSPTick(h.eng, h.processID, style, 1)
	if got := remainingUOP(t, h.db, h.nodeID); got != fxCount+1 {
		t.Errorf("count after a tick = %d, want %d: the press seat takes the tick", got, fxCount+1)
	}

	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "pair click")
	if !charSPActivePull(h) {
		t.Error("press seat active_pull = false after the pair click, want true: nothing writes it on a press-index pair")
	}
	charSPTick(h.eng, h.processID, style, 2)
	if rt := runtimeOf(t, h.eng, h.nodeID); rt.PendingUOPDelta != 2 {
		t.Errorf("hold after the release = %d, want 2: the finalize cleared the seat and the next ticks are held for the next bin", rt.PendingUOPDelta)
	}
}

// TestPressIndex_ToolingEvacuateLeavesThePressPulling — a tool change on a
// two_robot_press_index pair leaves the press seat pulling. START locks the
// departing carrier's count (lockClearingCount, as a release does), so a tick
// in the tool change is held for the next carrier rather than charged to the
// one leaving, and after the leg's release (door 5) and the cutover the
// incoming style's ticks land at the press.
//
// At the base the evacuate cleared the bit on the press seat and nothing on a
// press-index pair ever set it again, so every produce tick at the press was
// skipped as inactive_produce: the parts made after a tool change were counted
// nowhere. Step 1 pinned that as the base; this is its flip.
func TestPressIndex_ToolingEvacuateLeavesThePressPulling(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, tooling: true}, "supply", protocol.StatusStaged)(h)
	co, err := h.db.GetActiveProcessChangeover(h.processID)
	testutil.MustNoErr(t, err, "read changeover")
	task, err := h.db.GetChangeoverNodeTaskByNode(co.ID, h.nodeID)
	testutil.MustNoErr(t, err, "read node task")
	if task.Situation != string(SituationEvacuate) {
		t.Fatalf("fixture: situation = %q, want evacuate", task.Situation)
	}
	fromStyle := activeStyleOf(t, h.eng, h.processID)

	if !charSPActivePull(h) {
		t.Fatal("press seat active_pull = false after the tooling evacuate, want true: a press-index pair has no parked side")
	}
	charSPTick(h.eng, h.processID, fromStyle, 2)
	if rt := runtimeOf(t, h.eng, h.nodeID); rt.RemainingUOPCached != 0 || rt.PendingUOPDelta != 2 {
		t.Errorf("after a tick at the press in its tool change: count %d hold %d, want 0 and 2: START "+
			"locked the departing carrier's count, and the tick waits for the next one",
			rt.RemainingUOPCached, rt.PendingUOPDelta)
	}

	testutil.MustNoErr(t, sweepClick(dispNone)(h), "release the evacuate's legs")
	toStyle := co.ToStyleID
	testutil.MustNoErr(t, h.eng.SetProcessActiveStyle(h.processID, &toStyle), "cut over to the incoming style")
	if !charSPActivePull(h) {
		t.Fatal("press seat active_pull = false after the release and the cutover, want true")
	}
	before := seatSum(t, h, h.nodeID)
	charSPTick(h.eng, h.processID, toStyle, 5)
	if after := seatSum(t, h, h.nodeID); after != before+5 {
		t.Errorf("incoming style's tick at the press: count+hold %d → %d, want +5 (landed, not skipped)", before, after)
	}
}

// TestPressIndex_ADarkPressSeatStillCounts — a press-index seat whose bit a
// tooling evacuate cleared before this build (a state a plant's database can
// hold at deploy) counts its ticks: the tick path reads the bit on a
// sequential pair only.
func TestPressIndex_ADarkPressSeatStillCounts(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobotPressIndex}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	testutil.MustNoErr(t, h.db.SetActivePull(h.nodeID, false), "a past evacuate's dark bit")
	charSPTick(h.eng, h.processID, activeStyleOf(t, h.eng, h.processID), 3)
	if got := remainingUOP(t, h.db, h.nodeID); got != fxCount+3 {
		t.Errorf("count after a tick on a dark press-index seat = %d, want %d", got, fxCount+3)
	}
}

// TestSequential_ADarkPairLightsTheSideTheNextCarrierLandsOn — a tooling
// evacuate on a sequential A/B pair clears the bit on both positions (so the
// release guards let the evacuate's legs strip either one), and a tick on the
// stopped press lands on neither. The evacuate's release flips from no side and
// the cutover writes no bit, so the pair stays dark through both. The first
// carrier that lands on either position lights that position (landCarrier,
// lightDarkSequentialPair); the other stays dark until a release flips the
// line to it, and a carrier landing there meanwhile changes nothing.
func TestSequential_ADarkPairLightsTheSideTheNextCarrierLandsOn(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeSequential, tooling: true})(h)
	co, err := h.db.GetActiveProcessChangeover(h.processID)
	testutil.MustNoErr(t, err, "read changeover")
	task, err := h.db.GetChangeoverNodeTaskByNode(co.ID, h.nodeID)
	testutil.MustNoErr(t, err, "read node task")
	if task.Situation != string(SituationEvacuate) {
		t.Fatalf("fixture: situation = %q, want evacuate", task.Situation)
	}
	if got := h.activePull(); got != "pull=none" {
		t.Fatalf("after the tooling evacuate: %s, want pull=none (both positions dark)", got)
	}
	tickLandsNowhere := func(when string, style int64) {
		t.Helper()
		front, back := seatSum(t, h, h.nodeID), seatSum(t, h, h.partnerID)
		charSPTick(h.eng, h.processID, style, 4)
		if f, b := seatSum(t, h, h.nodeID), seatSum(t, h, h.partnerID); f != front || b != back {
			t.Errorf("%s: a tick on the dark sequential pair moved the seats: front %d→%d back %d→%d, want both unchanged",
				when, front, f, back, b)
		}
	}
	tickLandsNowhere("after the evacuate", activeStyleOf(t, h.eng, h.processID))

	for _, l := range h.legs {
		h.setStatus(l.name, protocol.StatusStaged)
	}
	testutil.MustNoErr(t, sweepClick(dispNone)(h), "release the changeover's legs")
	toStyle := co.ToStyleID
	testutil.MustNoErr(t, h.eng.SetProcessActiveStyle(h.processID, &toStyle), "cut over to the incoming style")
	if got := h.activePull(); got != "pull=none" {
		t.Errorf("after the release and the cutover: %s, want pull=none (no landing yet)", got)
	}
	tickLandsNowhere("after the cutover", toStyle)

	back, err := h.db.GetProcessNode(h.partnerID)
	testutil.MustNoErr(t, err, "read the back position")
	front, err := h.db.GetProcessNode(h.nodeID)
	testutil.MustNoErr(t, err, "read the front position")
	h.eng.HandleBinLanded(protocol.BinLanded{BinID: 9701, CoreNodeName: back.CoreNodeName, Epoch: 1, PlacedSeq: 1 << 40})
	if got := h.activePull(); got != "pull="+back.CoreNodeName {
		t.Fatalf("after a carrier lands on %s: %s, want pull=%s (the side it landed on)", back.CoreNodeName, got, back.CoreNodeName)
	}
	if rt := runtimeOf(t, h.eng, h.nodeID); rt.ActivePull {
		t.Errorf("the front position %s lit too; want it dark until the flip", front.CoreNodeName)
	}
	before := seatSum(t, h, h.partnerID)
	charSPTick(h.eng, h.processID, toStyle, 4)
	if got := seatSum(t, h, h.partnerID); got != before+4 {
		t.Errorf("a tick after the landing: %s's seat %d→%d, want +4 on the lit side", back.CoreNodeName, before, got)
	}
	h.eng.HandleBinLanded(protocol.BinLanded{BinID: 9702, CoreNodeName: front.CoreNodeName, Epoch: 1, PlacedSeq: 1<<40 + 1})
	if got := h.activePull(); got != "pull="+back.CoreNodeName {
		t.Errorf("after a carrier lands on the dark side of a lit pair: %s, want pull=%s unchanged", got, back.CoreNodeName)
	}
	if rt := runtimeOf(t, h.eng, h.nodeID); rt.ActivePull {
		t.Errorf("a landing on %s lit it beside the lit %s", front.CoreNodeName, back.CoreNodeName)
	}
}

// TestSequential_ALandingOnALitPairChangesNothing — a sequential pair pulling
// from its front position: carriers landing on either position leave the bits
// as they are, whichever side they land on.
func TestSequential_ALandingOnALitPairChangesNothing(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeSequential, tooling: true})(h)
	testutil.MustNoErr(t, h.db.SetActivePull(h.nodeID, true), "the line pulls from the front")
	front, err := h.db.GetProcessNode(h.nodeID)
	testutil.MustNoErr(t, err, "read the front position")
	back, err := h.db.GetProcessNode(h.partnerID)
	testutil.MustNoErr(t, err, "read the back position")
	for i, n := range []*processes.Node{back, front} {
		h.eng.HandleBinLanded(protocol.BinLanded{BinID: int64(9711 + i), CoreNodeName: n.CoreNodeName, Epoch: 1, PlacedSeq: 1<<40 + int64(i)})
		if rt := runtimeOf(t, h.eng, n.ID); rt.ActiveBinID == nil || *rt.ActiveBinID != int64(9711+i) {
			t.Fatalf("fixture: the landing on %s bound %v, want bin %d", n.CoreNodeName, rt.ActiveBinID, 9711+i)
		}
		if got := h.activePull(); got != "pull="+front.CoreNodeName {
			t.Errorf("after a carrier lands on %s: %s, want pull=%s unchanged", n.CoreNodeName, got, front.CoreNodeName)
		}
		if rt := runtimeOf(t, h.eng, h.partnerID); rt.ActivePull {
			t.Errorf("after a carrier lands on %s: the back position lit beside the front", n.CoreNodeName)
		}
	}
}

// TestStrictPack_PressIndexPacksHoldsAndReplaysOntoTheNextBin — strict pack on
// a press-index press through one index: the bound bin is charged to its pack
// and the rest is held; the pair click ships the pack (no declaration: the bin
// is at it) and the seat unbinds keeping the hold; a stroke while R2 is placing
// the next carrier is held with it; the next bin binds at the front and the
// next stroke replays the hold onto it as one produce_tick.
func TestStrictPack_PressIndexPacksHoldsAndReplaysOntoTheNextBin(t *testing.T) {
	t.Parallel()
	const pack = fxCount + 2
	h := newRelHarness(t)
	strictPackAt(pack, true, pairAt(pairSpec{mode: protocol.SwapModeTwoRobotPressIndex}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged))(h)
	style := activeStyleOf(t, h.eng, h.processID)
	produceTicks := func() []string {
		h.mutator.Flush()
		out := []string{}
		for _, m := range h.sinceMark() {
			if m.MsgType != protocol.SubjectBinUOPDelta {
				continue
			}
			if d := decodeBinUOPDelta(t, m.Payload); d.Reason == protocol.ReasonProduceTick {
				out = append(out, fmt.Sprintf("bin %d %+d", d.BinID, d.Delta))
			}
		}
		return out
	}
	seat := func(want string) {
		t.Helper()
		rt := runtimeOf(t, h.eng, h.nodeID)
		bin := "none"
		if rt.ActiveBinID != nil {
			bin = fmt.Sprint(*rt.ActiveBinID)
		}
		if got := fmt.Sprintf("bin %s count %d hold %d of %q", bin, rt.RemainingUOPCached, rt.PendingUOPDelta, rt.PendingUOPPayload); got != want {
			t.Errorf("seat = %s, want %s", got, want)
		}
	}

	// The crossing stroke: 42 + 5 on a pack of 44.
	h.mark()
	charSPTick(h.eng, h.processID, style, 5)
	seat(fmt.Sprintf("bin %d count %d hold 3 of %q", fxBin, pack, fxPart))
	if got, want := produceTicks(), []string{fmt.Sprintf("bin %d +2", fxBin)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("crossing stroke emitted %v, want %v", got, want)
	}

	// The pair click: R1 takes the full bin, R2 indexes the next carrier in.
	h.mark()
	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "pair click")
	if got, want := pStamp(h), []string{fmt.Sprintf("stamp:q=%d", pack)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the release shipped %v, want %v (the pack, no declaration)", got, want)
	}
	seat(fmt.Sprintf("bin none count 0 hold 3 of %q", fxPart))

	// A stroke while R2 is placing the next carrier at the front.
	h.mark()
	charSPTick(h.eng, h.processID, style, 2)
	seat(fmt.Sprintf("bin none count 0 hold 5 of %q", fxPart))
	if got := produceTicks(); len(got) != 0 {
		t.Errorf("a held stroke emitted %v, want nothing", got)
	}

	// R2's carrier binds at the front; the next stroke replays the hold onto it.
	next := fxBin + 50
	testutil.MustNoErr(t, h.db.SetProcessNodeActiveBinID(h.nodeID, &next), "the next bin binds at the front")
	h.mark()
	charSPTick(h.eng, h.processID, style, 1)
	seat(fmt.Sprintf("bin %d count 6 hold 0 of %q", next, ""))
	if got, want := produceTicks(), []string{fmt.Sprintf("bin %d +6", next)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the replay emitted %v, want %v", got, want)
	}
}

// TestToolChange_StartLocksTheDepartingCount: a tool change's clearing leg
// lifts at START with no release in front of it, so START locks the produce
// carrier's count as a release does (lockClearingCount): its ingest ships once,
// with the seat's count, and the seat lets the carrier go. The leg's release at
// Tooling done ships no second one. A consume position ships no count, as its
// release ships none.
func TestToolChange_StartLocksTheDepartingCount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		role       protocol.ClaimRole
		wantIngest int
		wantSeat   int
	}{
		{protocol.ClaimRoleProduce, 1, 0},
		{protocol.ClaimRoleConsume, 0, fxCount},
	} {
		h := newRelHarness(t)
		coAt(coSpec{mode: protocol.SwapModeSingleRobot, role: c.role, tooling: true}, "supply", protocol.StatusStaged)(h)
		ingest, _ := h.paperworkSinceMark()
		if ingest != c.wantIngest {
			t.Errorf("%s: %d ingest(s) shipped at START, want %d", c.role, ingest, c.wantIngest)
		}
		if got := remainingUOP(t, h.db, h.nodeID); got != c.wantSeat {
			t.Errorf("%s: the seat counts %d after START, want %d", c.role, got, c.wantSeat)
		}
		h.mark()
		testutil.MustNoErr(t, sweepClick(dispNone)(h), "release the leg at Tooling done")
		if again, _ := h.paperworkSinceMark(); again != 0 {
			t.Errorf("%s: the release at Tooling done shipped %d more ingest(s), want none", c.role, again)
		}
	}
}

// TestToolChange_AMarkedDropClearsAtStart: a marked position the incoming style
// does not use is the tool change's drop, cleared at START as the clearing leg
// is: nothing waits in front of its lift but a live light curtain's wait, and
// START locks the departing produce count. An unmarked drop still waits for
// Ready, and START locks nothing for it.
func TestToolChange_AMarkedDropClearsAtStart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		spec       coSpec
		wantSteps  string
		wantIngest int
		wantSeat   int
	}{
		{"marked", coSpec{mode: protocol.SwapModeSingleRobot, tooling: true, drop: true},
			"pickup " + fxPress + ", dropoff " + fxOutDest, 1, 0},
		{"marked, curtained", coSpec{mode: protocol.SwapModeSingleRobot, tooling: true, drop: true, curtained: true},
			"wait " + fxPress + "(ready), pickup " + fxPress + ", dropoff " + fxOutDest, 1, 0},
		{"unmarked", coSpec{mode: protocol.SwapModeSingleRobot, drop: true},
			"wait " + fxPress + "(ready), pickup " + fxPress + ", dropoff " + fxOutDest, 0, fxCount},
	} {
		h := newRelHarness(t)
		coAt(c.spec)(h)
		raw, err := h.db.GetOrderStepsJSON(h.leg("evac"))
		testutil.MustNoErr(t, err, c.name+": read the drop's steps")
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal([]byte(raw), &steps), c.name+": decode the drop's steps")
		if got := stepsString(steps); got != c.wantSteps {
			t.Errorf("%s: the drop's leg is %q, want %q", c.name, got, c.wantSteps)
		}
		ingest, _ := h.paperworkSinceMark()
		if ingest != c.wantIngest {
			t.Errorf("%s: %d ingest(s) shipped at START, want %d", c.name, ingest, c.wantIngest)
		}
		if got := remainingUOP(t, h.db, h.nodeID); got != c.wantSeat {
			t.Errorf("%s: the seat counts %d after START, want %d", c.name, got, c.wantSeat)
		}
	}
}

// TestToolChange_TheTileNamesTheDecisionOnEveryMode: the tile's RELEASE is
// named from the purpose of the wait a leg is parked at (release_purposes;
// changeoverReleaseAction draws RELEASE: TOOLING DONE from it), never from the
// mode. A single-robot, a two-robot and a sequential cell standing at their
// tool change's wait owe Tooling done, and a press marked at its front only
// owes Ready at its unmarked back position, where its ordinary per-position
// swap stands.
func TestToolChange_TheTileNamesTheDecisionOnEveryMode(t *testing.T) {
	t.Parallel()
	tile := func(h *relHarness, nodeID int64) []domain.ReleasePurpose {
		t.Helper()
		view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
		testutil.MustNoErr(t, err, "BuildView")
		for i := range view.Nodes {
			if view.Nodes[i].Node.ID == nodeID {
				return view.Nodes[i].ReleasePurposes
			}
		}
		t.Fatalf("no tile for node %d", nodeID)
		return nil
	}
	toolingDone := []domain.ReleasePurpose{{Purpose: string(release.PurposeToolingDone), Ready: true}}
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot, protocol.SwapModeSequential} {
		h := newRelHarness(t)
		coAt(coSpec{mode: mode, tooling: true}, "supply", protocol.StatusStaged)(h)
		h.coreStagesAt("supply", 0)
		if got := tile(h, h.nodeID); !reflect.DeepEqual(got, toolingDone) {
			t.Errorf("%s at its tool change's wait: the tile owes %+v, want %+v", mode, got, toolingDone)
		}
		// And the button's door releases it, whatever the mode.
		testutil.MustNoErr(t, nodeCOClick(dispNone)(h), string(mode)+": the node's Tooling done")
		if got := h.order("supply").Status; got != protocol.StatusInTransit {
			t.Errorf("%s: the leg is %s after Tooling done, want in_transit", mode, got)
		}
	}

	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, markedOnly: []string{fxPress}}, "supply", protocol.StatusStaged)(h)
	co, err := h.db.GetActiveProcessChangeover(h.processID)
	testutil.MustNoErr(t, err, "the changeover")
	back, err := h.db.GetProcessNodeByCoreNodeName(fxPressB)
	testutil.MustNoErr(t, err, "the back position's node")
	task, err := h.db.GetChangeoverNodeTaskByNode(co.ID, back.ID)
	testutil.MustNoErr(t, err, "the back position's task")
	if task.NextMaterialOrderID == nil {
		t.Fatal("the unmarked back position has no order: a part-marked press must still plan it")
	}
	h.addLeg("back", *task.NextMaterialOrderID)
	h.setStatus("back", protocol.StatusStaged)
	h.coreStagesAt("back", 0)
	ready := []domain.ReleasePurpose{{Purpose: string(release.PurposeReady), Ready: true}}
	if got := tile(h, back.ID); !reflect.DeepEqual(got, ready) {
		t.Errorf("the unmarked back position at its swap's wait: the tile owes %+v, want %+v", got, ready)
	}
}
