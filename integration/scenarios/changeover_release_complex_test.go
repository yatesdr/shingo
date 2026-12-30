// A release during an open changeover, of an order no changeover_node_task
// links (one on a node the changeover leaves unchanged), fires as it would with
// no changeover open: no changeover gate, no chained auto-release at its
// pickup, no auto-cutover side effect. TestHandleBinPickedUp_NoOpForNonChangeoverOrder
// holds the pickup arm in the engine; this carries it through the Edge's wire
// encoding, ingestor and outbox.
//
//go:build docker

package scenarios

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingoedge/orders"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"

	edgeengine "shingoedge/engine"
)

// TestScenario_ReleaseIsChangeoverIndependent releases a staged retrieve on
// the node the changeover leaves unchanged, mid-changeover: exactly one
// OrderRelease, for that order, reaches the outbox, and a BinPickedUp for it
// then releases nothing more, as no changeover_node_task names it the evac.
func TestScenario_ReleaseIsChangeoverIndependent(t *testing.T) {
	t.Parallel()
	const stationID = "edge.test"
	edge := edgeharness.NewEdge(t, stationID)

	// ── Seed: process with TWO nodes. Changeover affects node A.
	// Node B's claim is identical across both styles → "unchanged" task,
	// no changeover-driven orders on node B. We then create an
	// independent retrieve order on node B and exercise its release.
	processID, err := edge.DB.CreateProcess("INDEP-PROC", "release independence", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeA, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "NODE-A", Code: "NA",
		Name: "Node A", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node A")
	nodeB, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "NODE-B", Code: "NB",
		Name: "Node B", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node B")
	fromStyleID, _ := edge.DB.CreateStyle("From", "from", processID)
	toStyleID, _ := edge.DB.CreateStyle("To", "to", processID)
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &fromStyleID), "set active style")
	// Node A: from-claim and to-claim differ → the changeover creates swap orders.
	if _, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "NODE-A",
		Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "OLD-A", UOPCapacity: 100,
		InboundSource: "SRC-OLD-A", InboundStaging: "IN-STG-A", OutboundStaging: "OUT-STG-A",
		OutboundDestination: "DST-OLD-A",
	}); err != nil {
		t.Fatalf("upsert from claim A: %v", err)
	}
	if _, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "NODE-A",
		Role: "consume", SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "NEW-A", UOPCapacity: 200,
		InboundSource: "SRC-NEW-A", InboundStaging: "IN-STG-A", OutboundStaging: "OUT-STG-A",
		OutboundDestination: "DST-NEW-A",
	}); err != nil {
		t.Fatalf("upsert to claim A: %v", err)
	}
	// Node B: same payload across both styles → changeover task lands as "unchanged".
	for _, sid := range []int64{fromStyleID, toStyleID} {
		if _, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "NODE-B",
			Role: "consume", SwapMode: "simple",
			PayloadCode: "STABLE-B", UOPCapacity: 100,
			InboundSource: "SRC-B",
		}); err != nil {
			t.Fatalf("upsert claim B for style %d: %v", sid, err)
		}
	}
	// Runtimes: node A active on from-claim with UOP=50; node B active on its from-claim too.
	for _, nid := range []int64{nodeA, nodeB} {
		if _, err := edge.DB.EnsureProcessNodeRuntime(nid); err != nil {
			t.Fatalf("ensure runtime %d: %v", nid, err)
		}
	}
	claimA, _ := edge.DB.GetStyleNodeClaimByNode(fromStyleID, "NODE-A")
	claimB, _ := edge.DB.GetStyleNodeClaimByNode(fromStyleID, "NODE-B")
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntime(nodeA, &claimA.ID, 50), "runtime A")
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntime(nodeB, &claimB.ID, 80), "runtime B")

	// ── Pre-changeover: independent retrieve order on node B. ──
	// Represents a normal production order in flight when the operator
	// initiates the changeover. Forced to staged so the release path
	// fires (Manager.ReleaseOrder pre-dispatch guard otherwise).
	indepOrder, err := edge.Engine.OrderManager().CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeB,
		Delivery: "NODE-B", Source: "SRC-B", Payload: "STABLE-B", Quantity: 1, Origin: orders.NoDemand()})
	testutil.MustNoErr(t, err, "create independent order")
	testutil.MustNoErr(t, edge.DB.UpdateOrderStatus(indepOrder.ID, string(orders.StatusStaged)), "force independent staged")

	// ── Start the changeover. Affects node A only; node B task is "unchanged". ──
	changeover, err := startedThroughCore(answeringCore(t, edge), edge, processID, toStyleID, "release independence")
	testutil.MustNoErr(t, err, "start changeover")
	taskB, err := edge.DB.GetChangeoverNodeTaskByNode(changeover.ID, nodeB)
	testutil.MustNoErr(t, err, "get task B")
	if taskB.Situation != "unchanged" {
		t.Fatalf("expected task B situation=unchanged, got %q (test premise)", taskB.Situation)
	}

	drainOutbox(t, edge)

	// ── Release the independent order. Mid-changeover. ──
	testutil.MustNoErr(t, edge.Engine.ReleaseOrderWithLineside(indepOrder.ID, edgeengine.ReleaseDisposition{
		CalledBy: "indep-release-test",
	}), "release independent order during changeover")

	releases := pendingReleases(t, edge)
	if len(releases) != 1 {
		t.Fatalf("after release: got %d envelopes, want 1 (the independent order, no chained auto-release)", len(releases))
	}
	if releases[0].OrderUUID != indepOrder.UUID {
		t.Errorf("released wrong order: got %s, want independent %s", releases[0].OrderUUID, indepOrder.UUID)
	}

	// ── BinPickedUp arrives for the independent order. No sibling chain. ──
	bpEnv, err := protocol.NewDataEnvelope(
		protocol.SubjectBinPickedUp,
		protocol.Address{Role: protocol.RoleCore},
		protocol.Address{Role: protocol.RoleEdge, Station: stationID},
		&protocol.BinPickedUp{
			OrderUUID: indepOrder.UUID, BinID: 7777, Location: "NODE-B",
			PickedUpAt: time.Now().UTC(),
		},
	)
	testutil.MustNoErr(t, err, "build BinPickedUp envelope")
	encoded, _ := bpEnv.Encode()
	edge.Ingestor.HandleRaw(encoded)

	releases = pendingReleases(t, edge)
	if len(releases) != 0 {
		t.Errorf("BinPickedUp on independent order produced %d auto-releases, want 0 (the order has no changeover_node_task evac linkage)", len(releases))
	}
}
