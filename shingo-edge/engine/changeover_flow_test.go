package engine

import (
	"reflect"
	"shingo/protocol"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// ---------------------------------------------------------------------------
// Seed helpers for changeover flow tests
// ---------------------------------------------------------------------------

// seedDropScenario creates a process where from-style has a node with full
// outbound config but to-style does NOT claim it — producing SituationDrop.
func seedDropScenario(t *testing.T, db *store.DB) (processID, nodeID, fromStyleID, toStyleID int64) {
	t.Helper()

	processID, err := db.CreateProcess("DROP-PROC", "drop test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "DROP-NODE", Code: "DN1", Name: "Drop Node", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")

	fromStyleID, _ = db.CreateStyle("DROP-FROM", "drop from", processID)
	toStyleID, _ = db.CreateStyle("DROP-TO", "drop to", processID)
	db.SetActiveStyle(processID, &fromStyleID)

	fcID, err := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "DROP-NODE", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-DROP", UOPCapacity: 100, InboundSource: "SRC-DROP",
		OutboundStaging: "OUT-STAGE", OutboundDestination: "DEST-DROP",
	})
	testutil.MustNoErr(t, err, "upsert from claim")
	// To-style has NO claim on DROP-NODE → SituationDrop

	db.EnsureProcessNodeRuntime(nodeID)
	db.SetProcessNodeRuntime(nodeID, &fcID, 50)
	return
}

// seedMultiNodeScenario creates 4 nodes with distinct changeover situations:
// NODE-SWAP (different payload), NODE-UNCHANGED (same payload),
// NODE-DROP (only in from), NODE-ADD (only in to).
func seedMultiNodeScenario(t *testing.T, db *store.DB) (processID int64, nodes map[string]int64, fromStyleID, toStyleID int64) {
	t.Helper()
	nodes = make(map[string]int64)

	processID, _ = db.CreateProcess("MULTI-PROC", "multi node test", "", "", false)
	for i, name := range []string{"NODE-SWAP", "NODE-UNCHANGED", "NODE-DROP", "NODE-ADD"} {
		nid, err := db.CreateProcessNode(processes.NodeInput{
			ProcessID: processID, CoreNodeName: name, Code: string(rune('A' + i)),
			Name: name, Sequence: i + 1, Enabled: true,
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		nodes[name] = nid
	}

	fromStyleID, _ = db.CreateStyle("MULTI-FROM", "from", processID)
	toStyleID, _ = db.CreateStyle("MULTI-TO", "to", processID)
	db.SetActiveStyle(processID, &fromStyleID)

	// From-style claims: SWAP (full staging), UNCHANGED, DROP (full staging)
	swapFC, _ := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "NODE-SWAP", Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "PART-OLD", UOPCapacity: 100, InboundSource: "SRC-OLD", InboundStaging: "IN-STAGE",
		OutboundStaging: "OUT-STAGE", OutboundDestination: "DEST-OLD",
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "NODE-UNCHANGED", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SRC-SAME",
	})
	dropFC, _ := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "NODE-DROP", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-DROP", UOPCapacity: 100, InboundSource: "SRC-DROP",
		OutboundStaging: "OUT-STAGE-DROP", OutboundDestination: "DEST-DROP",
	})

	// To-style claims: SWAP (new payload, full staging), UNCHANGED (same), ADD (new node)
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "NODE-SWAP", Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "PART-NEW", UOPCapacity: 200, InboundSource: "SRC-NEW", InboundStaging: "IN-STAGE",
		OutboundStaging: "OUT-STAGE", OutboundDestination: "DEST-NEW",
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "NODE-UNCHANGED", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SRC-SAME",
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "NODE-ADD", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-ADD", UOPCapacity: 50, InboundSource: "SRC-ADD", InboundStaging: "IN-STAGE-ADD",
	})

	for _, name := range []string{"NODE-SWAP", "NODE-UNCHANGED", "NODE-DROP", "NODE-ADD"} {
		db.EnsureProcessNodeRuntime(nodes[name])
	}
	db.SetProcessNodeRuntime(nodes["NODE-SWAP"], &swapFC, 50)
	db.SetProcessNodeRuntime(nodes["NODE-DROP"], &dropFC, 50)
	return
}

// seedNoChangeScenario creates two styles with identical claims on the same node.
func seedNoChangeScenario(t *testing.T, db *store.DB) (processID, nodeID, fromStyleID, toStyleID int64) {
	t.Helper()

	processID, _ = db.CreateProcess("NOCHANGE-PROC", "no change test", "", "", false)
	nodeID, _ = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "NC-NODE", Code: "NC1", Name: "No Change Node", Sequence: 1, Enabled: true,
	})

	fromStyleID, _ = db.CreateStyle("NC-FROM", "from", processID)
	toStyleID, _ = db.CreateStyle("NC-TO", "to", processID)
	db.SetActiveStyle(processID, &fromStyleID)

	fcID, _ := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "NC-NODE", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SRC",
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "NC-NODE", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SRC",
	})

	db.EnsureProcessNodeRuntime(nodeID)
	db.SetProcessNodeRuntime(nodeID, &fcID, 50)
	return
}

// findTaskByNode is a helper to find a node task by CoreNodeName from a list.
func findTaskByNode(tasks []processes.NodeTask, coreName string) *processes.NodeTask {
	for i := range tasks {
		if tasks[i].NodeName == coreName {
			return &tasks[i]
		}
	}
	return nil
}

// ===========================================================================
// Section 3: Changeover flow gaps
// ===========================================================================

// TestChangeoverFlow_SituationDrop: a default drop (no tool-change mark) has
// its task terminal-from-plan at line_cleared, so cutover doesn't wait on the
// bin's return trip. The order still runs (operator releases with partial
// count at the lineside, robot returns the bin), it just isn't on the critical
// path.
//
// Scar: a plant's cutover stuck in line_cleared because the gate treated a
// drop's intermediate state as non-terminal.
func TestChangeoverFlow_SituationDrop(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID := seedDropScenario(t, db)
	_ = fromStyleID
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "drop test")
	testutil.MustNoErr(t, err, "start changeover")

	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get task")
	if task.Situation != "drop" {
		t.Fatalf("expected situation=drop, got %s", task.Situation)
	}

	// Drop: only Order B (evacuation), no Order A
	if task.NextMaterialOrderID != nil {
		t.Error("expected NO Order A for drop (no new material needed)")
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected Order B (evacuation) for drop")
	}

	// Verify Order B is a complex order (release steps)
	orderB, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
	if orderB.OrderType != orders.TypeComplex {
		t.Errorf("Order B type: expected complex, got %s", orderB.OrderType)
	}
	// Without a tool-change mark on the node, the task is terminal from
	// plan time so cutover doesn't wait.
	if task.State != domain.NodeTaskLineCleared {
		t.Errorf("expected line_cleared at plan time (non-evac drop), got %s", task.State)
	}

	// Complete Order B → task already terminal, wiring_completion skips
	// the redundant state mutation. State stays at line_cleared.
	markOrderTerminal(db, orderB.ID)
	emitOrderCompleted(eng, orderB.ID, orderB.UUID, orderB.OrderType, &nodeID)

	task, _ = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.State != domain.NodeTaskLineCleared {
		t.Errorf("after Order B complete: expected line_cleared (stable), got %s", task.State)
	}
}

// Multi-node changeover — 4 nodes with distinct situations.
func TestChangeoverFlow_MultiNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodes, fromStyleID, toStyleID := seedMultiNodeScenario(t, db)
	_ = fromStyleID
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "multi node")
	testutil.MustNoErr(t, err, "start changeover")

	tasks, err := db.ListChangeoverNodeTasks(changeover.ID)
	testutil.MustNoErr(t, err, "list tasks")

	// Verify situations
	wantSituations := map[string]string{
		"NODE-SWAP":      "swap",
		"NODE-UNCHANGED": "unchanged",
		"NODE-DROP":      "drop",
		"NODE-ADD":       "add",
	}
	for name, want := range wantSituations {
		task := findTaskByNode(tasks, name)
		if task == nil {
			t.Errorf("missing task for %s", name)
			continue
		}
		if task.Situation != want {
			t.Errorf("%s: situation=%q, want %q", name, task.Situation, want)
		}
	}

	// Unchanged should have no orders
	unchanged := findTaskByNode(tasks, "NODE-UNCHANGED")
	if unchanged.NextMaterialOrderID != nil || unchanged.OldMaterialReleaseOrderID != nil {
		t.Error("NODE-UNCHANGED should have no orders")
	}

	// Swap (single robot) has its one order, which parks and collects the new
	// carrier itself: no separate stage order.
	swap := findTaskByNode(tasks, "NODE-SWAP")
	if swap.NextMaterialOrderID != nil || swap.OldMaterialReleaseOrderID == nil {
		t.Error("NODE-SWAP should have the single robot's one order (Phase 3)")
	}

	// Drop should have only Order B
	drop := findTaskByNode(tasks, "NODE-DROP")
	if drop.NextMaterialOrderID != nil {
		t.Error("NODE-DROP should have no Order A")
	}
	if drop.OldMaterialReleaseOrderID == nil {
		t.Error("NODE-DROP should have Order B (evacuation)")
	}

	// Add should have only Order A
	add := findTaskByNode(tasks, "NODE-ADD")
	if add.NextMaterialOrderID == nil {
		t.Error("NODE-ADD should have Order A (staging)")
	}
	if add.OldMaterialReleaseOrderID != nil {
		t.Error("NODE-ADD should have no Order B")
	}

	// Complete swap: Order A → staged, Order B → released
	swapNodeID := nodes["NODE-SWAP"]
	if swap.NextMaterialOrderID != nil {
		orderA, _ := db.GetOrder(*swap.NextMaterialOrderID)
		markOrderTerminal(db, orderA.ID)
		emitOrderCompleted(eng, orderA.ID, orderA.UUID, orderA.OrderType, &swapNodeID)
	}
	if swap.OldMaterialReleaseOrderID != nil {
		orderB, _ := db.GetOrder(*swap.OldMaterialReleaseOrderID)
		markOrderTerminal(db, orderB.ID)
		emitOrderCompleted(eng, orderB.ID, orderB.UUID, orderB.OrderType, &swapNodeID)
	}

	tasks, _ = db.ListChangeoverNodeTasks(changeover.ID)
	swapTask := findTaskByNode(tasks, "NODE-SWAP")
	if swapTask.State != domain.NodeTaskReleased {
		t.Errorf("NODE-SWAP after both orders complete: state=%s, want released", swapTask.State)
	}

	// Switch swap node → verify the changeover stays open (drop/add not done)
	eng.SwitchNodeToTarget(processID, nodes["NODE-SWAP"])
	// Changeover should NOT complete yet (other nodes still pending)
	co, _ := db.GetActiveProcessChangeover(processID)
	if co == nil || co.State == domain.ChangeoverCompleted {
		t.Error("changeover should not complete — drop/add nodes not done")
	}
}

// TestChangeoverFlow_ChangeoverRole was deleted, with
// seedChangeoverRoleScenario, in `refactor(edge,core): UI consistency
// overhaul`: they covered the legacy "changeover" claim role that
// refactor removed. The equivalent evacuate-during-changeover
// behavior is now exercised through claims with
// a tool-change mark and is covered by TestDiffStyleClaims_MultiNode
// and TestDiffStyleClaims_Evacuate in changeover_diff_test.go.

// Double changeover — complete one, start another, verify clean state.
func TestChangeoverFlow_DoubleChangeover(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	_ = fromStyleID
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// First changeover
	changeover, task := startChangeover(t, eng, db, processID, toStyleID)
	orderA, _ := db.GetOrder(*task.NextMaterialOrderID)
	orderB, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)

	// Complete both orders
	markOrderTerminal(db, orderA.ID)
	emitOrderCompleted(eng, orderA.ID, orderA.UUID, orderA.OrderType, &nodeID)
	markOrderTerminal(db, orderB.ID)
	emitOrderCompleted(eng, orderB.ID, orderB.UUID, orderB.OrderType, &nodeID)

	// Switch + cutover
	eng.SwitchNodeToTarget(processID, nodeID)
	eng.CompleteProcessProductionCutover(processID)

	// Verify first changeover completed
	co1, err := db.GetActiveProcessChangeover(processID)
	if err == nil && co1 != nil && co1.State != domain.ChangeoverCompleted {
		t.Fatalf("first changeover not completed: state=%s", co1.State)
	}

	// Create a third style for the second changeover
	styleC, _ := db.CreateStyle("Style-P3-C", "third style", processID)
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleC, CoreNodeName: "P3-NODE", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-C", UOPCapacity: 300, InboundSource: "SRC-C", InboundStaging: "IN-STAGING",
	})

	// Second changeover
	co2, err := eng.StartProcessChangeover(processID, styleC, "test", "second changeover")
	testutil.MustNoErr(t, err, "second changeover")
	if co2.ID == changeover.ID {
		t.Error("second changeover should be a new record, not the same as first")
	}

	// Verify node task for second changeover
	task2, _ := db.GetChangeoverNodeTaskByNode(co2.ID, nodeID)
	if task2.Situation != "swap" {
		t.Errorf("second changeover situation: expected swap, got %s", task2.Situation)
	}
	if task2.State == domain.NodeTaskUnchanged {
		t.Error("second changeover should have active orders, not unchanged")
	}

	// Verify the derived state's source: target pointer set mid-changeover
	// (there is no stored production_state — migration v16 dropped it).
	proc, _ := db.GetProcess(processID)
	if proc.TargetStyleID == nil {
		t.Error("target style pointer should be set while a changeover is active")
	}
}

// Changeover with no claim changes — all unchanged, effective no-op.
func TestChangeoverFlow_NoClaimChanges(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID := seedNoChangeScenario(t, db)
	_ = fromStyleID
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "no changes")
	testutil.MustNoErr(t, err, "start changeover")

	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.Situation != "unchanged" {
		t.Fatalf("expected unchanged, got %s", task.Situation)
	}
	// No orders should be created for unchanged nodes
	if task.NextMaterialOrderID != nil || task.OldMaterialReleaseOrderID != nil {
		t.Error("unchanged node should have no orders")
	}

	// Cutover should still work
	eng.CompleteProcessProductionCutover(processID)

	proc, _ := db.GetProcess(processID)
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != toStyleID {
		t.Error("active style should be set to to-style after cutover")
	}
	if proc.TargetStyleID != nil {
		t.Errorf("target style should be cleared after cutover, got %v", *proc.TargetStyleID)
	}
}

// Cancel mid-release — Order B (swap) is in progress.
func TestChangeoverFlow_CancelMidRelease(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)

	// Complete Order A → staged
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	orderA, _ := db.GetOrder(*task.NextMaterialOrderID)
	markOrderTerminal(db, orderA.ID)
	emitOrderCompleted(eng, orderA.ID, orderA.UUID, orderA.OrderType, &nodeID)

	// Put Order B into in_transit (non-terminal, simulating robot executing)
	orderB, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
	db.UpdateOrderStatus(orderB.ID, string(orders.StatusSubmitted))
	db.UpdateOrderStatus(orderB.ID, string(orders.StatusAcknowledged))
	db.UpdateOrderStatus(orderB.ID, string(orders.StatusInTransit))

	// Cancel while Order B is mid-flight
	testutil.MustNoErr(t, eng.CancelProcessChangeover(processID), "cancel")

	// Verify Order B was aborted
	orderB, _ = db.GetOrder(orderB.ID)
	if !orders.IsTerminal(orderB.Status) {
		t.Errorf("Order B should be terminal after cancel, got %s", orderB.Status)
	}

	// Verify changeover cancelled
	co, _ := db.GetActiveProcessChangeover(processID)
	if co != nil {
		t.Errorf("expected no active changeover after cancel, got state=%s", co.State)
	}

	proc, _ := db.GetProcess(processID)
	if proc.TargetStyleID != nil {
		t.Errorf("target style should be cleared after cancel, got %v", *proc.TargetStyleID)
	}
}

// TestChangeoverFlow_RetryPlansTheNodeAsStartDoes — a 2-Robot Swap node whose
// two legs both failed is in error, and Retry makes the mode's two legs again,
// as START made them (the same steps), linked to the task as siblings: not a
// stage order. While they are live, Retry is refused and names the live order.
// With no changeover open, or one being cancelled, it is refused in plain
// words, not the store's "sql: no rows in result set".
func TestChangeoverFlow_RetryPlansTheNodeAsStartDoes(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	// The door the desktop's error row posts.
	retry := func() error { return eng.ReplanChangeoverNode(processID, nodeID) }
	if err, want := retry(), "no changeover is open on this process, so there is nothing to Retry"; err == nil || err.Error() != want {
		t.Errorf("Retry with no changeover open = %v, want %q", err, want)
	}

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
		t.Fatalf("START made supply %v evac %v, want both legs", task.NextMaterialOrderID, task.OldMaterialReleaseOrderID)
	}
	startLegs := map[string]int64{"supply": *task.NextMaterialOrderID, "evac": *task.OldMaterialReleaseOrderID}
	for _, id := range startLegs {
		o, err := db.GetOrder(id)
		testutil.MustNoErr(t, err, "START's leg")
		testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusSubmitted)), "submitted")
		testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusFailed)), "failed")
		emitOrderFailed(eng, id, o.UUID, o.OrderType, "no robot could take it")
	}
	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	if task.State != domain.NodeTaskError {
		t.Fatalf("after both legs failed the task is %s, want error", task.State)
	}

	testutil.MustNoErr(t, retry(), "Retry")
	task, err = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	retried := map[string]*int64{"supply": task.NextMaterialOrderID, "evac": task.OldMaterialReleaseOrderID}
	for _, leg := range []string{"supply", "evac"} {
		id := retried[leg]
		if id == nil || *id == startLegs[leg] {
			t.Errorf("Retry made no new %s leg (task links %v): want the 2-Robot Swap's two legs", leg, id)
			continue
		}
		got, err := eng.storedStepsOf(*id)
		testutil.MustNoErr(t, err, "Retry's steps")
		want, err := eng.storedStepsOf(startLegs[leg])
		testutil.MustNoErr(t, err, "START's steps")
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Retry's %s leg steps\n  %+v\nwant START's\n  %+v", leg, got, want)
		}
	}
	if s, e := retried["supply"], retried["evac"]; s != nil && e != nil && *s != startLegs["supply"] && *e != startLegs["evac"] {
		o, err := db.GetOrder(*s)
		testutil.MustNoErr(t, err, "Retry's supply")
		if o.SiblingOrderID == nil || *o.SiblingOrderID != *e {
			t.Errorf("Retry's supply %d has sibling %v, want its evac %d", *s, o.SiblingOrderID, *e)
		}
	}
	if task.State != domain.NodeTaskStagingRequested {
		t.Errorf("after Retry the task is %s, want staging_requested, as START leaves it", task.State)
	}

	if task.NextMaterialOrderID != nil {
		live, err := db.GetOrder(*task.NextMaterialOrderID)
		testutil.MustNoErr(t, err, "the live supply")
		err = retry()
		if err == nil || !strings.Contains(err.Error(), live.UUID) {
			t.Errorf("Retry with order %s live = %v, want a refusal naming it", live.UUID, err)
		}
	}

	_, err = db.Exec(`UPDATE process_changeovers SET state = ? WHERE id = ?`, domain.ChangeoverCancelling, changeover.ID)
	testutil.MustNoErr(t, err, "the changeover, being cancelled")
	if err, want := retry(), "the changeover is being cancelled, so there is nothing to Retry"; err == nil || err.Error() != want {
		t.Errorf("Retry while the changeover is being cancelled = %v, want %q", err, want)
	}
}

// TestRetry_NamesEveryReasonItPlansNothing: a position whose orders failed, and
// where START would order nothing now, one row per reason. Retry orders nothing
// and its refusal names that reason; the Skip it points to finishes the position.
func TestRetry_NamesEveryReasonItPlansNothing(t *testing.T) {
	t.Parallel()
	// failed is a changeover whose orders at CO-NODE failed, the row in error.
	failed := func(t *testing.T) (eng *Engine, co *processes.Changeover, nodeID int64) {
		db := testEngineDB(t)
		processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
		eng = testEngine(t, db)
		eng.wireEventHandlers()
		co, _ = startChangeover(t, eng, db, processID, toStyleID)
		return eng, co, nodeID
	}
	for _, c := range []struct {
		name, reason string
		stands       func(t *testing.T) (eng *Engine, co *processes.Changeover, nodeID int64)
		since        func(t *testing.T, eng *Engine, co *processes.Changeover, nodeID int64)
	}{
		{"the new part is there", "it already holds the new style's part", failed,
			func(t *testing.T, eng *Engine, _ *processes.Changeover, nodeID int64) {
				holdPartAt(t, eng, nodeID, "CO-NODE", "PART-NEW")
			}},
		{"an empty the new part may ride is there", "an empty bin the new style can use",
			func(t *testing.T) (*Engine, *processes.Changeover, int64) {
				h := newRelHarness(t)
				h.sequentialAB(protocol.ClaimRoleProduce, true)
				h.emptyOnBack()
				h.countAt(h.partnerID, 5)
				h.coreStagesAt("removal", 0)
				coreFor(t, h.eng).orders = pickNothing
				co := h.startPairOver()
				h.coreEnds("removal")
				return h.eng, co, h.partnerID
			},
			func(t *testing.T, eng *Engine, _ *processes.Changeover, nodeID int64) {
				_, err := eng.db.DB.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=0 WHERE process_node_id=?`, nodeID)
				testutil.MustNoErr(t, err, "its parts are gone")
			}},
		{"both styles want the same there", "neither style changes it", failed,
			func(t *testing.T, eng *Engine, co *processes.Changeover, _ int64) {
				_, err := eng.db.DB.Exec(`UPDATE style_node_claims SET payload_code='PART-OLD' WHERE style_id=?`, co.ToStyleID)
				testutil.MustNoErr(t, err, "the entering style's part, edited")
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, co, nodeID := c.stands(t)
			db := eng.db
			task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
			testutil.MustNoErr(t, err, "the position's task")
			legs := 0
			for _, id := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
				if id == nil {
					continue
				}
				o, err := db.GetOrder(*id)
				testutil.MustNoErr(t, err, "its leg")
				testutil.MustNoErr(t, db.UpdateOrderStatus(o.ID, string(orders.StatusFailed)), "fail it")
				emitOrderFailed(eng, o.ID, o.UUID, o.OrderType, "no robot could take it")
				legs++
			}
			if task, err = db.GetChangeoverNodeTaskByNode(co.ID, nodeID); err != nil || legs == 0 || task.State != domain.NodeTaskError {
				t.Fatalf("fixture: %d legs failed and the position reads %s (%v), want it in error", legs, taskReads(task), err)
			}
			c.since(t, eng, co, nodeID)

			var made int
			count := `SELECT COUNT(*) FROM orders`
			testutil.MustNoErr(t, db.DB.QueryRow(count).Scan(&made), "the orders before")
			err = eng.ReplanChangeoverNode(co.ProcessID, nodeID)
			if err == nil || !strings.Contains(err.Error(), c.reason) || !strings.HasSuffix(err.Error(), "Skip it") {
				t.Errorf("Retry = %v; want it to say %q and to Skip it", err, c.reason)
			}
			var after int
			testutil.MustNoErr(t, db.DB.QueryRow(count).Scan(&after), "the orders after")
			if after != made {
				t.Errorf("Retry made %d orders, want none", after-made)
			}
			testutil.MustNoErr(t, eng.SwitchNodeToTarget(co.ProcessID, nodeID), "Skip")
			if task, err = db.GetChangeoverNodeTaskByNode(co.ID, nodeID); err != nil || !isNodeTaskTerminal(task) {
				t.Errorf("after Skip the position reads %s (%v), want it finished", taskReads(task), err)
			}
		})
	}
}

// TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder — rule 13:
// START cannot plan a drop whose row lost its outbound destination after it
// was saved, so it places no order and opens no changeover, and its refusal
// names the position, the style and the field. Once the row is fixed, START
// plans the drop.
func TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID := seedDropScenario(t, db)
	outbound := func(v string) {
		t.Helper()
		_, err := db.DB.Exec(`UPDATE style_node_claims SET outbound_destination=? WHERE style_id=? AND core_node_name='DROP-NODE'`,
			v, fromStyleID)
		testutil.MustNoErr(t, err, "the drop's outbound destination")
	}
	outbound("")
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	_, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
	if err == nil {
		t.Fatal("START planned a drop with no outbound destination; want a refusal")
	}
	for _, want := range []string{"DROP-NODE", "DROP-FROM", "Outbound destination"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("START's refusal %q does not name %q (the position, the style and the field)", err, want)
		}
	}
	if co, cerr := db.GetActiveProcessChangeover(processID); cerr == nil {
		t.Errorf("a refused START opened changeover %d", co.ID)
	}
	live, lerr := db.ListActiveOrders()
	testutil.MustNoErr(t, lerr, "the orders")
	if len(live) != 0 {
		t.Errorf("a refused START placed %d orders, want none", len(live))
	}

	outbound("DEST-DROP")
	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	if task.SkipNote != "" || task.OldMaterialReleaseOrderID == nil {
		t.Errorf("START with the row fixed: reason %q, evac %v; want no reason and the drop's evac", task.SkipNote, task.OldMaterialReleaseOrderID)
	}
}

// Order B fails — swap/evacuate order fails, node goes to error, for Retry or
// Skip (TestChangeoverFlow_RetryPlansTheNodeAsStartDoes is the Retry).
func TestChangeoverFlow_OrderBFails(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)

	// The single robot's one order (park on staging, then swap) fails.
	orderB, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
	db.UpdateOrderStatus(orderB.ID, string(orders.StatusSubmitted))
	db.UpdateOrderStatus(orderB.ID, string(orders.StatusFailed))
	emitOrderFailed(eng, orderB.ID, orderB.UUID, orderB.OrderType, "swap failed")

	task, _ = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.State != domain.NodeTaskError {
		t.Fatalf("expected error after Order B failure, got %s", task.State)
	}
}

// Partial completion — 3 nodes, 2 complete, 1 errors. Cutover blocked.
func TestChangeoverFlow_PartialCompletion(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)

	processID, _ := db.CreateProcess("PARTIAL-PROC", "partial test", "", "", false)
	fromStyleID, _ := db.CreateStyle("PART-FROM", "from", processID)
	toStyleID, _ := db.CreateStyle("PART-TO", "to", processID)
	db.SetActiveStyle(processID, &fromStyleID)

	var nodeIDs [3]int64
	for i, suffix := range []string{"A", "B", "C"} {
		name := "PNODE-" + suffix
		nodeIDs[i], _ = db.CreateProcessNode(processes.NodeInput{
			ProcessID: processID, CoreNodeName: name, Code: suffix, Name: name, Sequence: i + 1, Enabled: true,
		})
		fcID, _ := upsertClaimRetiredMode(db, processes.NodeClaimInput{
			StyleID: fromStyleID, CoreNodeName: name, Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "OLD-" + suffix, UOPCapacity: 100, InboundSource: "SRC-OLD", InboundStaging: "IN-" + suffix,
			OutboundStaging: "OUT-" + suffix, OutboundDestination: "DEST-" + suffix,
		})
		upsertClaimRetiredMode(db, processes.NodeClaimInput{
			StyleID: toStyleID, CoreNodeName: name, Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "NEW-" + suffix, UOPCapacity: 200, InboundSource: "SRC-NEW", InboundStaging: "IN-" + suffix,
			OutboundStaging: "OUT-" + suffix, OutboundDestination: "DEST-NEW-" + suffix,
		})
		db.EnsureProcessNodeRuntime(nodeIDs[i])
		db.SetProcessNodeRuntime(nodeIDs[i], &fcID, 50)
	}

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "partial")
	testutil.MustNoErr(t, err, "start changeover")

	tasks, _ := db.ListChangeoverNodeTasks(changeover.ID)
	if len(tasks) != 3 {
		t.Fatalf("expected 3 node tasks, got %d", len(tasks))
	}

	// Complete nodes A and B fully (Order A + Order B for each)
	for i := 0; i < 2; i++ {
		task := findTaskByNode(tasks, "PNODE-"+string(rune('A'+i)))
		if task == nil {
			continue
		}
		if task.NextMaterialOrderID != nil {
			oa, _ := db.GetOrder(*task.NextMaterialOrderID)
			markOrderTerminal(db, oa.ID)
			emitOrderCompleted(eng, oa.ID, oa.UUID, oa.OrderType, &nodeIDs[i])
		}
		if task.OldMaterialReleaseOrderID != nil {
			ob, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
			markOrderTerminal(db, ob.ID)
			emitOrderCompleted(eng, ob.ID, ob.UUID, ob.OrderType, &nodeIDs[i])
		}
		eng.SwitchNodeToTarget(processID, nodeIDs[i])
	}

	// Fail node C
	taskC := findTaskByNode(tasks, "PNODE-C")
	obC, _ := db.GetOrder(*taskC.OldMaterialReleaseOrderID)
	db.UpdateOrderStatus(obC.ID, string(orders.StatusSubmitted))
	db.UpdateOrderStatus(obC.ID, string(orders.StatusFailed))
	emitOrderFailed(eng, obC.ID, obC.UUID, obC.OrderType, "C failed")

	// SwitchNodeToTarget only pokes the CATID monitor; nothing completes the
	// changeover until the door runs (CompleteProcessProductionCutover, the
	// monitor's fire, the admin switch). Node C's error is a blocker the gate
	// would name.
	co, _ := db.GetActiveProcessChangeover(processID)
	if co == nil {
		t.Error("expected changeover to still be active — cutover not yet called")
	}
	if co != nil && co.State == domain.ChangeoverCompleted {
		t.Error("changeover should not auto-complete while node C is in error")
	}
}

// Cutover completion — verify all state transitions.
func TestChangeoverFlow_CutoverCompletion(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID := seedPhase3SwapScenario(t, db)
	_ = fromStyleID
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)

	// Complete the single robot's one order (park, swap, collect, deliver).
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.NextMaterialOrderID != nil || task.OldMaterialReleaseOrderID == nil {
		t.Fatalf("task links next=%v old=%v, want only the one order", task.NextMaterialOrderID, task.OldMaterialReleaseOrderID)
	}
	orderB, err := db.GetOrder(*task.OldMaterialReleaseOrderID)
	testutil.MustNoErr(t, err, "the order")
	markOrderTerminal(db, orderB.ID)
	emitOrderCompleted(eng, orderB.ID, orderB.UUID, orderB.OrderType, &nodeID)

	// Verify node is released
	task, _ = db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.State != domain.NodeTaskReleased {
		t.Fatalf("expected released, got %s", task.State)
	}

	// Switch node to target — it pokes the monitor, and the changeover stays
	// active until the cutover.
	eng.SwitchNodeToTarget(processID, nodeID)

	// Now call cutover — this sets ActiveStyleID, clears TargetStyleID,
	// transitions production state, and marks changeover completed.
	eng.CompleteProcessProductionCutover(processID)

	// Verify changeover is completed
	co, _ := db.GetActiveProcessChangeover(processID)
	if co != nil {
		t.Fatalf("expected changeover completed after cutover, got state=%s", co.State)
	}

	// Verify all state transitions
	proc, _ := db.GetProcess(processID)
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != toStyleID {
		t.Error("active style should be to-style")
	}
	if proc.TargetStyleID != nil {
		t.Error("target style should be nil after cutover")
	}

	// Verify runtime switched to new claim. RemainingUOPCached is no
	// longer asserted at confirm — the cache contract moved to delivered
	// (handleNodeOrderDelivered) plus operator release-click. New
	// behavior coverage lives in the runtime-binding regression suite.
	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	toClaim, _ := db.GetStyleNodeClaimByNode(toStyleID, "P3-NODE")
	if runtime.ActiveClaimID == nil || *runtime.ActiveClaimID != toClaim.ID {
		t.Error("runtime active claim should be to-claim")
	}
}

// ===========================================================================
// Section 4: Keep-staged edge cases
// ===========================================================================
