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

// The restore path advances a node task whose staging order went terminal
// while Edge was down, and re-points the runtime at the incoming style's
// claim. The question these two pin is what happens to the COUNT on the way.
//
// A restart is not a material event. Whatever is standing on the node was
// standing on it a moment ago, and the number beside it was a measurement.

func seedStagingRestoreTask(t *testing.T, db *store.DB) (nodeID, toStyleID, toClaimID int64, task *processes.NodeTask) {
	t.Helper()
	_, nodeID, _, toStyleID, _, toClaimID = seedChangeoverScenario(t, db)

	orderID, err := db.CreateOrder("uuid-restore-staging", orders.TypeRetrieve,
		&nodeID, false, 1, "CO-NODE", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create staging order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusConfirmed)), "terminal staging order")

	task = &processes.NodeTask{
		ID:                  1,
		ProcessNodeID:       nodeID,
		State:               domain.NodeTaskStagingRequested,
		NextMaterialOrderID: &orderID,
	}
	return nodeID, toStyleID, toClaimID, task
}

// TestRestore_BoundCarrierKeepsItsCount: the staging order going terminal is
// exactly the case where the bin was DELIVERED and its count seeded, so this
// arm fires with a real carrier standing on the node. Zeroing it there tells
// the line a full node is starved, and the next PLC tick ships that to Core.
func TestRestore_BoundCarrierKeepsItsCount(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, toStyleID, toClaimID, task := seedStagingRestoreTask(t, db)

	bin := int64(771)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &toClaimID, &bin, 3, 175),
		"bind a carrier with a measured count")

	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})

	if !eng.reconcileNodeTask(task, toStyleID) {
		t.Fatal("reconcileNodeTask did not advance the staging task")
	}

	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.RemainingUOPCached != 175 {
		t.Errorf("remaining = %d, want 175 — a restart is not a material event, and bin %d is "+
			"still standing on the node with 175 parts somebody counted", rt.RemainingUOPCached, bin)
	}
}

// TestRestore_SeedsZeroWhenNoCarrierIsBound is the other half: with no carrier
// on the node, the restore's claim advance writes no count either.
//
// A claim change writes the claim only
// (TestPinH_ClaimAdvanceStatementWritesNoCount); an unbound slot's count is
// zeroed by the departure that unbound it (carrierLeft), not by a claim
// advance. The name is the old door's, where the advance wrote 0.
func TestRestore_SeedsZeroWhenNoCarrierIsBound(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, toStyleID, _, task := seedStagingRestoreTask(t, db)

	rtBefore, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil || rtBefore == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rtBefore.ActiveBinID != nil {
		t.Fatalf("fixture bound a carrier (%d); this test needs an empty node", *rtBefore.ActiveBinID)
	}

	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})

	if !eng.reconcileNodeTask(task, toStyleID) {
		t.Fatal("reconcileNodeTask did not advance the staging task")
	}

	gotRT, err := db.GetProcessNodeRuntime(nodeID)
	rt := testutil.Must(t, gotRT, err, "reload node runtime")
	if rt.RemainingUOPCached != rtBefore.RemainingUOPCached {
		t.Errorf("remaining = %d, want %d unchanged — the claim advance writes the claim, not the count",
			rt.RemainingUOPCached, rtBefore.RemainingUOPCached)
	}
}

// TestRestore_AnEndedStartLegReadsAsStartMeansIt — the Edge was down when the
// new cart's leg START made for a 2-Robot Swap node ended. The restart reads
// the ending as START means it: confirmed, the node is released; failed or
// cancelled, it is in error, for Retry or Skip. It used to read
// every ending as "staged", a state only the hand-walked Evacuate button moved
// on from.
func TestRestore_AnEndedStartLegReadsAsStartMeansIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path []protocol.Status
		want domain.NodeTaskState
		note string // the reason the card and the Changeover page show
	}{
		{[]protocol.Status{orders.StatusSubmitted, orders.StatusAcknowledged, orders.StatusInTransit,
			orders.StatusDelivered, orders.StatusConfirmed}, domain.NodeTaskReleased, ""},
		{[]protocol.Status{orders.StatusSubmitted, orders.StatusFailed}, domain.NodeTaskError, "order failed: while the Edge was down"},
		{[]protocol.Status{orders.StatusSubmitted, orders.StatusCancelled}, domain.NodeTaskError, "order cancelled: while the Edge was down"},
	} {
		ended := tc.path[len(tc.path)-1]
		t.Run(string(ended), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
			eng := testEngine(t, db)
			co, _ := startChangeover(t, eng, db, processID, toStyleID)
			task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
			testutil.MustNoErr(t, err, "the node's task")
			if task.State != domain.NodeTaskStagingRequested || task.NextMaterialOrderID == nil {
				t.Fatalf("START left %s with leg %v, want staging_requested and the new cart's leg", task.State, task.NextMaterialOrderID)
			}
			// The leg ends while nothing handles it: the Edge is down.
			for _, s := range tc.path {
				testutil.MustNoErr(t, db.UpdateOrderStatus(*task.NextMaterialOrderID, string(s)), "leg "+string(s))
			}
			testutil.MustNoErr(t, db.InsertOrderHistory(*task.NextMaterialOrderID, string(orders.StatusSubmitted), string(ended),
				"while the Edge was down"), "the leg's end")
			eng.restoreChangeoverState()
			task, err = db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
			testutil.MustNoErr(t, err, "the node's task")
			if task.State != tc.want {
				t.Errorf("after a restart the node with its new cart's leg %s is %s, want %s", ended, task.State, tc.want)
			}
			if task.SkipNote != tc.note {
				t.Errorf("after a restart the node with its new cart's leg %s says %q, want %q", ended, task.SkipNote, tc.note)
			}
		})
	}
}
