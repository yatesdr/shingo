package store

import (
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// seedSwapReadyFixture wires up the minimum rows needed to exercise
// ComputeSwapReady: a process with a node, a style with a two_robot claim,
// two orders whose IDs we track on the runtime, and a runtime row pointing
// at them. It returns the DB handle plus the bits the caller may want to
// mutate (claim, runtime, order A id, order B id).
func seedSwapReadyFixture(t *testing.T) (db *DB, claim *processes.NodeClaim, runtime *processes.RuntimeState, orderA, orderB int64) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sv.db")
	d, err := Open(dbPath)
	testutil.MustNoErr(t, err, "open store")
	t.Cleanup(func() { d.Close() })

	processID, err := d.CreateProcess("SWAP-PROC", "swap test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := d.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "SWAP-NODE",
		Code:         "SN1",
		Name:         "Swap Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := d.CreateStyle("SWAP-STYLE", "swap style", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, d.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err := d.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "SWAP-NODE",
		Role:                "produce",
		SwapMode:            "two_robot",
		PayloadCode:         "WIDGET",
		UOPCapacity:         100,
		InboundStaging:      "SWAP-IN-STAGING",
		OutboundStaging:     "SWAP-OUT-STAGING",
		OutboundDestination: "SWAP-OUT",
		InboundSource:       "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	gotClaim, err := d.GetStyleNodeClaimByNode(styleID, "SWAP-NODE")
	testutil.MustNoErr(t, err, "get claim")

	aID, err := d.CreateOrder("uuid-a", "complex", &nodeID, false, 1, "", "", "", protocol.Height{}, false, "WIDGET", "", "")
	testutil.MustNoErr(t, err, "create order A")
	bID, err := d.CreateOrder("uuid-b", "complex", &nodeID, false, 1, "", "", "", protocol.Height{}, false, "WIDGET", "", "")
	testutil.MustNoErr(t, err, "create order B")

	if _, err := d.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	cID := claimID
	testutil.MustNoErr(t, d.SetProcessNodeRuntime(nodeID, &cID, 0), "set runtime")
	testutil.MustNoErr(t, d.UpdateProcessNodeRuntimeOrders(nodeID, &aID, &bID), "update runtime orders")
	// Sibling-link the pair, as every site that creates a two-robot pair does
	// (LinkOrderSiblings): ComputeSwapReady's order-graph predicate needs it.
	testutil.MustNoErr(t, d.LinkOrderSiblings(aID, bID), "link siblings")
	rt, err := d.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")

	return d, gotClaim, rt, aID, bID
}

func TestComputeSwapReady_BothStaged(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "mark A staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	if !ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("expected SwapReady=true when both orders staged")
	}
}

// TestComputeSwapReady_OnlyOneStaged pins that the StagedOrderID leg (B, the
// positional evac) is the gate: B staged with A in_transit reads true, and A
// staged with B in_transit reads false, since B is not parked at the line yet.
func TestComputeSwapReady_OnlyOneStaged(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)

	// B (StagedOrderID, lineside robot) staged; A (ActiveOrderID) in_transit:
	// the gating leg is parked.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	if !ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("expected SwapReady=true when StagedOrderID (B, lineside robot) is at staged — the new gating signal")
	}

	// Inverse: A staged, B in_transit. B is not the parked one, so the
	// operator waits for B.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "mark A staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "in_transit"), "mark B in_transit")
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("expected SwapReady=false when only ActiveOrderID (A) is staged and B has not yet arrived — B is the gate, not A")
	}
}

// TestComputeSwapReady_SupplyStatusIrrelevant pins that the parked evac is the
// single gate: the supply's status, faulted included, does not take the button
// away. swap_ready gates /release-staged, whose release holds a leg Core will
// not take yet and sends it when it can, so one click already means "go for
// the pair".
//
// Scar: on an ALN_003 timeline the supply faulted three times while the evac
// sat parked; a supply gate would have taken the button away during each
// fault, in the window the operator was trying to release through.
func TestComputeSwapReady_SupplyStatusIrrelevant(t *testing.T) {
	t.Parallel()
	for _, supplyStatus := range []string{
		"staged", "in_transit", "acknowledged", "pending", "queued", "faulted",
	} {
		t.Run(supplyStatus, func(t *testing.T) {
			t.Parallel()
			db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
			testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
			testutil.MustNoErr(t, db.UpdateOrderStatus(aID, supplyStatus), "mark A "+supplyStatus)
			if !ComputeSwapReady(db, claim, runtime, nil) {
				t.Errorf("supply=%s: SwapReady=false, want true — the parked evac is the single gate; A4-ii defers the supply", supplyStatus)
			}
		})
	}
}

// TestComputeSwapReady_PressIndexSurvivesSupplyStatus pins that no return keyed
// on the other leg's status comes before the press-index either-leg branch:
// with the staged-slot leg parked, a press-index pair reads true whatever the
// other leg's status. A false there would take the pair's RELEASE away: the
// modal (cellCardAction) shows a pair released as one with swap_ready false
// as a disabled wait.
func TestComputeSwapReady_PressIndexSurvivesSupplyStatus(t *testing.T) {
	t.Parallel()
	for _, otherStatus := range []string{"pending", "queued", "acknowledged", "faulted", "in_transit"} {
		t.Run(otherStatus, func(t *testing.T) {
			t.Parallel()
			db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
			claim.SwapMode = protocol.SwapModeTwoRobotPressIndex
			testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
			testutil.MustNoErr(t, db.UpdateOrderStatus(aID, otherStatus), "mark A "+otherStatus)
			if !ComputeSwapReady(db, claim, runtime, nil) {
				t.Errorf("press-index, staged leg parked, other=%s: SwapReady=false, want true (hop A4-iv)", otherStatus)
			}
		})
	}
}

// TestComputeSwapReady_StaleActiveOrderPointer pins the linkage check on a pair
// whose both runtime pointers are populated, where ResolveSwapPair walks no
// sibling pointer: an ActiveOrderID gone stale on an unrelated live order,
// while the evac is linked to a third, must not read as the supply half, or
// ReleaseStagedOrders would release an order of no swap at this node. The
// evac's pointer must name the resolved supply, not merely exist.
func TestComputeSwapReady_StaleActiveOrderPointer(t *testing.T) {
	t.Parallel()
	db, claim, _, aID, bID := seedSwapReadyFixture(t)
	// A third, unrelated live order — what a stale ActiveOrderID points at.
	strayID, err := db.CreateOrder("uuid-stray", "complex", nil, false, 1, "", "", "", protocol.Height{}, false, "WIDGET", "", "")
	testutil.MustNoErr(t, err, "create stray order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(strayID, "in_transit"), "stray in_transit")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")

	// Evac (B) stays correctly linked to A; the runtime's ACTIVE slot is stale.
	stale := &processes.RuntimeState{StagedOrderID: &bID, ActiveOrderID: &strayID}
	if ComputeSwapReady(db, claim, stale, nil) {
		t.Error("expected SwapReady=false when ActiveOrderID names an order the evac is not paired with — releasing it would touch an unrelated order")
	}
	if _, _, err := ResolveSwapPair(db, stale, nil); err == nil {
		t.Error("expected ResolveSwapPair to reject a stale ActiveOrderID — the engine release path resolves through here too")
	}
}

// TestComputeSwapReady_PressIndex_EitherLegStaged pins the press-index
// relaxation: its positional names are inverted (R1 is the evac, R2 the
// supply) and its legs are fleet-sequenced, so RELEASE shows when either leg
// is parked, an index leg in the ActiveOrderID slot included; under two_robot
// the same shape reads false, and with neither leg staged both read false.
//
// Scar: in a Hopkinsville hang a press-index pair's index leg sourced late and
// parked in the active slot while the positional evac was not staged; keyed
// on the evac alone, swap_ready read false and the leg lost its RELEASE.
func TestComputeSwapReady_PressIndex_EitherLegStaged(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	// Promote the pair to press-index. ComputeSwapReady only reads claim.SwapMode
	// (the other press-index fields gate dispatch, not the swap-ready predicate).
	claim.SwapMode = protocol.SwapModeTwoRobotPressIndex

	// ActiveOrderID (A) at staged, StagedOrderID (B) still in_transit. Under
	// two_robot this reads false (B is the sole gate); under press-index the
	// button must appear because a leg of the pair is parked.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "mark A staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "in_transit"), "mark B in_transit")
	if !ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("press-index: expected SwapReady=true when the ActiveOrderID leg is staged — the inverted-role index leg must keep its RELEASE button")
	}

	// Control: with the SAME slot states but two_robot mode, the button stays
	// off (A staged / B in_transit is the un-gated inverse for two_robot).
	claim.SwapMode = protocol.SwapModeTwoRobot
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("two_robot: expected SwapReady=false when only the ActiveOrderID leg is staged — the either-leg relaxation is press-index-only")
	}

	// And press-index still returns false when NEITHER leg is staged.
	claim.SwapMode = protocol.SwapModeTwoRobotPressIndex
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("press-index: expected SwapReady=false when neither leg is staged")
	}
}

// TestComputeSwapReady_OneStagedOneTerminal pins that a pair whose staged-slot
// leg has gone terminal (confirmed, failed, cancelled) reads false while the
// other leg is staged: the cycle is over.
func TestComputeSwapReady_OneStagedOneTerminal(t *testing.T) {
	t.Parallel()
	for _, terminalStatus := range []string{"confirmed", "failed", "cancelled"} {
		t.Run(terminalStatus, func(t *testing.T) {
			t.Parallel()
			db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
			testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "mark A staged")
			if err := db.UpdateOrderStatus(bID, terminalStatus); err != nil {
				t.Fatalf("mark B %s: %v", terminalStatus, err)
			}
			if ComputeSwapReady(db, claim, runtime, nil) {
				t.Errorf("expected SwapReady=false when sibling is terminal (%s) — cycle is over", terminalStatus)
			}
		})
	}
}

// TestComputeSwapReady_ASkippedEvacOffersNoRelease pins a stall as it
// behaves: Core skipped the pair's evac (no_source_bin: Core held no cart at
// the line, as after a retire whose word the Edge lost) and kept the supply
// alive, a skipped evac being a moot skip, not a death
// (Dispatcher.HandleSwapPeerTerminal). The supply parks staged, but the evac
// is the gate, and a skipped evac reads false: no RELEASE is offered, and the
// line waits until a person cancels.
func TestComputeSwapReady_ASkippedEvacOffersNoRelease(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "the supply (A, ActiveOrderID) parks")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "skipped"), "Core skips the evac (B, StagedOrderID)")
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Errorf("a staged supply beside a skipped evac reads swap_ready true; the pin records false, a line " +
			"stalled with no RELEASE: if the pair's RELEASE is now offered on purpose, move this pin with the fix")
	}
}

func TestComputeSwapReady_NonTwoRobotClaim(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "staged"), "mark A staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	// Flip the claim mode — SwapReady should only fire for two_robot swaps.
	claim.SwapMode = "single_robot"
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("expected SwapReady=false for single_robot claim")
	}
}

func TestComputeSwapReady_NilClaim(t *testing.T) {
	t.Parallel()
	db, _, runtime, _, _ := seedSwapReadyFixture(t)
	if ComputeSwapReady(db, nil, runtime, nil) {
		t.Error("expected SwapReady=false when claim is nil")
	}
}

func TestComputeSwapReady_MissingRuntimeOrders(t *testing.T) {
	t.Parallel()
	db, claim, _, _, _ := seedSwapReadyFixture(t)
	// Runtime with no tracked orders.
	empty := &processes.RuntimeState{}
	if ComputeSwapReady(db, claim, empty, nil) {
		t.Error("expected SwapReady=false when runtime has no tracked orders")
	}
}

// TestComputeSwapReady_TaskFallbackWhenRuntimePointersNil pins the task rung on
// the render side: with both runtime pointers nil and the changeover task's
// OldMaterialReleaseOrderID naming a staged evac, RELEASE shows, so the
// operator is not parked on WAITING FOR OTHER ROBOT with no escape. The
// runtime names no node (ProcessNodeID 0), so the staged-legs rung finds
// nothing and the task answers. ResolveSwapPair's twin tells the story.
func TestComputeSwapReady_TaskFallbackWhenRuntimePointersNil(t *testing.T) {
	t.Parallel()
	db, claim, _, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	// The supply leg's status does not gate the button
	// (TestComputeSwapReady_SupplyStatusIrrelevant): both robots are present,
	// only the runtime pointers are lost.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	// Runtime with no tracked orders: both pointers cleared.
	empty := &processes.RuntimeState{}
	// Node task with OldMaterialReleaseOrderID pointing at the evac (B).
	// The planner stamps this at order-creation time; it's the durable
	// pointer that survives runtime mutations.
	task := &processes.NodeTask{OldMaterialReleaseOrderID: &bID}
	if !ComputeSwapReady(db, claim, empty, task) {
		t.Error("expected SwapReady=true via task.OldMaterialReleaseOrderID fallback when both runtime pointers are nil")
	}
}

// TestComputeSwapReady_TaskFallbackRequiresStaged pins that the task rung still
// asks for the evac at staged: a task naming an evac not yet parked reads false.
func TestComputeSwapReady_TaskFallbackRequiresStaged(t *testing.T) {
	t.Parallel()
	db, claim, _, _, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "in_transit"), "mark B in_transit")
	empty := &processes.RuntimeState{}
	task := &processes.NodeTask{OldMaterialReleaseOrderID: &bID}
	if ComputeSwapReady(db, claim, empty, task) {
		t.Error("expected SwapReady=false when task-fallback evac is not yet at staged")
	}
}

// TestComputeSwapReady_DropHasNoSibling_ViaTaskPointer pins that a drop reads
// false through the task rung with no situation check: the changeover applier
// links no siblings when it creates only the evac (applyNodeAction), so the
// drop's evac has no sibling pointer and the order graph answers.
//
// Scar: at SNF2 ALN_002 a drop on a node whose from-claim inherited two_robot
// read swap_ready=true while ComputeSwapReady keyed on SwapMode and the task's
// situation, and the modal's /release-staged then refused it with "no tracked
// orders to release".
func TestComputeSwapReady_DropHasNoSibling_ViaTaskPointer(t *testing.T) {
	t.Parallel()
	db, claim, _, _, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	// Simulate a drop: clear the sibling pointer that the fixture set
	// up for the standard two-robot pair. A real drop never gets one
	// because the applier skips LinkOrderSiblings when only the evac
	// order is created.
	testutil.MustNoErr(t, db.ClearOrderSibling(bID), "clear sibling")
	empty := &processes.RuntimeState{}
	dropTask := &processes.NodeTask{
		OldMaterialReleaseOrderID: &bID,
		Situation:                 "drop",
	}
	if ComputeSwapReady(db, claim, empty, dropTask) {
		t.Error("expected SwapReady=false for drop via task-pointer fallback when evac has no sibling")
	}
}

// TestComputeSwapReady_DropHasNoSibling_ViaRuntimePointer is the drop through
// the runtime pointers: stale state from a prior cycle can leave StagedOrderID
// set on a drop's node, and the evac's missing sibling still reads false with
// no situation check.
func TestComputeSwapReady_DropHasNoSibling_ViaRuntimePointer(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	// See the note in TestComputeSwapReady_PairWithoutSiblingPointer: A must be
	// live, or the sibling check is not the thing being tested. This is the
	// "drop task with a stale ActiveOrderID" shape.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	testutil.MustNoErr(t, db.ClearOrderSibling(bID), "clear sibling")
	dropTask := &processes.NodeTask{Situation: "drop"}
	if ComputeSwapReady(db, claim, runtime, dropTask) {
		t.Error("expected SwapReady=false when runtime points at an order without a sibling (drop on a two-robot-mode node)")
	}
}

// TestComputeSwapReady_PairWithoutSiblingPointer pins the cost of keying on
// the order graph: a pair whose LinkOrderSiblings failed reads as not
// coordinated, and the operator sees WAITING FOR OTHER ROBOT. The operator
// doors that create a pair fail on a link failure (operator_stations.go,
// operator_produce.go); the changeover applier and the sequential backfill log
// it and continue.
func TestComputeSwapReady_PairWithoutSiblingPointer(t *testing.T) {
	t.Parallel()
	db, claim, runtime, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	// A must be in a plausible live status. At its DEFAULT this test can pass
	// for the wrong reason — some unrelated gate answering instead of the
	// linkage check. A test whose premise is "linkage is missing" must fail if
	// only the linkage changes.
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	// Simulate a silent LinkOrderSiblings failure: clear the pointer
	// the fixture set.
	testutil.MustNoErr(t, db.ClearOrderSibling(bID), "clear sibling")
	if ComputeSwapReady(db, claim, runtime, nil) {
		t.Error("expected SwapReady=false when the pair is missing sibling linkage (silent LinkOrderSiblings failure)")
	}
}

// TestResolveSwapPair_RuntimeBothPresent: with both runtime pointers populated
// and linked, they are returned as they stand.
func TestResolveSwapPair_RuntimeBothPresent(t *testing.T) {
	t.Parallel()
	db, _, runtime, aID, bID := seedSwapReadyFixture(t)
	evac, supply, err := ResolveSwapPair(db, runtime, nil)
	testutil.MustNoErr(t, err, "resolve")
	if evac == nil || *evac != bID {
		t.Errorf("expected evac=%d, got %v", bID, evac)
	}
	if supply == nil || *supply != aID {
		t.Errorf("expected supply=%d, got %v", aID, supply)
	}
}

// TestResolveSwapPair_RuntimeStagedNilSiblingWalk: with StagedOrderID nil and
// ActiveOrderID set, ActiveOrderID's sibling resolves the evac.
func TestResolveSwapPair_RuntimeStagedNilSiblingWalk(t *testing.T) {
	t.Parallel()
	db, _, _, aID, bID := seedSwapReadyFixture(t)
	rt := &processes.RuntimeState{ActiveOrderID: &aID}
	evac, supply, err := ResolveSwapPair(db, rt, nil)
	testutil.MustNoErr(t, err, "resolve")
	if evac == nil || *evac != bID {
		t.Errorf("expected evac=%d via sibling walk, got %v", bID, evac)
	}
	if supply == nil || *supply != aID {
		t.Errorf("expected supply=%d, got %v", aID, supply)
	}
}

// TestResolveSwapPair_TaskFallbackWhenRuntimePointersNil pins the task rung on
// the click side: with both runtime pointers nil, the changeover task's
// OldMaterialReleaseOrderID is the evac and its sibling the supply.
//
// Scar: at SNF2 ALN_001, during a swap cycle, both runtime pointers were nil
// and the task named a staged evac. The board's resolver fell back to the task
// and drew RELEASE; the engine's had no task rung and refused every click with
// "no tracked orders to release".
func TestResolveSwapPair_TaskFallbackWhenRuntimePointersNil(t *testing.T) {
	t.Parallel()
	db, _, _, aID, bID := seedSwapReadyFixture(t)
	empty := &processes.RuntimeState{}
	task := &processes.NodeTask{OldMaterialReleaseOrderID: &bID}
	evac, supply, err := ResolveSwapPair(db, empty, task)
	testutil.MustNoErr(t, err, "resolve via task fallback")
	if evac == nil || *evac != bID {
		t.Errorf("expected evac=%d via task fallback, got %v", bID, evac)
	}
	// Supply walked from evac's sibling pointer.
	if supply == nil || *supply != aID {
		t.Errorf("expected supply=%d via sibling walk from task-fallback evac, got %v", aID, supply)
	}
}

// TestResolveSwapPair_EmptyRuntimeAndTask: with no runtime pointer and no task
// it errors ("no tracked orders to release"), where ComputeSwapReady reads
// false.
func TestResolveSwapPair_EmptyRuntimeAndTask(t *testing.T) {
	t.Parallel()
	db, _, _, _, _ := seedSwapReadyFixture(t)
	_, _, err := ResolveSwapPair(db, &processes.RuntimeState{}, nil)
	if err == nil {
		t.Error("expected error when both runtime and task are empty")
	}
}

// TestResolveSwapPair_TaskFallbackSingleLegRejected: a task rung that lands on
// a drop (one leg, no sibling) errors rather than releasing half a pair.
func TestResolveSwapPair_TaskFallbackSingleLegRejected(t *testing.T) {
	t.Parallel()
	db, _, _, _, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.ClearOrderSibling(bID), "clear sibling")
	task := &processes.NodeTask{OldMaterialReleaseOrderID: &bID, Situation: "drop"}
	_, _, err := ResolveSwapPair(db, &processes.RuntimeState{}, task)
	if err == nil {
		t.Error("expected single-leg rejection when task-fallback evac has no sibling")
	}
}

// TestComputeSwapReady_AnswersFromTheClicksResolver pins that ComputeSwapReady
// resolves through ResolveSwapPair, the click's resolver, on the shape where
// the two once differed: StagedOrderID nil, ActiveOrderID on a leg with no
// sibling pointer, and the task naming the staged evac, still linked to it.
// ResolveSwapPair reaches the task only with both pointers nil, so it refuses
// and the button must not show.
//
// Scar: ComputeSwapReady walked a ladder of its own that fell through to the
// task pointer on any miss; on this shape it drew RELEASE and the click
// bounced on "no sibling — not a coordinated pair".
func TestComputeSwapReady_AnswersFromTheClicksResolver(t *testing.T) {
	t.Parallel()
	db, claim, _, aID, bID := seedSwapReadyFixture(t)
	testutil.MustNoErr(t, db.UpdateOrderStatus(bID, "staged"), "mark B staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(aID, "in_transit"), "mark A in_transit")
	testutil.MustNoErr(t, db.ClearOrderSibling(aID), "clear A's sibling pointer")
	rt := &processes.RuntimeState{ActiveOrderID: &aID}
	task := &processes.NodeTask{OldMaterialReleaseOrderID: &bID}
	if _, _, err := ResolveSwapPair(db, rt, task); err == nil {
		t.Fatal("ResolveSwapPair resolved the pair: the fixture no longer reaches the shape where the click fails")
	}
	if ComputeSwapReady(db, claim, rt, task) {
		t.Error("SwapReady=true where the click's own resolution (ResolveSwapPair) fails: the board would draw " +
			"RELEASE and the click would bounce")
	}
}
