package engine

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/engine/changeover"
)

// TestChangeoverApplier_RepointsRuntimeAtNewLegs: the changeover applier
// repoints the node's runtime slots at the legs it creates, so
// ComputeSwapReady (which resolves the evac from StagedOrderID) answers from
// this cycle's pair. ResolveSwapPair reaches its task fallback only when both
// pointers are nil, so a stale pair shadows the correct one; the slots are
// pre-poisoned with a finished pair, the normal state between changeovers,
// since clean nil pointers would let the fallback pass for the wrong reason.
//
// Scar: at Springfield a changeover created and linked its two legs, but the
// node's runtime row still named the previous cycle's pair; ComputeSwapReady
// read the old evac and returned false, and the operator watched both legs sit
// staged with no RELEASE button until the Edge admin UI recovered them.
func TestChangeoverApplier_RepointsRuntimeAtNewLegs(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Stand in for the previous cycle: slots occupied by a pair that has
	// already finished.
	stalePrevSupply, stalePrevEvac := int64(90001), int64(90002)
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &stalePrevSupply, &stalePrevEvac), "seed stale runtime pointers")

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", "runtime repoint"); err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	co, err := db.GetActiveProcessChangeover(processID)
	if err != nil || co == nil {
		t.Fatalf("get active changeover: %v", err)
	}
	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "list node tasks")
	if len(tasks) != 1 {
		t.Fatalf("node tasks = %d, want 1", len(tasks))
	}
	task := tasks[0]
	if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
		t.Fatalf("swap task should carry both legs: supply=%v evac=%v",
			task.NextMaterialOrderID, task.OldMaterialReleaseOrderID)
	}

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveOrderID == nil || rt.StagedOrderID == nil {
		t.Fatalf("runtime slots left empty: active=%v staged=%v", rt.ActiveOrderID, rt.StagedOrderID)
	}
	// active = supply, staged = evac — the positional mapping ResolveSwapPair
	// and the operator-initiated pair-creation sites share.
	if *rt.ActiveOrderID != *task.NextMaterialOrderID {
		t.Errorf("active_order_id = %d, want the new supply leg %d (stale value was %d)",
			*rt.ActiveOrderID, *task.NextMaterialOrderID, stalePrevSupply)
	}
	if *rt.StagedOrderID != *task.OldMaterialReleaseOrderID {
		t.Errorf("staged_order_id = %d, want the new evac leg %d (stale value was %d)",
			*rt.StagedOrderID, *task.OldMaterialReleaseOrderID, stalePrevEvac)
	}
}

// TestChangeoverApplier_LinksTheTwoRobotPairBothWays: at the first START a
// 2-Robot Swap's two legs are linked by SiblingOrderID both ways, the pointer
// isSupplyLeg and the supply bin guard read to tell the supply from the evac.
//
// Scar: the changeover applier once created a two-robot swap's legs without
// the sibling link, so the supply bin guard could not tell the supply; at a
// plant a per-order release wiped a changeover supply's full count.
func TestChangeoverApplier_LinksTheTwoRobotPairBothWays(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "pair link")
	testutil.MustNoErr(t, err, "start changeover")
	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "list node tasks")
	if len(tasks) != 1 || tasks[0].NextMaterialOrderID == nil || tasks[0].OldMaterialReleaseOrderID == nil {
		t.Fatalf("want one swap task carrying both legs, got %+v", tasks)
	}
	supply, evac := *tasks[0].NextMaterialOrderID, *tasks[0].OldMaterialReleaseOrderID
	for _, half := range [][2]int64{{supply, evac}, {evac, supply}} {
		o, err := db.GetOrder(half[0])
		testutil.MustNoErr(t, err, "read leg")
		if o.SiblingOrderID == nil || *o.SiblingOrderID != half[1] {
			t.Errorf("leg %d names sibling %v, want %d: the changeover's pair must be linked both ways",
				half[0], o.SiblingOrderID, half[1])
		}
	}
}

// TestLogChangeoverAction_EveryPlannedShapeSaysWhatItCreated: the apply-time
// log line names the node for every tag the planner stamps, the tool
// change's two included, and for a tag it has never heard of (the
// default arm): no shape is applied silently.
func TestLogChangeoverAction_EveryPlannedShapeSaysWhatItCreated(t *testing.T) {
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(prev); log.SetFlags(flags) }()
	id := int64(7)
	for _, tag := range []string{"swap", "swap_sequential", "evacuate_staged_position", "carryover_outbound_staging",
		"drop", "add", "a-shape-not-yet-named"} {
		buf.Reset()
		logChangeoverAction(changeover.NodeAction{NodeName: "NODE-" + tag, LogTag: tag}, &id, &id)
		if !strings.Contains(buf.String(), "NODE-"+tag) {
			t.Errorf("%s: logged %q, want a line naming the node", tag, buf.String())
		}
	}
}
