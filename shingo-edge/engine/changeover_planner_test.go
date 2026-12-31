package engine

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// planNodeAction is planNodeActionIn with no places of the rest of either
// style (changeoverPlaces' zero value) and the tool change the diff's own
// claims make: one diff planned alone.
func planNodeAction(diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
	var from, to []processes.NodeClaim
	if diff.FromClaim != nil {
		from = []processes.NodeClaim{*diff.FromClaim}
	}
	if diff.ToClaim != nil {
		to = []processes.NodeClaim{*diff.ToClaim}
	}
	at := planToolingChangeover(from, to).at(diff.CoreNodeName)
	return planNodeActionIn(changeoverPlaces{}, at, diff, node, fallbackAutoConfirm, activePullByCoreNode)
}

// fullSwapClaim returns a NodeClaim with all the fields the planner needs to
// take the standard swap/evacuate path (i.e. not fall back).
func fullSwapClaim(node, payload string, role protocol.ClaimRole) processes.NodeClaim {
	return processes.NodeClaim{
		SwapMode:            protocol.SwapModeSingleRobot,
		CoreNodeName:        node,
		PayloadCode:         payload,
		Role:                role,
		InboundSource:       "SRC_" + node,
		InboundStaging:      "ISTG_" + node,
		OutboundStaging:     "OSTG_" + node,
		OutboundDestination: "ODST_" + node,
	}
}

func TestPlanNodeAction_Swap(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	to := fullSwapClaim("N1", "PART-B", "consume")
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	// The single robot's changeover is ONE order: it parks the new carrier on
	// inbound staging and collects it by relay (swap.singleRobot).
	if action.SupplyOrder != nil {
		t.Fatalf("a separate stage order was planned: %+v", action.SupplyOrder)
	}
	if action.EvacOrder == nil || action.EvacOrder.Complex == nil {
		t.Fatal("expected the swap order's complex spec")
	}
	steps := action.EvacOrder.Complex.Steps
	if len(steps) < 2 || steps[0].Action != protocol.ActionPickup || steps[0].Node != "SRC_N1" ||
		steps[0].PayloadCode != "PART-B" || steps[1].Action != protocol.ActionDropoff || steps[1].Node != "ISTG_N1" {
		t.Errorf("the order opens %+v, want the fetch of PART-B from SRC_N1 parked on ISTG_N1", steps)
	}
	if !action.EvacOrder.Complex.AutoConfirm {
		t.Error("the swap order must auto-confirm (robot completes)")
	}
	// The evac/removal leg carries the FROM-style payload (the outgoing bin).
	// Left empty, lookupPayloadMeta backfills the target style during
	// changeover, so the removal filters for the new payload and fails to claim
	// the old bin still at the line ("no bin present at the node"), as at ALN_001.
	if action.EvacOrder.Complex.PayloadCode != "PART-A" {
		t.Errorf("evac payload = %q, want PART-A (from-style); a non-from payload reopens the ALN_001 removal failure", action.EvacOrder.Complex.PayloadCode)
	}
	if action.NextState != domain.NodeTaskStagingRequested {
		t.Errorf("NextState = %q, want staging_requested", action.NextState)
	}
	if action.LogTag != "swap" {
		t.Errorf("LogTag = %q, want swap", action.LogTag)
	}
}

func TestPlanNodeAction_Drop(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationDrop,
		FromClaim:    &from,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.SupplyOrder != nil {
		t.Error("Drop should not produce supply order")
	}
	if action.EvacOrder == nil || action.EvacOrder.Complex == nil {
		t.Fatal("Drop should produce evac order (release)")
	}
	// AutoConfirm=false: the drop order uses the staged-release pattern
	// (wait-at-line → operator releases with partial count → pickup →
	// dropoff). The operator's release click at the lineside is the gate.
	if action.EvacOrder.Complex.AutoConfirm {
		t.Error("Drop evac order must NOT auto-confirm — operator releases with partial count at lineside")
	}
	// Default drop (the node is not marked for a tool change): terminal from plan
	// time so cutover doesn't wait. Bin retrieval still runs but isn't on
	// the critical path.
	if action.NextState != domain.NodeTaskLineCleared {
		t.Errorf("NextState = %q, want line_cleared (terminal from plan for non-evac drop)", action.NextState)
	}
}

// A drop at a node the from-claim marks for a tool change must be clear
// before cutover: cutover waits until the bin physically leaves the line. Task stays at empty_requested at plan
// time and advances to line_cleared on the pickup event (handled in
// handler_bin_picked_up).
func TestPlanNodeAction_Drop_AtAMarkedNode(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.ChangeoverEvacNodes = []string{"N1"}
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationDrop,
		FromClaim:    &from,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.NextState != domain.NodeTaskEmptyRequested {
		t.Errorf("NextState = %q, want empty_requested (a marked drop blocks cutover until pickup)", action.NextState)
	}
}

// Drop without OutboundDestination must fail loudly so the apply
// layer refuses the plan. The previous gate keyed on OutboundStaging
// and silently skipped — root cause of Bug 2 (ALN_002) where operators
// saw nothing happen and had no diagnostic to point at.
func TestPlanNodeAction_DropWithoutOutbound_FailsLoudly(t *testing.T) {
	t.Parallel()
	from := processes.NodeClaim{CoreNodeName: "N1", PayloadCode: "PART-A", Role: "consume"} // no OutboundDestination
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationDrop,
		FromClaim:    &from,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err == nil {
		t.Fatal("expected NodeAction.Err for Drop with no outbound destination, got nil")
	}
	if msg := action.Err.Error(); !strings.Contains(msg, "the leaving style's Outbound destination") {
		t.Errorf("err message = %q, want substring %q", msg, "the leaving style's Outbound destination")
	}
	if action.SupplyOrder != nil || action.EvacOrder != nil {
		t.Error("Drop with config error must dispatch no orders")
	}
}

// Pin the apply-side contract — any NodeAction.Err in a multi-node
// plan is enough to refuse dispatch. The planner emits all actions; the
// apply layer's job is to fail the whole plan on any Err.
func TestBuildChangeoverPlan_AnyNodeWithErrFailsThePlan(t *testing.T) {
	t.Parallel()
	// Valid Swap on N1.
	swapFrom := fullSwapClaim("N1", "PART-A", "consume")
	swapTo := fullSwapClaim("N1", "PART-B", "consume")
	// Misconfigured Drop on N2 (no OutboundDestination).
	dropFrom := processes.NodeClaim{CoreNodeName: "N2", PayloadCode: "PART-C", Role: "consume"}

	diffs := []ChangeoverNodeDiff{
		{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &swapFrom, ToClaim: &swapTo},
		{CoreNodeName: "N2", Situation: SituationDrop, FromClaim: &dropFrom},
	}
	nodes := []processes.Node{
		{ID: 42, Name: "N1", CoreNodeName: "N1"},
		{ID: 43, Name: "N2", CoreNodeName: "N2"},
	}
	plan := BuildChangeoverPlan(diffs, nodes, false, nil, toolingChangeover{}, changeoverPlaces{})

	if len(plan.Actions) != 2 {
		t.Fatalf("expected 2 actions in plan, got %d", len(plan.Actions))
	}

	var sawErr bool
	for _, a := range plan.Actions {
		if a.Err != nil {
			sawErr = true
			if a.NodeName != "N2" {
				t.Errorf("expected Err on N2, found on %s", a.NodeName)
			}
		}
	}
	if !sawErr {
		t.Error("expected at least one NodeAction.Err in the plan")
	}
}

// Sequential SWAP emits a single complex order (no evac order at plan
// time) with a mid-sequence cutover wait. The planner reads ActivePull
// at plan time; with empty snapshot the tie-break convention applies
// (CoreNodeName=inactive, paired=active). LogTag = "swap_sequential"
// so logs distinguish from regular swap.

// Sequential is direct-trip and does not need InboundStaging /
// OutboundStaging populated. The planner must NOT divert sequential
// claims with empty staging fields into the staging-fallback path —
// doing so would silently emit a single-delivery retrieve instead of
// the A/B paired swap the operator expects.
func TestPlanNodeAction_Sequential_EmptyStagingStillDispatchesSequential(t *testing.T) {
	t.Parallel()
	from := processes.NodeClaim{
		CoreNodeName:        "N1",
		PayloadCode:         "PART-A",
		Role:                "consume",
		SwapMode:            "sequential",
		PairedCoreNode:      "N1B",
		InboundSource:       "MARKET",
		OutboundDestination: "DEST",
		// InboundStaging and OutboundStaging deliberately empty.
	}
	to := processes.NodeClaim{
		CoreNodeName:  "N1",
		PayloadCode:   "PART-B",
		Role:          "consume",
		SwapMode:      "sequential",
		InboundSource: "MARKET",
	}
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("expected sequential dispatch with empty staging, got Err = %v", action.Err)
	}
	if action.LogTag != "swap_sequential" {
		t.Errorf("LogTag = %q, want swap_sequential (the sequential builder's)", action.LogTag)
	}
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil {
		t.Fatal("expected sequential complex order; got no supply order")
	}
}

func TestPlanNodeAction_Swap_Sequential(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "sequential"
	from.PairedCoreNode = "N1B"
	to := fullSwapClaim("N1", "PART-B", "consume")
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.SupplyOrder == nil {
		t.Fatal("expected this position's order at plan time")
	}
	if action.EvacOrder != nil {
		t.Error("evac order must be nil — per-node sequential is ONE order per position")
	}
	if action.LogTag != "swap_sequential" {
		t.Errorf("LogTag = %q, want swap_sequential", action.LogTag)
	}
	// Tie-break on an empty active-pull snapshot is canonical by name, so of
	// {N1, N1B} the parked side is N1, this diff's own position. Both sides open
	// with a wait at their own node: five steps, all at this position or its
	// routing. The cutover wait belongs to N1B's order, which N1B's diff builds.
	steps := action.SupplyOrder.Complex.Steps
	if len(steps) != 5 {
		t.Fatalf("expected 5 steps (wait, lift, out, refill, deliver), got %d: %+v", len(steps), steps)
	}
	if steps[0].Action != "wait" || steps[0].Node != "N1" {
		t.Errorf("step 0: expected a station wait at this position, got %+v", steps[0])
	}
	if steps[1].Action != "pickup" || steps[1].Node != "N1" {
		t.Errorf("step 1: expected the pickup at N1, got %+v", steps[1])
	}
	if steps[4].Action != "dropoff" || steps[4].Node != "N1" {
		t.Errorf("step 4: expected the new bin delivered back to N1, got %+v", steps[4])
	}
	for _, s := range steps {
		if s.Node == "N1B" {
			t.Errorf("this position's order steps on N1B (%+v); that position has its own", s)
		}
	}
}

// TestBuildChangeoverPlan_Sequential_ActiveOnB_ParksA: the runtime snapshot
// decides which position is parked, and each position's diff builds only its
// own order, each opening with a station wait at its own node. Ordering between
// the positions lies in which order the operator releases, not in a step list.
// Both diffs are planned here, because that is what BuildChangeoverPlan
// receives for an A/B press: DiffStyleClaims emits one per claimed position, and
// both positions are claimed in both styles.
func TestBuildChangeoverPlan_Sequential_ActiveOnB_ParksA(t *testing.T) {
	t.Parallel()
	assertSequentialPlanRoles(t, map[string]bool{"N1": false, "N1B": true},
		"N1" /* parked */, "N1B" /* active */)
}

func TestBuildChangeoverPlan_Sequential_ActiveOnA_ParksB(t *testing.T) {
	t.Parallel()
	assertSequentialPlanRoles(t, map[string]bool{"N1": true, "N1B": false},
		"N1B" /* parked */, "N1" /* active */)
}

// assertSequentialPlanRoles plans both positions of one A/B press under the
// given active-pull snapshot and checks each got the right half of the
// choreography.
func assertSequentialPlanRoles(t *testing.T, activePull map[string]bool, wantParked, wantActive string) {
	t.Helper()
	mk := func(own, partner, payload string) processes.NodeClaim {
		c := fullSwapClaim(own, payload, "consume")
		c.SwapMode = "sequential"
		c.PairedCoreNode = partner
		return c
	}
	fromA, toA := mk("N1", "N1B", "PART-A"), mk("N1", "N1B", "PART-B")
	fromB, toB := mk("N1B", "N1", "PART-A"), mk("N1B", "N1", "PART-B")
	diffs := []ChangeoverNodeDiff{
		{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &fromA, ToClaim: &toA},
		{CoreNodeName: "N1B", Situation: SituationSwap, FromClaim: &fromB, ToClaim: &toB},
	}
	nodes := []processes.Node{
		{ID: 42, Name: "N1", CoreNodeName: "N1"},
		{ID: 43, Name: "N1B", CoreNodeName: "N1B"},
	}

	plan := BuildChangeoverPlan(diffs, nodes, false, activePull, toolingChangeover{}, changeoverPlaces{})
	if len(plan.Actions) != 2 {
		t.Fatalf("an A/B press yields %d actions, want one per position: %+v", len(plan.Actions), plan.Actions)
	}
	byNode := map[string][]protocol.ComplexOrderStep{}
	for _, a := range plan.Actions {
		if a.Err != nil {
			t.Fatalf("action for %s failed: %v", a.CoreNodeName, a.Err)
		}
		if a.SupplyOrder == nil || a.SupplyOrder.Complex == nil {
			t.Fatalf("action for %s produced no order", a.CoreNodeName)
		}
		byNode[a.CoreNodeName] = a.SupplyOrder.Complex.Steps
	}

	// BOTH open with a station wait at their own node. What the active-pull
	// snapshot still decides is the FLAG, not the shape: only the parked side of
	// a produce pair is lifted as an on-deck empty.
	for _, pos := range []string{wantParked, wantActive} {
		steps, ok := byNode[pos]
		if !ok {
			t.Fatalf("no action for position %s; got %v", pos, byNode)
		}
		if steps[0].Action != "wait" || steps[0].Node != pos {
			t.Errorf("position %s opens with %+v, want a station wait at its own node — every position "+
				"is operator-released and the operator sequences them", pos, steps[0])
		}
		for _, s := range steps {
			if s.Node != "" && s.Node != pos && s.Node != "SRC_"+pos && s.Node != "ODST_"+pos {
				if s.Node == wantParked || s.Node == wantActive {
					t.Errorf("position %s's order steps on its partner (%+v)", pos, s)
				}
			}
		}
	}
}

// TestPlanNodeAction_Sequential_NoPartnerPlansOneLeg: a Sequential claim
// without PairedCoreNode is a one-node line: the planner plans its swap and its
// evacuation as one leg at its own node, the active side's (nothing is parked:
// there is no pair), with no NodeAction.Err.
func TestPlanNodeAction_Sequential_NoPartnerPlansOneLeg(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "sequential"
	// PairedCoreNode intentionally empty
	to := fullSwapClaim("N1", "PART-B", "consume")

	for _, situation := range []ChangeoverSituation{SituationSwap, SituationEvacuate} {
		diff := ChangeoverNodeDiff{
			CoreNodeName: "N1",
			Situation:    situation,
			FromClaim:    &from,
			ToClaim:      &to,
		}
		node := &processes.Node{ID: 42, Name: "N1"}
		action := planNodeAction(diff, node, false, nil)
		if action.Err != nil {
			t.Errorf("situation=%s: a one-node line was refused: %v", situation, action.Err)
			continue
		}
		if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil || action.EvacOrder != nil {
			t.Fatalf("situation=%s: want one complex order and no second, got supply %+v evac %+v",
				situation, action.SupplyOrder, action.EvacOrder)
		}
		var got []string
		for _, s := range action.SupplyOrder.Complex.Steps {
			got = append(got, s.Action+"@"+s.Node)
		}
		want := "wait@N1 pickup@N1 dropoff@ODST_N1 pickup@SRC_N1 dropoff@N1"
		if strings.Join(got, " ") != want {
			t.Errorf("situation=%s: the leg is %v, want %s", situation, got, want)
		}
		if action.LogTag != "swap_sequential" {
			t.Errorf("situation=%s: LogTag = %q, want swap_sequential", situation, action.LogTag)
		}
	}
}

func TestPlanNodeAction_Add_FallsBackToStaging(t *testing.T) {
	t.Parallel()
	to := fullSwapClaim("N1", "PART-B", "consume")
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationAdd,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, true, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.SupplyOrder == nil {
		t.Fatal("Add should produce a fallback supply order")
	}
	if action.NextState != domain.NodeTaskStagingRequested {
		t.Errorf("NextState = %q, want staging_requested", action.NextState)
	}
}

func TestPlanNodeAction_AddNoStaging_RetrieveFallback(t *testing.T) {
	t.Parallel()
	to := processes.NodeClaim{CoreNodeName: "N1", PayloadCode: "PART-B", Role: "produce"} // no InboundStaging
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationAdd,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, true, nil)

	if action.SupplyOrder == nil || action.SupplyOrder.Retrieve == nil {
		t.Fatal("expected retrieve fallback")
	}
	if !action.SupplyOrder.Retrieve.RetrieveEmpty {
		t.Error("produce role should retrieve empty bins")
	}
	if !action.SupplyOrder.Retrieve.AutoConfirm {
		t.Error("retrieve fallback should honour fallbackAutoConfirm=true")
	}
}

func TestBuildChangeoverPlan_SkipsUnchangedAndUnknownNodes(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	to := fullSwapClaim("N1", "PART-B", "consume")
	diffs := []ChangeoverNodeDiff{
		{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &from, ToClaim: &to},
		{CoreNodeName: "N2", Situation: SituationUnchanged}, // skipped
		{CoreNodeName: "Nmissing", Situation: SituationSwap, FromClaim: &from, ToClaim: &to},
	}
	nodes := []processes.Node{{ID: 42, Name: "N1", CoreNodeName: "N1"}}
	plan := BuildChangeoverPlan(diffs, nodes, false, nil, toolingChangeover{}, changeoverPlaces{})

	if len(plan.Actions) != 1 {
		t.Fatalf("plan actions = %d, want 1 (only N1 should produce an action)", len(plan.Actions))
	}
	if plan.Actions[0].NodeName != "N1" {
		t.Errorf("action node = %q, want N1", plan.Actions[0].NodeName)
	}
}

// Same-bin-type press-index Swap routes through the standard press-
// index dispatch with both R1 and R2 orders emitted (no fan-out, no
// NodeAction.Err).
func TestPlanNodeAction_PressIndex_SameBinType_RoutesToStandardDispatch(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "two_robot_press_index"
	from.PairedCoreNode = "N1B"
	to := fullSwapClaim("N1", "PART-B", "consume")
	to.SwapMode = "two_robot_press_index"
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("expected no error in default inert mode, got %v", action.Err)
	}
	if action.SupplyOrder == nil || action.EvacOrder == nil {
		t.Fatal("expected R1+R2 orders for same-bin-type press-index Swap")
	}
}

// TestPlanNodeAction_PressIndex_BlankStaging_BuildsSwap: a blank-staging
// press-index Swap builds the R1/R2 choreography (LogTag "swap"), not a
// retrieve. Both legs carry the from-style payload so each can claim the old
// tote it picks up (R1 at the front, R2 at the back); without it the removal
// filters for the new payload and holds at sourcing (ALN_001). The consume
// refill pickup is not payload-stamped: it fetches a new full bin normally.
func TestPlanNodeAction_PressIndex_BlankStaging_BuildsSwap(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "two_robot_press_index"
	from.PairedCoreNode = "N1B"
	to := fullSwapClaim("N1", "PART-B", "consume")
	to.SwapMode = "two_robot_press_index"
	to.InboundStaging = "" // HK: no staging — but press-index is now direct-trip, so no fallback
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.LogTag != "swap" {
		t.Fatalf("LogTag = %q, want swap (press-index is direct-trip; must not divert to fallback)", action.LogTag)
	}
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil ||
		action.EvacOrder == nil || action.EvacOrder.Complex == nil {
		t.Fatal("expected both R1 (evac) and R2 (supply) complex orders")
	}
	// Both legs pick up an OLD (from-style) tote, so both must carry PART-A.
	if p := action.EvacOrder.Complex.PayloadCode; p != "PART-A" {
		t.Errorf("evac (R1) payload = %q, want PART-A (front tote is from-style)", p)
	}
	if p := action.SupplyOrder.Complex.PayloadCode; p != "PART-A" {
		t.Errorf("supply (R2) payload = %q, want PART-A (back tote is from-style; blank reopens ALN_001)", p)
	}
	// consume refill is a normal full retrieve — the InboundSource pickup on R1
	// is NOT flagged Empty (that flag is produce-only; see the produce test).
	if s := pickupAt(action.EvacOrder.Complex.Steps, to.InboundSource); s == nil || s.Empty {
		t.Errorf("consume R1 refill at %q: want present and Empty=false, got %+v", to.InboundSource, s)
	}
}

// TestPlanNodeAction_PressIndex_Produce_RefillIsEmpty pins markInboundEmpty on
// the changeover path. R1's refill pickup at InboundSource is Empty, so it
// fetches a fresh empty carrier rather than hunting a full payload-matched bin
// in the empty pool ("no bin of requested payload"). The old front-tote pickup
// is not flagged: it keeps the from-style payload.
func TestPlanNodeAction_PressIndex_Produce_RefillIsEmpty(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "produce")
	from.SwapMode = "two_robot_press_index"
	from.PairedCoreNode = "N1B"
	to := fullSwapClaim("N1", "PART-B", "produce")
	to.SwapMode = "two_robot_press_index"
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)
	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	r1 := action.EvacOrder.Complex.Steps
	if s := pickupAt(r1, to.InboundSource); s == nil || !s.Empty {
		t.Errorf("produce R1 refill at %q: want Empty=true, got %+v", to.InboundSource, s)
	}
	if s := pickupAt(r1, "N1"); s == nil || s.Empty {
		t.Errorf("produce R1 front pickup at N1: want Empty=false (keeps from-payload), got %+v", s)
	}
}

// pickupAt returns the first pickup step at node, or nil.
func pickupAt(steps []protocol.ComplexOrderStep, node string) *protocol.ComplexOrderStep {
	for i := range steps {
		if steps[i].Action == "pickup" && steps[i].Node == node {
			return &steps[i]
		}
	}
	return nil
}

// TestPlanNodeAction_TwoRobot_SlotAssignment is the neutrality anchor for the
// role-declared-legs change (commit B). two_robot is the mode where the
// old positional mapping (first leg = supply, second = evac) happens to equal
// the steps-based role, so commit B must leave this assignment BYTE-identical. If
// this test changes, role-naming perturbed the one mode it must not.
func TestPlanNodeAction_TwoRobot_SlotAssignment(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "two_robot"
	to := fullSwapClaim("N1", "PART-B", "consume")
	to.SwapMode = "two_robot"
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.LogTag != "swap" {
		t.Errorf("LogTag = %q, want swap", action.LogTag)
	}
	// Supply leg = the resupply robot: fetch new from source, stage, deliver to line.
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil {
		t.Fatal("expected supply complex order")
	}
	sup := action.SupplyOrder.Complex
	if last := sup.Steps[len(sup.Steps)-1]; last.Action != "dropoff" || last.Node != "N1" {
		t.Errorf("supply leg final step = %+v, want dropoff at N1 (delivers new bin to the line)", last)
	}
	if sup.DeliveryNode != "N1" {
		t.Errorf("supply DeliveryNode = %q, want N1 (the line node it delivers to)", sup.DeliveryNode)
	}
	if sup.PayloadCode != "" {
		t.Errorf("supply PayloadCode = %q, want empty (fresh bin, backfilled to target style)", sup.PayloadCode)
	}
	// Evac leg = the removal robot: wait at line, lift old bin, carry to outbound.
	if action.EvacOrder == nil || action.EvacOrder.Complex == nil {
		t.Fatal("expected evac complex order")
	}
	evac := action.EvacOrder.Complex
	if len(evac.Steps) < 2 || evac.Steps[1].Action != "pickup" || evac.Steps[1].Node != "N1" {
		t.Errorf("evac leg steps = %+v, want pickup at N1 as second step (removal leg)", evac.Steps)
	}
	if evac.PayloadCode != "PART-A" {
		t.Errorf("evac PayloadCode = %q, want PART-A (from-style; ALN_001 removal-claim fix)", evac.PayloadCode)
	}
}

// TestPlanNodeAction_TwoRobot_BlankStaging_BuildsTheRealPair: a 2-Robot Swap
// part change on a line with No staging (staging blank, the source one node)
// builds the same pair the line builds with its staging set to its source:
// the supply waits at the new part's home and lifts there, the evac carries
// the old cart to the old part's home. That is the plant's line (LINE-2H in
// plants/master.yaml) with its staging stored blank.
//
// Scar: a blank staging made a plain retrieve onto the line and no order for
// the old cart standing on it.
func TestPlanNodeAction_TwoRobot_BlankStaging_BuildsTheRealPair(t *testing.T) {
	t.Parallel()
	line := func(part, home, staging string) processes.NodeClaim {
		return processes.NodeClaim{CoreNodeName: "N1", PayloadCode: part, Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeTwoRobot, InboundSource: home, InboundStaging: staging, OutboundDestination: home}
	}
	plan := func(noStaging bool) changeover.NodeAction {
		stagingA, stagingB := "HOME-A", "HOME-B"
		if noStaging {
			stagingA, stagingB = "", ""
		}
		from, to := line("PART-A", "HOME-A", stagingA), line("PART-B", "HOME-B", stagingB)
		diff := ChangeoverNodeDiff{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &from, ToClaim: &to}
		return planNodeAction(diff, &processes.Node{ID: 42, Name: "N1"}, false, nil)
	}
	atSource, blank := plan(false), plan(true)
	if atSource.Err != nil || atSource.LogTag != "swap" || atSource.EvacOrder == nil {
		t.Fatalf("fixture drift: staging = source plans %q (err %v, evac %v), want the swap pair",
			atSource.LogTag, atSource.Err, atSource.EvacOrder)
	}
	if blank.Err != nil {
		t.Fatalf("No staging fails to plan: %v", blank.Err)
	}
	if blank.LogTag != "swap" {
		t.Errorf("No staging plans %q, want swap: the part change is the mode's pair", blank.LogTag)
	}
	if blank.EvacOrder == nil {
		t.Error("No staging plans no order for the old cart: a cart is set on a line that still holds one")
	}
	if !reflect.DeepEqual(blank.SupplyOrder, atSource.SupplyOrder) || !reflect.DeepEqual(blank.EvacOrder, atSource.EvacOrder) {
		t.Errorf("No staging builds another pair than staging = source:\n supply %+v\n  want  %+v\n evac   %+v\n  want  %+v",
			blank.SupplyOrder, atSource.SupplyOrder, blank.EvacOrder, atSource.EvacOrder)
	}
}

// TestPlanNodeAction_PressIndex_WithStaging_SlotContent: press-index legs are
// assigned by role (swapLeg.brings), not by position. R1 clears the press
// (steps-role evac) and R2 indexes the fresh bin on (steps-role supply), the
// inverse of the positional order (first leg = supply, second = evac;
// ResolveSwapPair's positional labels, store/station_views.go). With the evac
// slot holding R1, whose pickup(A) is at CoreNodeName, the release defer's
// location gate passes and R2 is released.
//
// Scar: the slots held the inversion (R1 in supply, R2 in evac, a delivery node
// hardcoded to CoreNodeName), and the release defer stalled R2.
func TestPlanNodeAction_PressIndex_WithStaging_SlotContent(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "two_robot_press_index"
	from.PairedCoreNode = "N1B"
	to := fullSwapClaim("N1", "PART-B", "consume")
	to.SwapMode = "two_robot_press_index"
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected planning error: %v", action.Err)
	}
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil ||
		action.EvacOrder == nil || action.EvacOrder.Complex == nil {
		t.Fatal("expected both R1 and R2 complex orders")
	}
	// EVAC slot = R1, the removal leg: it waits at and picks up from the front
	// (CoreNodeName), which is what lets the release defer's location gate fire.
	if s := action.EvacOrder.Complex.Steps; len(s) < 2 || s[1].Action != "pickup" || s[1].Node != "N1" {
		t.Errorf("evac slot steps = %+v, want R1 (pickup at N1 as 2nd step)", s)
	}
	// SUPPLY slot = R2, the index leg: it waits at and picks up from the back
	// (PairedCoreNode) and places the tote on the front.
	if s := action.SupplyOrder.Complex.Steps; len(s) < 1 || s[0].Action != "wait" || s[0].Node != "N1B" {
		t.Errorf("supply slot steps = %+v, want R2 (wait at N1B first)", s)
	}
	// The evac leg (R1) carries no delivery node: Core derives its true
	// destination (the back position) from the steps. The front node stored
	// here misbound a delivery at HK.
	if dn := action.EvacOrder.Complex.DeliveryNode; dn != "" {
		t.Errorf("evac DeliveryNode = %q, want empty (Core-derived from steps); a stored front node is the 07-14 lie", dn)
	}
}

// The press-index different-bin-type case is handled by the per-
// position fan-out post-processor in changeover.go before the planner
// sees the diff list. Tests for that fan-out live in
// changeover_diff_test.go; the synthesized per-position diffs that the
// fan-out produces route through the planner via the
// TestPlanNodeAction_PressPosition_* tests below.

// A synthesized per-position diff (SwapMode = pressPositionSwapMode)
// routes through BuildSwapChangeoverSteps' per-position case: single-
// order shape, 4 steps, no operator gate.
func TestPlanNodeAction_PressPosition_SwapRoutesToPerPositionBuilder(t *testing.T) {
	t.Parallel()
	from := processes.NodeClaim{
		CoreNodeName:        "POS-A",
		PayloadCode:         "PART-A",
		Role:                "consume",
		SwapMode:            pressPositionSwapMode,
		InboundSource:       "MARKET",
		OutboundDestination: "DEST",
	}
	to := processes.NodeClaim{
		CoreNodeName:        "POS-A",
		PayloadCode:         "PART-B",
		Role:                "consume",
		SwapMode:            pressPositionSwapMode,
		InboundSource:       "MARKET",
		OutboundDestination: "DEST",
	}
	diff := ChangeoverNodeDiff{
		CoreNodeName: "POS-A",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "POS-A"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected NodeAction.Err: %v", action.Err)
	}
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil {
		t.Fatal("expected supply order with the per-position 5-step list")
	}
	if action.EvacOrder != nil {
		t.Error("evac order must be nil — per-position is single-order shape")
	}
	steps := action.SupplyOrder.Complex.Steps
	// Released at the position (ready), then lift, drop, fetch, deliver.
	if len(steps) != 5 {
		t.Fatalf("expected 5 steps, got %d", len(steps))
	}
}

// Per-position Evacuate routes the same way (parent SituationEvacuate
// is unusual when bin types differ, but the dispatch must handle it).
func TestPlanNodeAction_PressPosition_EvacuateRoutesToPerPositionBuilder(t *testing.T) {
	t.Parallel()
	from := processes.NodeClaim{
		CoreNodeName:        "POS-A",
		PayloadCode:         "PART-A",
		Role:                "consume",
		SwapMode:            pressPositionSwapMode,
		InboundSource:       "MARKET",
		OutboundDestination: "DEST",
	}
	to := processes.NodeClaim{
		CoreNodeName:        "POS-A",
		PayloadCode:         "PART-A",
		Role:                "consume",
		SwapMode:            pressPositionSwapMode,
		InboundSource:       "MARKET",
		OutboundDestination: "DEST",
	}
	diff := ChangeoverNodeDiff{
		CoreNodeName: "POS-A",
		Situation:    SituationEvacuate,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "POS-A"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err != nil {
		t.Fatalf("unexpected NodeAction.Err: %v", action.Err)
	}
	if action.SupplyOrder == nil || action.SupplyOrder.Complex == nil {
		t.Fatal("expected supply order with the per-position 4-step list")
	}
	if len(action.SupplyOrder.Complex.Steps) != 5 {
		t.Errorf("expected 5 steps, got %d", len(action.SupplyOrder.Complex.Steps))
	}
}

// Per-mode changeover field validation: each mode's builder names the field
// it needs and the style that lacks it (cannotPlanError), for the planner's
// NodeAction.Err.
func TestChangeoverSwap_PerModeNamesTheFieldAndTheStyle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		fromMode   protocol.SwapMode
		from       processes.NodeClaim
		to         processes.NodeClaim
		wantSubstr []string // substrings that must appear in the error
		wantOK     bool     // when true, the swap plans
	}{
		{
			name:     "single_robot_complete",
			fromMode: "single_robot",
			from:     processes.NodeClaim{SwapMode: "single_robot", OutboundStaging: "OS", OutboundDestination: "OD"},
			to:       processes.NodeClaim{InboundStaging: "IS"},
			wantOK:   true,
		},
		{
			// No staging on either style and no source: rule 6 finds no place
			// for the new bin, and rule 8's direct trip needs the source.
			name:       "single_robot_no_place_and_no_source",
			fromMode:   "single_robot",
			from:       processes.NodeClaim{SwapMode: "single_robot", OutboundStaging: "OS", OutboundDestination: "OD"},
			to:         processes.NodeClaim{}, // no InboundStaging, no InboundSource
			wantSubstr: []string{"entering style", "Inbound source"},
		},
		{
			name:       "two_robot_missing_destination",
			fromMode:   "two_robot",
			from:       processes.NodeClaim{SwapMode: "two_robot"}, // no OutboundDestination
			to:         processes.NodeClaim{InboundStaging: "IS"},
			wantSubstr: []string{"leaving style", "Outbound destination"},
		},
		{
			name:     "two_robot_complete",
			fromMode: "two_robot",
			from:     processes.NodeClaim{SwapMode: "two_robot", OutboundDestination: "OD"},
			to:       processes.NodeClaim{InboundStaging: "IS"},
			wantOK:   true,
		},
		{
			name:       "press_index_missing_paired",
			fromMode:   "two_robot_press_index",
			from:       processes.NodeClaim{SwapMode: "two_robot_press_index", OutboundDestination: "OD"},
			to:         processes.NodeClaim{InboundSource: "MARKET"},
			wantSubstr: []string{"Paired core node"},
		},
		{
			name:     "press_index_complete",
			fromMode: "two_robot_press_index",
			from:     processes.NodeClaim{SwapMode: "two_robot_press_index", PairedCoreNode: "B", OutboundDestination: "OD"},
			to:       processes.NodeClaim{InboundSource: "MARKET"},
			wantOK:   true,
		},
		{
			name:       "sequential_missing_inbound_source",
			fromMode:   "sequential",
			from:       processes.NodeClaim{SwapMode: "sequential", PairedCoreNode: "B", OutboundDestination: "OD"},
			to:         processes.NodeClaim{}, // no InboundSource
			wantSubstr: []string{"entering style", "Inbound source"},
		},
		{
			name:     "sequential_complete",
			fromMode: "sequential",
			from:     processes.NodeClaim{SwapMode: "sequential", PairedCoreNode: "B", OutboundDestination: "OD"},
			to:       processes.NodeClaim{InboundSource: "MARKET"},
			wantOK:   true,
		},
		{
			// No partner is a one-node line, not a missing field.
			name:     "sequential_no_partner_complete",
			fromMode: "sequential",
			from:     processes.NodeClaim{SwapMode: "sequential", OutboundDestination: "OD"},
			to:       processes.NodeClaim{InboundSource: "MARKET"},
			wantOK:   true,
		},
		{
			// Synthesized per-position claim from the press-index different-
			// bin-type fan-out. Missing OutboundDestination should surface
			// the same diagnostic shape as other modes.
			name:       "press_position_missing_outbound_destination",
			fromMode:   pressPositionSwapMode,
			from:       processes.NodeClaim{SwapMode: pressPositionSwapMode},
			to:         processes.NodeClaim{InboundSource: "MARKET"},
			wantSubstr: []string{"leaving style", "Outbound destination"},
		},
		{
			name:     "press_position_complete_passes",
			fromMode: pressPositionSwapMode,
			from:     processes.NodeClaim{SwapMode: pressPositionSwapMode, OutboundDestination: "DEST"},
			to:       processes.NodeClaim{InboundSource: "MARKET"},
			wantOK:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.from.CoreNodeName, tc.to.CoreNodeName = "N1", "N1"
			diff := ChangeoverNodeDiff{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &tc.from, ToClaim: &tc.to}
			action := planSwapAction(changeoverPlaces{}, changeover.NodeAction{}, diff, &processes.Node{Name: "N1"}, nil)
			if tc.wantOK {
				if action.Err != nil {
					t.Errorf("expected the swap to plan, got %v", action.Err)
				}
				return
			}
			if action.Err == nil {
				t.Fatalf("expected a refusal, got none")
			}
			if _, ok := errors.AsType[*cannotPlanError](action.Err); !ok {
				t.Errorf("the refusal %v names no field (not a cannotPlanError)", action.Err)
			}
			for _, want := range tc.wantSubstr {
				if !strings.Contains(action.Err.Error(), want) {
					t.Errorf("the refusal %q does not contain %q", action.Err, want)
				}
			}
		})
	}
}

// Per-mode field validation emits an operator-readable diagnostic
// naming the missing field and the style that lacks it.
func TestPlanNodeAction_MissingFieldDiagnostic(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", "consume")
	from.SwapMode = "two_robot"
	from.OutboundDestination = "" // missing
	to := fullSwapClaim("N1", "PART-B", "consume")
	diff := ChangeoverNodeDiff{
		CoreNodeName: "N1",
		Situation:    SituationSwap,
		FromClaim:    &from,
		ToClaim:      &to,
	}
	node := &processes.Node{ID: 42, Name: "N1"}
	action := planNodeAction(diff, node, false, nil)

	if action.Err == nil {
		t.Fatal("expected NodeAction.Err for missing OutboundDestination")
	}
	msg := action.Err.Error()
	if !strings.Contains(msg, "two_robot changeover requires") {
		t.Errorf("err must name the mode and changeover context: %q", msg)
	}
	if !strings.Contains(msg, "Outbound destination") {
		t.Errorf("err must name the missing field: %q", msg)
	}
}

// sequentialPairDiffs builds the two diffs a sequential A/B press produces —
// one per position, each with its own claim pointing back at the other. That
// pairing is the whole point of the per-node design: DiffStyleClaims already
// emits one Swap diff per claimed position, and under per-node orders that is
// correct rather than a double-plan.
func sequentialPairDiffs(role protocol.ClaimRole) (parked, active ChangeoverNodeDiff) {
	mk := func(own, partner, payload string) processes.NodeClaim {
		c := fullSwapClaim(own, payload, role)
		c.SwapMode = protocol.SwapModeSequential
		c.PairedCoreNode = partner
		return c
	}
	// Tie-break on an empty active-pull snapshot is canonical by name, so with
	// A_POS / B_POS the parked side is A_POS.
	fromA, toA := mk("A_POS", "B_POS", "PART-FROM"), mk("A_POS", "B_POS", "PART-TO")
	fromB, toB := mk("B_POS", "A_POS", "PART-FROM"), mk("B_POS", "A_POS", "PART-TO")
	parked = ChangeoverNodeDiff{CoreNodeName: "A_POS", Situation: SituationSwap, FromClaim: &fromA, ToClaim: &toA}
	active = ChangeoverNodeDiff{CoreNodeName: "B_POS", Situation: SituationSwap, FromClaim: &fromB, ToClaim: &toB}
	return parked, active
}

// TestPlanNodeAction_Sequential_IsPerNode: sequential is not one order for two
// nodes; it pulls from two nodes. Each diff builds only its own position's
// five steps (wait, lift, out, refill, deliver), the same shape
// buildPressIndexPerPositionSwap uses, and touches no step at the partner's
// node. Both sides open with a station wait at their own node, so each is
// operator-released, with the safety in the release and flip guards.
//
// Scar: one nine-step order spanning both positions was planned twice, since
// DiffStyleClaims emits a Swap diff per claimed position, and the two identical
// orders deadlocked on the same bins ("reserve miss: bins present but none
// available").
func TestPlanNodeAction_Sequential_IsPerNode(t *testing.T) {
	t.Parallel()
	parked, active := sequentialPairDiffs(protocol.ClaimRoleProduce)

	parkedAction := planNodeAction(parked, &processes.Node{ID: 1, Name: "A_POS"}, false, nil)
	activeAction := planNodeAction(active, &processes.Node{ID: 2, Name: "B_POS"}, false, nil)

	for _, tc := range []struct {
		label  string
		action changeover.NodeAction
	}{{"parked", parkedAction}, {"active", activeAction}} {
		if tc.action.Err != nil {
			t.Fatalf("%s side failed to plan: %v", tc.label, tc.action.Err)
		}
		if tc.action.SupplyOrder == nil || tc.action.SupplyOrder.Complex == nil {
			t.Fatalf("%s side produced no order", tc.label)
		}
		if tc.action.EvacOrder != nil {
			t.Errorf("%s side produced a second order; per-node sequential is ONE order per position",
				tc.label)
		}
	}

	// ── EACH SIDE: the same five steps, at its own node only ──
	//
	// Both positions open with a station wait: one release per node, sequenced
	// as the operator likes.
	ps := parkedAction.SupplyOrder.Complex.Steps
	if len(ps) != 5 {
		t.Fatalf("parked order has %d steps, want 5 (wait, lift, out, refill, deliver): %+v", len(ps), ps)
	}
	if ps[0].Action != "wait" || ps[0].Node != "A_POS" {
		t.Fatalf("parked order opens with %+v, want a station wait at its OWN position A_POS — every "+
			"position is operator-released", ps[0])
	}
	if ps[1].Action != "pickup" || ps[1].Node != "A_POS" || ps[4].Node != "A_POS" {
		t.Errorf("parked order lifts at %q and ends at %q, want both at its OWN position A_POS: %+v",
			ps[1].Node, ps[4].Node, ps)
	}
	// ROBOT ARRIVES EMPTY-HANDED: the new bin is fetched only after the old one
	// has cleared, so a position whose operator has not pressed anything is not
	// holding material hostage in the aisle.
	if ps[3].Action != "pickup" {
		t.Errorf("step 3 is %+v, want the refill AFTER the old bin's dropoff", ps[3])
	}
	for _, s := range ps {
		if s.Node == "B_POS" {
			t.Errorf("the parked order touches B_POS (%+v). Each position's order is its own — a step "+
				"at the partner's node is the whole-press shape coming back, and two of these orders "+
				"exist, so they would race for the same bins.", s)
		}
	}

	// ── THE ACTIVE SIDE: opens with a wait at its own node ──
	as := activeAction.SupplyOrder.Complex.Steps
	if len(as) != 5 {
		t.Fatalf("active order has %d steps, want 5 (wait + the same 4-step trip): %+v", len(as), as)
	}
	if as[0].Action != "wait" || as[0].Node != "B_POS" {
		t.Fatalf("active order opens with %+v, want a station wait at its OWN position B_POS", as[0])
	}
	if as[1].Action != "pickup" || as[1].Node != "B_POS" {
		t.Errorf("active order's first work step is %+v, want the pickup at B_POS", as[1])
	}
	for _, s := range as {
		if s.Node == "A_POS" {
			t.Errorf("the active order touches A_POS (%+v) — same whole-press regression, other side", s)
		}
	}
}

// TestPlanNodeAction_Sequential_ParkedProducePicksUpAnEmpty: on a produce
// press the active position holds the outgoing style's partial full (a
// payload-matched retrieve, so its order carries the from-payload), and the
// parked position an on-deck empty, so its pickup is flagged Empty and takes
// the carrier whatever is stamped on it, as swap.pressIndex's on-deck flag does.
// A from-style full retrieve there matches nothing and waits for ever on
// `finder-node-empty`. Produce only: a consume sequential press parks a full
// standby bin and keeps its full-retrieve invariant.
func TestPlanNodeAction_Sequential_ParkedProducePicksUpAnEmpty(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		role      protocol.ClaimRole
		wantEmpty bool
	}{
		{protocol.ClaimRoleProduce, true},
		{protocol.ClaimRoleConsume, false},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			t.Parallel()
			parked, active := sequentialPairDiffs(tc.role)
			parkedAction := planNodeAction(parked, &processes.Node{ID: 1, Name: "A_POS"}, false, nil)
			activeAction := planNodeAction(active, &processes.Node{ID: 2, Name: "B_POS"}, false, nil)

			// Step 0 is the station wait on both sides now; step 1 is the lift.
			ps := parkedAction.SupplyOrder.Complex.Steps
			if ps[1].Empty != tc.wantEmpty {
				t.Errorf("parked %s order's opening pickup at %q has Empty=%v, want %v. A produce press "+
					"parks an on-deck EMPTY; a consume press parks a FULL standby of the OLD style, "+
					"which it lifts like any other old bin.",
					tc.role, ps[1].Node, ps[1].Empty, tc.wantEmpty)
			}

			// The ACTIVE side lifts a real full off the line in both roles, so it
			// is never flagged and always carries the outgoing style.
			as := activeAction.SupplyOrder.Complex.Steps
			if as[1].Empty {
				t.Errorf("active %s order's pickup at %q is flagged Empty — that position is running "+
					"production and holds the outgoing style's bin", tc.role, as[1].Node)
			}
			if got := activeAction.SupplyOrder.Complex.PayloadCode; got != "PART-FROM" {
				t.Errorf("active %s order carries payload %q, want the OUTGOING style PART-FROM — "+
					"blank lets lookupPayloadMeta backfill it to the incoming style and the pickup "+
					"then matches nothing (the ALN_001 shape)", tc.role, got)
			}
		})
	}
}

// TestPlanNodeAction_Sequential_AMarkedParkedProduceLiftsAnEmpty: the tool
// change's trip at a marked produce pair's parked side lifts its on-deck empty
// as the swap's trip there does (the test above): flagged Empty, the order
// naming no leaving part. The active side lifts the outgoing style's partial
// and names it; a consume pair parks a full standby and lifts it as an old bin.
func TestPlanNodeAction_Sequential_AMarkedParkedProduceLiftsAnEmpty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role      protocol.ClaimRole
		wantEmpty bool
	}{
		{protocol.ClaimRoleProduce, true},
		{protocol.ClaimRoleConsume, false},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			t.Parallel()
			parked, active := sequentialPairDiffs(tc.role)
			for i, side := range []struct {
				diff      ChangeoverNodeDiff
				wantEmpty bool
			}{{parked, tc.wantEmpty}, {active, false}} {
				side.diff.FromClaim.ChangeoverEvacNodes = []string{side.diff.CoreNodeName}
				a := planNodeAction(side.diff, &processes.Node{ID: int64(i + 1), Name: side.diff.CoreNodeName}, false, nil)
				if a.Err != nil || !a.ClearsAtStart || a.SupplyOrder == nil || a.SupplyOrder.Complex == nil {
					t.Fatalf("%s %s: not planned as the tool change's trip (err %v)", tc.role, side.diff.CoreNodeName, a.Err)
				}
				lift := a.SupplyOrder.Complex.Steps[0]
				wantPart := "PART-FROM"
				if side.wantEmpty {
					wantPart = ""
				}
				if lift.Empty != side.wantEmpty || a.SupplyOrder.Complex.PayloadCode != wantPart {
					t.Errorf("%s %s: the tool change lifts %s with Empty=%v naming %q; want Empty=%v naming %q. "+
						"A produce pair's parked side holds an on-deck empty, and a lift that names the "+
						"leaving part matches no bin there.", tc.role, side.diff.CoreNodeName, lift.Node,
						lift.Empty, a.SupplyOrder.Complex.PayloadCode, side.wantEmpty, wantPart)
				}
			}
		})
	}
}

// TestSequentialReuseSkip_PlansExactlyOneOrder is the accounting half of the
// reuse-skip, and it is a separate claim from "the diff says unchanged".
//
// The changeover episode stamps expected_orders from Plan.OrderCount(), which
// counts the Supply/Evac orders each action carries. A skipped side must
// therefore contribute ZERO — if it contributed one, the episode would sit
// waiting for an order that is never created and never close.
//
// Produce same-carrier, an empty on one side: ONE order, for the other.
// Consume same-carrier: TWO, because consume never skips.
func TestSequentialReuseSkip_PlansExactlyOneOrder(t *testing.T) {
	t.Parallel()
	sameCarrier := map[string]string{"PART-FROM": "STANDARD-SM", "PART-TO": "STANDARD-SM"}
	nodes := []processes.Node{
		{ID: 1, Name: "A_POS", CoreNodeName: "A_POS"},
		{ID: 2, Name: "B_POS", CoreNodeName: "B_POS"},
	}

	for _, tc := range []struct {
		role protocol.ClaimRole
		want int
	}{
		{protocol.ClaimRoleProduce, 1},
		{protocol.ClaimRoleConsume, 2},
	} {
		diffs := ApplySequentialReuseShortcut(seqReuseDiffs(tc.role), ksCatalog(sameCarrier), emptyOn("STANDARD-SM", "A_POS"))
		plan := BuildChangeoverPlan(diffs, nodes, false, nil, toolingChangeover{}, changeoverPlaces{})
		if got := plan.OrderCount(); got != tc.want {
			t.Errorf("%s same-carrier changeover plans %d orders, want %d. expected_orders is stamped "+
				"from this count at episode open and never recomputed, so a skipped side that still "+
				"contributes one leaves the episode waiting forever for an order nobody creates.",
				tc.role, got, tc.want)
		}
	}
}

// TestChangeoverSwap_AFullPairPlansAndARefusalNamesTheBlankSide: for every
// configurable mode, the index press's per-position marker and the retired
// "simple" (which takes the single-robot arm), a pair with every field
// populated plans; and with one side blanked, a refusal names that side and
// never the full one. Two blank claims cannot tell a builder that reads the
// wrong side from one that reads the right one, so each side is blanked on its
// own.
func TestChangeoverSwap_AFullPairPlansAndARefusalNamesTheBlankSide(t *testing.T) {
	t.Parallel()
	modes := changeoverSwapModes()
	plan := func(from, to processes.NodeClaim) error {
		from.CoreNodeName, to.CoreNodeName = "N1", "N1"
		diff := ChangeoverNodeDiff{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &from, ToClaim: &to}
		return planSwapAction(changeoverPlaces{}, changeover.NodeAction{}, diff, &processes.Node{Name: "N1"}, nil).Err
	}
	for _, mode := range modes {
		full := processes.NodeClaim{SwapMode: mode}
		for _, f := range flowspec.Fields() {
			setClaimFieldForTest(&full, f)
		}
		if err := plan(full, full); err != nil {
			t.Errorf("mode %q: a fully populated pair does not plan: %v", mode, err)
		}
		for _, blank := range []flowspec.Side{flowspec.SideFrom, flowspec.SideTo} {
			from, to := full, full
			if blank == flowspec.SideFrom {
				from = processes.NodeClaim{SwapMode: mode}
			} else {
				to = processes.NodeClaim{SwapMode: full.SwapMode}
			}
			err := plan(from, to)
			var c *cannotPlanError
			if err != nil && (!errors.As(err, &c) || c.Side != blank) {
				t.Errorf("mode %q with the %s side blank: the refusal %v does not name that side", mode, blank, err)
			}
		}
	}
}

// setClaimFieldForTest populates one flowspec field on a stored claim with a
// distinct non-zero value.
func setClaimFieldForTest(c *processes.NodeClaim, f flowspec.Field) {
	v := "X-" + string(f)
	switch f {
	case flowspec.InboundStaging:
		c.InboundStaging = v
	case flowspec.OutboundStaging:
		c.OutboundStaging = v
	case flowspec.PairedCoreNode:
		c.PairedCoreNode = v
	case flowspec.OutboundDestination:
		c.OutboundDestination = v
	case flowspec.InboundSource:
		c.InboundSource = v
	case flowspec.PayloadCode:
		c.PayloadCode = v
	case flowspec.AllowedPayloadCodes:
		c.AllowedPayloadCodes = []string{v}
	case flowspec.ReorderPoint:
		c.ReorderPoint = 7
	case flowspec.AutoReorder:
		c.AutoReorder = true
	case flowspec.LinesideSoftThreshold:
		c.LinesideSoftThreshold = 7
	case flowspec.Sequence:
		c.Sequence = 7
	case flowspec.KeepStagedNode:
		c.KeepStagedNode = v
	case flowspec.ChangeoverEvacNodes:
		c.ChangeoverEvacNodes = []string{v}
	case flowspec.ChangeoverCarryoverDisposition:
		c.ChangeoverCarryoverDisposition = domain.CarryoverKeepLineside
	case flowspec.ReuseCompatibleBins:
		c.ReuseCompatibleBins = true
	case flowspec.RefillBy:
		c.RefillBy = protocol.RefillByIndexRobot
	case flowspec.AutoConfirm:
		c.AutoConfirm = true
	case flowspec.AutoPush:
		c.AutoPush = true
	case flowspec.KeyRoute:
		c.KeyRoute = []string{v}
	case flowspec.KeyTask:
		c.KeyTask = "load"
	}
}
