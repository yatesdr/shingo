// An end-to-end scenario for an inventory behavior that the per-module unit
// tests can only cover from one side: a swap-mode produce finalize stamps
// Core's bin manifest via a fire-and-forget ingest and creates NO order row.
// The Edge unit test can see "no local order, manifest envelope queued"; only
// this scenario, with a real Core handler on the other end of the Bus, can
// assert Core applied the stamp and minted nothing.
//
//go:build docker

package scenarios

import (
	"testing"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/dispatch"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"
	coreharness "shingocore/testharness"

	edgeengine "shingoedge/engine"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
)

// TestScenario_SwapFinalizeStampsCoreBinWithoutOrderRow drives a swap-mode
// produce finalize on Edge, pumps the resulting envelopes to a real Core
// handler, and asserts Core stamped the target bin's manifest and remaining
// count from the queued ingest while creating no order row. This closes the
// Core-side gap the Edge-only finalize test cannot reach: that the manifest-
// only ingest is a pure stamp with nothing for a later abort to cancel.
func TestScenario_SwapFinalizeStampsCoreBinWithoutOrderRow(t *testing.T) {
	t.Parallel()
	const stationID = "edge.test"
	const produceNodeName = "PRODUCE-NODE"
	const producedCount = 50

	// ── Core: real handler stack + a bin parked at the produce node ──
	coreDB := coreharness.OpenDB(t)
	sd := coreharness.SetupStandardData(t, coreDB) // provides payload PART-A + a BinType

	produceNode := &corenodes.Node{Name: produceNodeName, Enabled: true}
	testutil.MustNoErr(t, coreDB.CreateNode(produceNode), "create core produce node")
	// A bare bin sits at the produce node — the freshly-filled cart whose
	// manifest the ingest will stamp. No payload yet (Core learns it here).
	coreBin := &corebins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "CORE-PRODUCE-BIN",
		NodeID:    &produceNode.ID,
		Status:    "available",
	}
	testutil.MustNoErr(t, coreDB.CreateBin(coreBin), "create core bin")

	// Main's tables over the bare dispatcher (no engine), routing the ingest
	// alone, with no inbox dedup.
	backend := coreharness.NewTrackingBackend()
	dispatcher := dispatch.NewDispatcher(coreDB, backend, &noopEmitter{}, "core", "shingo.dispatch", nil)
	core := coreharness.NewTables(t, coreDB, dispatcher,
		coreharness.RoutesOnly(protocol.TypeOrderIngest), coreharness.NoInboxDedup())

	// ── Edge: full engine + a swap-mode produce node matching Core's node ──
	edge := edgeharness.NewEdge(t, stationID)
	processID, err := edge.DB.CreateProcess("SCN-PROC", "swap ingest scenario", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: produceNodeName,
		Code:         "SCN1",
		Name:         "Scenario Produce Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create process node")
	styleID, err := edge.DB.CreateStyle("SCN-STYLE", "scenario style", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        produceNodeName,
		Role:                "produce",
		SwapMode:            "sequential", // any swap mode → manifest-only ingest path
		PayloadCode:         sd.Payload.Code,
		UOPCapacity:         100,
		InboundSource:       "EMPTY-STORAGE",
		InboundStaging:      "PRODUCE-IN-STAGING",
		OutboundStaging:     "PRODUCE-OUT-STAGING",
		OutboundDestination: "FILLED-STORAGE",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	if _, err := edge.DB.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntime(nodeID, &claimID, producedCount), "set runtime")

	bus := harness.NewBus(t,
		harness.EdgeSide{EdgeStore: edge.DB, EdgeIngestor: edge.Ingestor},
		harness.CoreSide{CoreStore: coreDB, CoreIngestor: core.Ingestor},
	)

	// Drain any startup envelopes so we pump only what finalize emits.
	drainOutbox(t, edge)

	// ── The call for parts ships nothing: the produce count splits at the
	// operator's RELEASE, in every mode. ──
	res, err := edge.Engine.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	if n := countEdgeIngests(t, edge); n != 0 {
		t.Fatalf("the call for parts queued %d ingest(s), want 0", n)
	}
	// ── RELEASE of the leg that takes the bin away finalizes it. ──
	testutil.MustNoErr(t, edge.DB.UpdateOrderStatus(res.Order.ID, "staged"), "stage the removal")
	testutil.MustNoErr(t, edge.Engine.ReleaseOrderWithLineside(res.Order.ID, edgeengine.ReleaseDisposition{CalledBy: "scenario-operator"}), "RELEASE")
	if n := countEdgeIngests(t, edge); n != 1 {
		t.Fatalf("RELEASE queued %d ingest(s), want 1", n)
	}

	// Edge minted no local ingest order.
	edgeOrders, err := edge.DB.ListOrders()
	testutil.MustNoErr(t, err, "list edge orders")
	for _, o := range edgeOrders {
		if o.OrderType == "ingest" {
			t.Errorf("edge created a local ingest order #%d (phantom should be gone)", o.ID)
		}
	}

	// ── Pump Edge → Core. The complex-order envelope is unrouted on Core
	// (logged and dropped); only the manifest-only ingest is handled. ──
	bus.PumpEdgeOutbox()

	// Core stamped the bin from the queued manifest.
	got, err := coreDB.GetBin(coreBin.ID)
	testutil.MustNoErr(t, err, "get core bin")
	if got.PayloadCode != sd.Payload.Code {
		t.Errorf("core bin PayloadCode = %q, want %q (ingest should stamp it)", got.PayloadCode, sd.Payload.Code)
	}
	if got.UOPRemaining != producedCount {
		t.Errorf("core bin UOPRemaining = %d, want %d (the finalized count)", got.UOPRemaining, producedCount)
	}
	if got.Manifest == nil {
		t.Error("core bin Manifest = nil, want the stamped manifest")
	}

	// Core created NO order row — the manifest-only ingest is a pure stamp,
	// so a later abort has nothing to cancel.
	var orderCount int
	testutil.MustNoErr(t, coreDB.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&orderCount), "count core orders")
	if orderCount != 0 {
		t.Errorf("core order rows = %d, want 0 (manifest-only ingest must not create an order)", orderCount)
	}
}

// countEdgeIngests counts the order.ingest rows waiting in the Edge outbox.
func countEdgeIngests(t *testing.T, edge *edgeharness.Edge) int {
	t.Helper()
	msgs, err := edge.DB.ListPendingOutbox(1000)
	testutil.MustNoErr(t, err, "list edge outbox")
	n := 0
	for _, m := range msgs {
		if m.MsgType == protocol.TypeOrderIngest {
			n++
		}
	}
	return n
}
