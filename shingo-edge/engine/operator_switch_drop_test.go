package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// TestSwitchNodeToTarget_DropAdvancesWithoutTargetClaim pins the drop branch
// of SwitchNodeToTarget: a drop task advances to line_cleared (terminal for a
// drop, IsNodeTaskStateTerminal) without touching runtime, and the call
// returns nil, though the new style has no claim there by design. Erroring
// "target style claim not found for node" would block both the per-node Skip
// button (on /changeover) and the Complete Station rollup.
func TestSwitchNodeToTarget_DropAdvancesWithoutTargetClaim(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedDropScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "drop test")
	testutil.MustNoErr(t, err, "start changeover")

	// Seed the task into a non-terminal state so the test exercises the
	// switch's advancing it: seedDropScenario's claim has no tool-change mark,
	// so the planner stamps line_cleared at plan time; overwrite that to
	// simulate the marked node, where the switch finishes the task.
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get node task")
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskEmptyRequested), "seed task to non-terminal")

	if err := eng.SwitchNodeToTarget(processID, nodeID); err != nil {
		t.Fatalf("switch on drop node: unexpected error %v", err)
	}

	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get node task after switch")
	if task.State != domain.NodeTaskLineCleared {
		t.Errorf("drop switch task state = %q, want line_cleared", task.State)
	}
}

// TestSwitchNodeToTarget_RefusedWhileTheChangeoverIsBeingCancelled: Skip on
// a position of a changeover being cancelled is refused and writes nothing,
// so no position of the line points at the incoming style's claim while the
// cancel waits for its robots.
func TestSwitchNodeToTarget_RefusedWhileTheChangeoverIsBeingCancelled(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedDropScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "skip while cancelling")
	testutil.MustNoErr(t, err, "start changeover")
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get node task")
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskEmptyRequested), "seed task to non-terminal")
	_, err = db.Exec(`UPDATE process_changeovers SET state = ? WHERE id = ?`, domain.ChangeoverCancelling, changeover.ID)
	testutil.MustNoErr(t, err, "the changeover, being cancelled")

	if err := eng.SwitchNodeToTarget(processID, nodeID); err == nil {
		t.Fatal("Skip while the changeover is being cancelled went through, want refused")
	}
	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get node task after the Skip")
	if task.State != domain.NodeTaskEmptyRequested {
		t.Errorf("task state after the refused Skip = %q, want empty_requested as it stood", task.State)
	}
}

// TestHandleNodeOrderFailed_DropNoBinAutoClears pins the auto-clear branch:
// when a drop task's evac fails with Core's code for no bin to take (no_bin,
// no_source_bin), the Edge advances the task to line_cleared with a skip_note
// instead of stamping error (the changeover's intent, the bin off the line, is
// met either way, and an error tile needs the supervisor page). The code
// decides, never the wording: Core's sentence with no code (an older Core's)
// is an error, and so is any other code.
func TestHandleNodeOrderFailed_DropNoBinAutoClears(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		code  protocol.TermCode
		state domain.NodeTaskState
		note  bool
	}{
		{"no_bin", protocol.TermNoBin, domain.NodeTaskLineCleared, true},
		{"no_source_bin", protocol.TermNoSourceBin, domain.NodeTaskLineCleared, true},
		{"no code, as a v0.18.0 Core sends it", "", domain.NodeTaskError, false},
		{"another code", protocol.TermStructural, domain.NodeTaskError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID := seedDropScenarioEvacuate(t, db)
			eng := testEngine(t, db)
			eng.wireEventHandlers()

			changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "drop no_bin test")
			testutil.MustNoErr(t, err, "start changeover")

			task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
			testutil.MustNoErr(t, err, "get node task")
			if task.Situation != "drop" {
				t.Fatalf("expected drop situation, got %s", task.Situation)
			}
			// A tool-change mark on the from-claim → planner lands the
			// task at empty_requested (non-terminal) so cutover waits for the
			// physical pickup. That's the precondition for this regression.
			if task.State != domain.NodeTaskEmptyRequested {
				t.Fatalf("expected empty_requested at plan time (a marked node), got %s", task.State)
			}
			if task.OldMaterialReleaseOrderID == nil {
				t.Fatal("expected evac order on drop task")
			}
			evacOrderID := *task.OldMaterialReleaseOrderID

			// Core's failure of the evac order, in the sentence Core's
			// dispatcher writes with no_bin, with the case's code.
			order, _ := db.GetOrder(evacOrderID)
			eng.Events.Emit(Event{Type: EventOrderFailed, Payload: OrderFailedEvent{
				OrderID: evacOrderID, OrderUUID: order.UUID, OrderType: protocol.OrderTypeComplex,
				Code: string(tc.code), Reason: "complex order " + itoa(evacOrderID) + " has no source pickup",
			}})

			task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
			testutil.MustNoErr(t, err, "get node task after fail")
			if task.State != tc.state {
				t.Errorf("drop task state after a failure coded %q = %q, want %q", tc.code, task.State, tc.state)
			}
			if want := "evac auto-cleared: no bin to remove at " + task.NodeName; tc.note && task.SkipNote != want {
				t.Errorf("auto-clear skip_note = %q, want %q", task.SkipNote, want)
			} else if !tc.note && task.SkipNote != "" {
				t.Errorf("an error tile carries skip_note %q, want none", task.SkipNote)
			}
		})
	}
}

// TestHandleNodeOrderFailed_DropOtherFailureStillErrors guards against
// over-broad auto-skip: a drop task whose evac fails for a reason
// that isn't a bin-claim shape (fleet error, invalid steps, etc.)
// must still land at "error" so the operator sees the alarm. Without
// this guard the auto-skip would silently hide real failures.
func TestHandleNodeOrderFailed_DropOtherFailureStillErrors(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedDropScenarioEvacuate(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, _ := eng.StartProcessChangeover(processID, toStyleID, "test", "drop fleet error test")

	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	evacOrderID := *task.OldMaterialReleaseOrderID
	order, _ := db.GetOrder(evacOrderID)

	emitOrderFailed(eng, evacOrderID, order.UUID, protocol.OrderType("complex"),
		"fleet rejected staged order: vendor timeout")

	task, _ = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.State != domain.NodeTaskError {
		t.Errorf("drop+fleet_error task state = %q, want error (auto-skip must not swallow non-bin failures)", task.State)
	}
}

// TestRetry_ACapacityBlockedDropOrdersItsRemovalAgain: a drop whose removal
// failed for want of room downstream is capacity_blocked, which counts as
// finished for a drop. Retry plans it again as START does: a new removal, the
// task back where START leaves a marked drop, the capacity note cleared.
func TestRetry_ACapacityBlockedDropOrdersItsRemovalAgain(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedDropScenarioEvacuate(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "drop capacity retry")
	testutil.MustNoErr(t, err, "start changeover")
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the drop's task")
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("START made no removal for the drop")
	}
	first := *task.OldMaterialReleaseOrderID
	order, err := db.GetOrder(first)
	testutil.MustNoErr(t, err, "the removal")
	testutil.MustNoErr(t, db.UpdateOrderStatus(first, string(orders.StatusFailed)), "the removal failed")
	emitOrderFailed(eng, first, order.UUID, protocol.OrderTypeComplex, "no available slot in node group SYN-GRP")
	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the drop's task")
	if task.State != domain.NodeTaskCapacityBlocked {
		t.Fatalf("after a removal failed for room the drop is %s, want capacity_blocked", task.State)
	}

	testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, nodeID), "Retry")
	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the drop's task")
	if task.OldMaterialReleaseOrderID == nil || *task.OldMaterialReleaseOrderID == first {
		t.Errorf("Retry made no new removal (task names %v, the failed one is %d)", task.OldMaterialReleaseOrderID, first)
	}
	if task.State != domain.NodeTaskEmptyRequested || task.SkipNote != "" {
		t.Errorf("after Retry the drop is %s with note %q, want empty_requested, as START leaves a marked drop, and no note",
			task.State, task.SkipNote)
	}
}

// seedDropScenarioEvacuate mirrors seedDropScenario but marks the from-claim's
// node for a tool change so the planner lands the drop task at empty_requested (non-terminal) rather than line_cleared.
// This is the precondition for the no_bin auto-clear regression: the
// task must be non-terminal at the moment the order fails.
func seedDropScenarioEvacuate(t *testing.T, db *store.DB) (processID, nodeID, fromStyleID, toStyleID int64) {
	t.Helper()
	processID, err := db.CreateProcess("DROPE-PROC", "drop evac test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "DROPE-NODE", Code: "DE1", Name: "Drop Evac Node", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	fromStyleID, _ = db.CreateStyle("DROPE-FROM", "drop evac from", processID)
	toStyleID, _ = db.CreateStyle("DROPE-TO", "drop evac to", processID)
	db.SetActiveStyle(processID, &fromStyleID)

	fcID, err := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "DROPE-NODE", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-DROP", UOPCapacity: 100, InboundSource: "SRC-DROP",
		OutboundStaging: "OUT-STAGE", OutboundDestination: "DEST-DROP",
		ChangeoverEvacNodes: toolChangeMarks(true, "DROPE-NODE"),
	})
	testutil.MustNoErr(t, err, "upsert from claim")
	db.EnsureProcessNodeRuntime(nodeID)
	db.SetProcessNodeRuntime(nodeID, &fcID, 50)
	return
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
