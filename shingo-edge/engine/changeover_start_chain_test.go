package engine

import (
	"errors"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// TestChangeoverStart_CancelsWhatWorksThePositionBehindTheFront: an index line
// that changes over has orders on its process node at the position behind its
// front: a move off it, one bound for it (Robot 3's trip), and an index leg that
// lifts there. START names the position to Core, whose act cancels all three:
// Core judges by steps, not by whose order it is. On a line that also keeps a
// spot, the line is in START's lock set twice over and is locked once
// (lockCells): cellLockFor is not re-entrant, so a second lock would hang the
// start here.
func TestChangeoverStart_CancelsWhatWorksThePositionBehindTheFront(t *testing.T) {
	t.Parallel()
	for _, spot := range []struct {
		name string
		keep bool
	}{{"no spot", false}, {"keeps a spot", true}} {
		t.Run(spot.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex, spot.keep, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex, spot.keep, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}})
			nodeID := fx.nodeIDs["L1"]
			deck := "KSCO-PAIR-L1"

			off, err := fx.eng.orderMgr.CreateMoveOrderForBinServing("", &nodeID, deck, "KSCO-DEST", "OTHER", orders.SeenBin{ID: 77}, orders.Origin{})
			testutil.MustNoErr(t, err, "a move off the position")
			to, err := fx.eng.orderMgr.CreateMoveOrder(&nodeID, 1, "SRC-OLD", deck, false, orders.Origin{})
			testutil.MustNoErr(t, err, "a move to the position")
			index, err := fx.eng.orderMgr.CreateComplexOrder(&nodeID, 1, "KSCO-DEST", "L1",
				[]protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: deck}, {Action: protocol.ActionDropoff, Node: "KSCO-DEST"}},
				orders.Origin{})
			testutil.MustNoErr(t, err, "an index leg lifting at the on-deck")

			startKSChangeover(t, fx)

			for _, c := range []struct {
				name      string
				id        int64
				cancelled bool
			}{{"the move off it", off.ID, true}, {"the move to it", to.ID, true}, {"the index leg", index.ID, true}} {
				o, err := fx.db.GetOrder(c.id)
				testutil.MustNoErr(t, err, c.name)
				if got := o.Status == protocol.StatusCancelled; got != c.cancelled {
					t.Errorf("%s is %s after START; want cancelled %v", c.name, o.Status, c.cancelled)
				}
			}
		})
	}
}

// TestPressRequest_ARequestLetInAfterAStartIsRefused: a line with no spot that a
// changeover changes is in its start's lock set, so a REQUEST on it that passed the changeover guard and then waited on the
// cell lock is asked again under it, as on a keep-staged line
// (TestKeepStagedRequest_ARequestLetInAfterAStartIsRefused, whose choreography
// this is: the changeover arms only once the request is parked on the lock).
func TestPressRequest_ARequestLetInAfterAStartIsRefused(t *testing.T) {
	t.Parallel()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobotPressIndex, false, false}},
		[]coClaim{{"L1", "", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobotPressIndex, false, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
			"KSCO-PAIR-L1": {Occupied: true, PayloadCode: "PART-OLD"}})
	proc, err := fx.db.GetProcess(fx.processID)
	testutil.MustNoErr(t, err, "process")

	mu := fx.eng.cellLockFor(&processes.NodeClaim{CoreNodeName: "L1"})
	mu.Lock()
	done := make(chan error, 1)
	gid := make(chan string, 1)
	go func() {
		gid <- goroutineID()
		_, err := fx.eng.RequestNodeMaterial(fx.nodeIDs["L1"], 1)
		done <- err
	}()
	waitParkedOnCellLock(t, <-gid, done)
	_, err = fx.eng.changeoverService.Create(fx.processID, proc.ActiveStyleID, fx.toStyleID, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "arm the changeover")
	mu.Unlock()

	var armed *ChangeoverArmedError
	if err := <-done; !errors.As(err, &armed) {
		t.Fatalf("the request let in after the changeover armed returned %v, want ChangeoverArmedError", err)
	}
	live, err := fx.db.ListActiveOrdersByProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "orders")
	if len(live) != 0 {
		t.Fatalf("%d order(s) created by a request refused under the lock", len(live))
	}
}

// TestStartLockedLines_EveryChangingLineAndEverySpotLine: whatever its swap
// type, a line the changeover changes is START's to hold, and so is a line that
// keeps a spot though nothing changes at it; a line that is neither is not.
func TestStartLockedLines_EveryChangingLineAndEverySpotLine(t *testing.T) {
	t.Parallel()
	for _, mode := range protocol.ConfigurableSwapModes() {
		from := []processes.NodeClaim{{CoreNodeName: "CHANGES", PayloadCode: "OLD", SwapMode: mode},
			{CoreNodeName: "SPOTTED", PayloadCode: "P", SwapMode: mode, KeepStagedNode: "SPOT"},
			{CoreNodeName: "SAME", PayloadCode: "P", SwapMode: mode}}
		to := slices.Clone(from)
		to[0].PayloadCode = "NEW"
		got := startLockedLines(from, to)
		slices.Sort(got)
		if want := []string{"CHANGES", "SPOTTED"}; !slices.Equal(slices.Compact(got), want) {
			t.Errorf("%s: START holds %v, want %v", mode, got, want)
		}
	}
	// Whatever stands on the line, every node the plan changes is held: the
	// locks are taken before the line is read.
	for _, r := range append(rulesTableRows(), rulesAxisRows()...) {
		leave, enter := r.claims()
		held := startLockedLines(leave, enter)
		for _, binTypes := range [][][2]string{{{"PART-L", "TOTE"}, {"PART-E", "TOTE"}}, {{"PART-L", "TOTE"}, {"PART-E", "RACK"}}} {
			plan := &changeoverPlan{diffs: PlanPressPositions(DiffStyleClaims(leave, enter), rulesCatalog(binTypes), nil)}
			for _, n := range changingNodeSet(plan) {
				if !slices.Contains(held, n) {
					t.Errorf("%s: the plan changes %s, which START does not hold (%v)", r.key(), n, held)
				}
			}
		}
	}
}
