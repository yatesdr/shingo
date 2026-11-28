package engine

import (
	"database/sql"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
)

// TestWiring_IngestCompletion_ResetsProduceUOP was deleted in
// `refactor(ingest): make produce ingest manifest-only and atomic`: a produce
// finalize mints no local ingest order now, so no ingest completion reaches a
// produce node (TestProduceSwap_FinalizeSendsIngestNoLocalOrder).
//
// TestWiring_RetrieveCompletion_ProduceResetsToZero verifies that when a
// retrieve/complex order completes for a produce node, UOP resets to 0
// (not to capacity, which is the consume-node behavior).
func TestWiring_RetrieveCompletion_ProduceResetsToZero(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedProduceNode(t, db, "")
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Create a retrieve order (empty bin delivery to produce node)
	orderID, err := db.CreateOrder("uuid-retrieve-prod", orders.TypeRetrieve,
		&nodeID, false, 1, "PRODUCE-NODE", "", "", protocol.Height{}, false, "", "", "")
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	db.UpdateOrderStatus(orderID, string(orders.StatusConfirmed))
	deliveredBin := int64(43)
	db.UpdateOrderBinID(orderID, &deliveredBin)
	db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)
	db.SetProcessNodeRuntime(nodeID, &claimID, 0)

	emitOrderCompleted(eng, orderID, "uuid-retrieve-prod", orders.TypeRetrieve, &nodeID)

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	// Delivered handler fires; produce-role fallback is 0.
	if runtime.RemainingUOPCached != 0 {
		t.Errorf("RemainingUOP = %d, want 0 (produce node, delivered fallback)", runtime.RemainingUOPCached)
	}
}

// consumeNodeConfig holds the configurable parameters for seedConsumeNode.
type consumeNodeConfig struct {
	Prefix      string // unique prefix for names (e.g. "CONSUME", "DELTA-CON")
	PayloadCode string
	UOPCapacity int
	InitialUOP  int
}

// seedConsumeNode creates a consume-role process, node, style, claim, and runtime.
// Returns processID, nodeID, styleID, claimID.
func seedConsumeNode(t *testing.T, db *store.DB, cfg consumeNodeConfig) (processID, nodeID, styleID, claimID int64) {
	t.Helper()
	prefix := cfg.Prefix
	if prefix == "" {
		prefix = "CONSUME"
	}

	processID, err := db.CreateProcess(prefix+"-PROC", prefix+" test", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: prefix + "-NODE",
		Code:         prefix[:3],
		Name:         prefix + " Node",
		Sequence:     1,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	styleID, err = db.CreateStyle(prefix+"-STYLE", prefix+" style", processID)
	if err != nil {
		t.Fatalf("create style: %v", err)
	}
	db.SetActiveStyle(processID, &styleID)

	claimID, err = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:      styleID,
		CoreNodeName: prefix + "-NODE",
		Role:         "consume",
		SwapMode:     "simple",
		PayloadCode:  cfg.PayloadCode,
		UOPCapacity:  cfg.UOPCapacity,
	})
	if err != nil {
		t.Fatalf("upsert claim: %v", err)
	}

	db.EnsureProcessNodeRuntime(nodeID)
	// Default seed: a bin is "physically at the slot" (active_bin_id set)
	// so PLC tick tests emit deltas via binAtNode and decrement the cache
	// without each test having to set active_bin_id explicitly.
	// Delivery-completion tests that exercise the bin-pointer turnover path
	// overwrite via SetProcessNodeRuntimeForDeliveredBin; gap tests clear
	// the pointer via SetProcessNodeActiveBinID.
	defaultBin := int64(1)
	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &defaultBin, cfg.InitialUOP)
	return processID, nodeID, styleID, claimID
}

// TestWiring_RetrieveCompletion_ConsumeResetsToCapacity verifies that when a
// retrieve/complex order completes for a consume node, UOP resets to the
// claim's UOPCapacity (full bin received).
func TestWiring_RetrieveCompletion_ConsumeResetsToCapacity(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "CONSUME", PayloadCode: "PART-X", UOPCapacity: 200, InitialUOP: 10,
	})

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Create a retrieve order (full bin delivery to consume node)
	orderID, err := db.CreateOrder("uuid-retrieve-con", orders.TypeRetrieve,
		&nodeID, false, 1, "CONSUME-NODE", "", "", protocol.Height{}, false, "", "", "")
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	db.UpdateOrderStatus(orderID, string(orders.StatusConfirmed))
	deliveredBin := int64(42)
	db.UpdateOrderBinID(orderID, &deliveredBin)
	db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)

	emitOrderCompletedWithBinUOP(eng, orderID, "uuid-retrieve-con", orders.TypeRetrieve, &nodeID, 200)

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	// New contract: cache flips at delivered, not at confirm. The helper fires
	// the delivered event first, which invokes handleNodeOrderDelivered. The
	// envelope carries the bin's count and that is what gets seated.
	if runtime.RemainingUOPCached != 200 {
		t.Errorf("RemainingUOP = %d, want 200 (the count Core stamped on the delivery envelope)", runtime.RemainingUOPCached)
	}
	_ = processID
}

// (Item 8 deleted TestWiring_RetrieveCompletion_ConsumePartialBin_ResetsToBinUOP
// on the grounds that runtime reset to claim.UOPCapacity unconditionally and
// "the reconciler heals to Core's authoritative value within ~60s". That
// reconciler no longer exists — demand_reconciler closes episodes and never
// writes the count back — so the unconditional capacity reset spent years with
// no healer behind it. The count now comes from Core on the delivery envelope,
// which is what the deleted test was reaching for.)

// TestWiring_CounterDelta_ProduceIncrementsUOP verifies that counter delta
// events increment UOP for produce nodes (counting UP toward capacity).
func TestWiring_CounterDelta_ProduceIncrementsUOP(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, claimID := seedProduceNode(t, db, "")

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Bin physically present at the slot so the produce tick is applied.
	bin := int64(7)
	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 10)

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     5,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 15 {
		t.Errorf("RemainingUOP = %d, want 15 (10 + 5 delta)", runtime.RemainingUOPCached)
	}
}

// TestWiring_CounterDelta_ConsumeDecrementsUOP verifies that counter delta
// events decrement UOP for consume nodes (counting DOWN from capacity).
func TestWiring_CounterDelta_ConsumeDecrementsUOP(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "DELTA-CON", PayloadCode: "PART-Y", UOPCapacity: 100, InitialUOP: 80,
	})

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     3,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 77 {
		t.Errorf("RemainingUOP = %d, want 77 (80 - 3 delta)", runtime.RemainingUOPCached)
	}
}

// TestWiring_CounterDelta_ConsumeAllowsNegative inverts
// TestWiring_CounterDelta_ConsumeFloorsAtZero, which it replaced in `feat:
// UOP bin-as-truth refactor`: that test pinned that consume node UOP never
// went negative when delta exceeded remaining.
// Item 5.6 changed the contract: consume ticks past the runtime's
// remaining count drive into negative territory rather than flooring
// at zero. Real bins overpack — operator runs an extra cycle before
// noticing — and the cache must mirror that signed reality so it
// stays in lockstep with Core (which never clamped). The pre-Item-5.6
// "floors at zero" behavior caused permanent reconciler ping-pong
// against any negative-Core scope.
func TestWiring_CounterDelta_ConsumeAllowsNegative(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "NEG", PayloadCode: "PART-Z", UOPCapacity: 50, InitialUOP: 2,
	})

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     10, // way more than remaining
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != -8 {
		t.Errorf("RemainingUOP = %d, want -8 (2 - 10; signed semantic, no clamp)",
			runtime.RemainingUOPCached)
	}
}

// TestWiring_MoveCompletion_ManualSwap verifies that when a move order completes
// for a manual_swap node, runtime resets UOP to 0 and clears order tracking.
func TestWiring_MoveCompletion_ManualSwap(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)

	processID, err := db.CreateProcess("BL-PROC", "manual swap test", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "BL-NODE",
		Code:         "BL1",
		Name:         "Bin Swap Loader",
		Sequence:     1,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	styleID, err := db.CreateStyle("BL-STYLE", "manual swap style", processID)
	if err != nil {
		t.Fatalf("create style: %v", err)
	}
	db.SetActiveStyle(processID, &styleID)

	claimID, err := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "BL-NODE",
		Role:                "produce",
		SwapMode:            "manual_swap",
		PayloadCode:         "PART-BL",
		UOPCapacity:         100,
		OutboundDestination: "STORAGE-NODE",
	})
	if err != nil {
		t.Fatalf("upsert claim: %v", err)
	}

	db.EnsureProcessNodeRuntime(nodeID)
	db.SetProcessNodeRuntime(nodeID, &claimID, 75)

	// Create a move order
	orderID, err := db.CreateOrder("uuid-move-bl", orders.TypeMove,
		&nodeID, false, 1, "DEST-NODE", "", "BL-NODE", protocol.Height{}, false, "", "", "")
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	db.UpdateOrderStatus(orderID, string(orders.StatusConfirmed))
	db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	emitOrderCompleted(eng, orderID, "uuid-move-bl", orders.TypeMove, &nodeID)

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	// Cache binding no longer asserted at confirm under the new contract.
	// After the side-cycle refactor (commit 4f9212b + tryAutoRequest
	// removal), applyManualSwap clears ActiveOrderID without
	// queueing a follow-up threshold request. New empties are driven by
	// line REQUESTs through the loader replenishment path, not by
	// completion-time auto-requests at the loader.
	if runtime.ActiveOrderID != nil {
		t.Errorf("ActiveOrderID = %d after manual_swap move completion; expected nil (no more threshold auto-request)", *runtime.ActiveOrderID)
	}
}

// TestHandlePayloadCatalog_PruneDeletedEntries verifies that when edge receives a
// payload catalog from core, entries that no longer exist in core's response
// are pruned from the local catalog. This prevents stale deleted payloads from
// appearing in edge's UI after a sync.
func TestHandlePayloadCatalog_PruneDeletedEntries(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)

	// Seed local catalog with two entries as if they were previously synced from core
	if err := db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 1, Name: "PART-A", Code: "PART-A", Description: "Part A", UOPCapacity: 100,
	}); err != nil {
		t.Fatalf("seed PART-A: %v", err)
	}
	if err := db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 2, Name: "PART-B", Code: "PART-B", Description: "Part B", UOPCapacity: 50,
	}); err != nil {
		t.Fatalf("seed PART-B: %v", err)
	}

	// Simulate core responding with only PART-A (PART-B was deleted in core)
	if err := db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 1, Name: "PART-A", Code: "PART-A", Description: "Part A", UOPCapacity: 100,
	}); err != nil {
		t.Fatalf("upsert active PART-A: %v", err)
	}

	// Prune entries not in core's active set
	activeIDs := []int64{1}
	testutil.MustNoErr(t, db.DeleteStalePayloadCatalogEntries(activeIDs), "prune stale entries")

	// Verify PART-A still exists
	entryA, err := db.GetPayloadCatalogByCode("PART-A")
	if err != nil {
		t.Fatalf("PART-A should still exist: %v", err)
	}
	if entryA.Code != "PART-A" {
		t.Errorf("PART-A code = %q, want PART-A", entryA.Code)
	}

	// Verify PART-B was pruned (deleted in core, should be removed locally)
	entryB, err := db.GetPayloadCatalogByCode("PART-B")
	if entryB == nil && err == sql.ErrNoRows {
		// good - entry was pruned
	} else if entryB != nil {
		t.Errorf("PART-B should have been pruned from local catalog after core sync (core deleted it)")
	}

	// Verify only one entry remains
	entries, _ := db.ListPayloadCatalog()
	if len(entries) != 1 {
		t.Errorf("catalog entries = %d, want 1 (only PART-A)", len(entries))
	}
}

// ---------------------------------------------------------------------------
// A/B cycling helpers + tests
// ---------------------------------------------------------------------------

// seedABPair creates a process with two consume nodes (A and B) paired via
// PairedCoreNode. Returns processID, nodeAID, nodeBID, styleID, claimAID, claimBID.
func seedABPair(t *testing.T, db *store.DB) (processID, nodeAID, nodeBID, styleID, claimAID, claimBID int64) {
	t.Helper()

	processID, err := db.CreateProcess("AB-PROC", "a/b cycling test", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	nodeAID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "AB-NODE-A",
		Code:         "ABA",
		Name:         "AB Node A",
		Sequence:     1,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create node A: %v", err)
	}
	nodeBID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "AB-NODE-B",
		Code:         "ABB",
		Name:         "AB Node B",
		Sequence:     2,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create node B: %v", err)
	}

	styleID, err = db.CreateStyle("AB-STYLE", "a/b style", processID)
	if err != nil {
		t.Fatalf("create style: %v", err)
	}
	db.SetActiveStyle(processID, &styleID)

	claimAID, err = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:        styleID,
		CoreNodeName:   "AB-NODE-A",
		Role:           "consume",
		SwapMode:       "sequential",
		PayloadCode:    "PART-AB",
		UOPCapacity:    100,
		ReorderPoint:   10,
		AutoReorder:    domain.Ptr(true),
		PairedCoreNode: "AB-NODE-B",
	})
	if err != nil {
		t.Fatalf("upsert claim A: %v", err)
	}
	claimBID, err = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:        styleID,
		CoreNodeName:   "AB-NODE-B",
		Role:           "consume",
		SwapMode:       "sequential",
		PayloadCode:    "PART-AB",
		UOPCapacity:    100,
		ReorderPoint:   10,
		AutoReorder:    domain.Ptr(true),
		PairedCoreNode: "AB-NODE-A",
	})
	if err != nil {
		t.Fatalf("upsert claim B: %v", err)
	}

	db.EnsureProcessNodeRuntime(nodeAID)
	db.EnsureProcessNodeRuntime(nodeBID)
	// Bind active_bin_id on both so PLC ticks decrement the cache.
	binA := int64(1)
	binB := int64(2)
	db.SetProcessNodeRuntimeWithBin(nodeAID, &claimAID, &binA, 80)
	db.SetProcessNodeRuntimeWithBin(nodeBID, &claimBID, &binB, 80)

	// Node A starts as active pull, Node B starts as inactive
	db.SetActivePull(nodeAID, true)
	db.SetActivePull(nodeBID, false)

	return
}

// TestWiring_ABCycling_ActiveNodeDecrements verifies that counter delta only
// decrements the active-pull node in an A/B pair.
func TestWiring_ABCycling_ActiveNodeDecrements(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, _, _ := seedABPair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Send a delta — only Node A (active) should decrement
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     5,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	if rtA.RemainingUOPCached != 75 {
		t.Errorf("Node A RemainingUOP = %d, want 75 (80 - 5)", rtA.RemainingUOPCached)
	}
	if rtB.RemainingUOPCached != 80 {
		t.Errorf("Node B RemainingUOP = %d, want 80 (inactive, should not decrement)", rtB.RemainingUOPCached)
	}
}

// TestWiring_ABCycling_InactiveNodeSkipped verifies that the inactive side of
// an A/B pair is NOT decremented by counter deltas.
func TestWiring_ABCycling_InactiveNodeSkipped(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, _, _ := seedABPair(t, db)

	// Flip: B active, A inactive
	db.SetActivePull(nodeAID, false)
	db.SetActivePull(nodeBID, true)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     10,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	if rtA.RemainingUOPCached != 80 {
		t.Errorf("Node A RemainingUOP = %d, want 80 (inactive, should not decrement)", rtA.RemainingUOPCached)
	}
	if rtB.RemainingUOPCached != 70 {
		t.Errorf("Node B RemainingUOP = %d, want 70 (80 - 10)", rtB.RemainingUOPCached)
	}
}

// TestWiring_ABCycling_FallthroughBothInactive verifies that when NEITHER A
// nor B has active_pull=true, the fallthrough logic still decrements one of
// them (the "count to lineside storage" safety net).
func TestWiring_ABCycling_FallthroughBothInactive(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, _, _ := seedABPair(t, db)

	// Set both inactive — shouldn't happen normally, but defensive
	db.SetActivePull(nodeAID, false)
	db.SetActivePull(nodeBID, false)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     7,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	// One of them should have been decremented as fallback
	totalRemaining := rtA.RemainingUOPCached + rtB.RemainingUOPCached
	if totalRemaining != 153 { // 80 + 80 - 7 = 153
		t.Errorf("total remaining = %d, want 153 (one node decremented by 7 as fallthrough)", totalRemaining)
	}
}

// makePairSequential re-marks both claims of seedABPair's pair as sequential,
// the one mode whose release moves the line (releaseFlipPartner).
func makePairSequential(t *testing.T, db *store.DB, claimIDs ...int64) {
	t.Helper()
	for _, id := range claimIDs {
		if _, err := db.Exec(`UPDATE style_node_claims SET swap_mode=? WHERE id=?`,
			string(protocol.SwapModeSequential), id); err != nil {
			t.Fatalf("make claim %d sequential: %v", id, err)
		}
	}
}

// TestWiring_WritePullSide_SwitchesActivePull verifies that writePullSide (the
// canonical active_pull writer, shared by the release trunk) sets
// active_pull=true on the target and active_pull=false on the partner. It
// drove Engine.FlipABNode until that door was deleted.
func TestWiring_WritePullSide_SwitchesActivePull(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeAID, nodeBID, _, _, _ := seedABPair(t, db)

	eng := testEngine(t, db)

	// Initially A=active, B=inactive. Flip to B.
	testutil.MustNoErr(t, eng.writePullSide(nodeBID, nodeAID), "pull side to B")

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	if rtA.ActivePull {
		t.Error("Node A should be inactive after flip to B")
	}
	if !rtB.ActivePull {
		t.Error("Node B should be active after flip to B")
	}

	// Flip back to A
	testutil.MustNoErr(t, eng.writePullSide(nodeAID, nodeBID), "pull side to A")

	rtA, _ = db.GetProcessNodeRuntime(nodeAID)
	rtB, _ = db.GetProcessNodeRuntime(nodeBID)

	if !rtA.ActivePull {
		t.Error("Node A should be active after flip back to A")
	}
	if rtB.ActivePull {
		t.Error("Node B should be inactive after flip back to A")
	}
}

// TestWiring_PairedNodeOf_RejectsUnpairedNode verifies that pairedNodeOf (the
// partner resolution the release trunk's flip uses) returns an error for a
// node without PairedCoreNode.
func TestWiring_PairedNodeOf_RejectsUnpairedNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "NOPAIR", PayloadCode: "PART-NP", UOPCapacity: 100, InitialUOP: 50,
	})

	eng := testEngine(t, db)

	node, nErr := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, nErr, "get node")
	if _, err := eng.pairedNodeOf(node); err == nil {
		t.Fatal("pairedNodeOf should reject a node without PairedCoreNode")
	}
}

// TestWiring_ABCycling_UnpairedNodeAlwaysDecrements verifies that unpaired
// consume nodes (PairedCoreNode="") always decrement regardless of active_pull,
// maintaining backward compatibility.
func TestWiring_ABCycling_UnpairedNodeAlwaysDecrements(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "UNPAIR", PayloadCode: "PART-UP", UOPCapacity: 100, InitialUOP: 60,
	})

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     4,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 56 {
		t.Errorf("RemainingUOP = %d, want 56 (unpaired node always decrements)", runtime.RemainingUOPCached)
	}
}

// ---------------------------------------------------------------------------
// Section 5: A/B cycling gaps
// ---------------------------------------------------------------------------

// seedABProducePair creates two produce nodes in an A/B pair.
func seedABProducePair(t *testing.T, db *store.DB) (processID, nodeAID, nodeBID, styleID, claimAID, claimBID int64) {
	t.Helper()

	processID, _ = db.CreateProcess("ABP-PROC", "a/b produce test", "", "", false)
	nodeAID, _ = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "ABP-A", Code: "PA1", Name: "Produce A", Sequence: 1, Enabled: true,
	})
	nodeBID, _ = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "ABP-B", Code: "PB1", Name: "Produce B", Sequence: 2, Enabled: true,
	})

	styleID, _ = db.CreateStyle("ABP-STYLE", "a/b produce style", processID)
	db.SetActiveStyle(processID, &styleID)

	claimAID, _ = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ABP-A", Role: "produce", SwapMode: "sequential",
		PayloadCode: "PART-ABP", UOPCapacity: 100, InboundSource: "SRC-EMPTY",
		PairedCoreNode: "ABP-B",
	})
	claimBID, _ = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ABP-B", Role: "produce", SwapMode: "sequential",
		PayloadCode: "PART-ABP", UOPCapacity: 100, InboundSource: "SRC-EMPTY",
		PairedCoreNode: "ABP-A",
	})

	db.EnsureProcessNodeRuntime(nodeAID)
	db.EnsureProcessNodeRuntime(nodeBID)
	binA := int64(21)
	binB := int64(22)
	db.SetProcessNodeRuntimeWithBin(nodeAID, &claimAID, &binA, 10)
	db.SetProcessNodeRuntimeWithBin(nodeBID, &claimBID, &binB, 10)
	db.SetActivePull(nodeAID, true)
	db.SetActivePull(nodeBID, false)

	return
}

// seedAsymmetricABPair creates an A/B pair where only A names B as partner.
func seedAsymmetricABPair(t *testing.T, db *store.DB) (processID, nodeAID, nodeBID, styleID, claimAID, claimBID int64) {
	t.Helper()

	processID, _ = db.CreateProcess("ASYM-PROC", "asymmetric a/b", "", "", false)
	nodeAID, _ = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "ASYM-A", Code: "AA1", Name: "Asym A", Sequence: 1, Enabled: true,
	})
	nodeBID, _ = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "ASYM-B", Code: "AB1", Name: "Asym B", Sequence: 2, Enabled: true,
	})

	styleID, _ = db.CreateStyle("ASYM-STYLE", "asym style", processID)
	db.SetActiveStyle(processID, &styleID)

	claimAID, _ = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ASYM-A", Role: "consume", SwapMode: "sequential",
		PayloadCode: "PART-ASYM", UOPCapacity: 100, PairedCoreNode: "ASYM-B",
	})
	claimBID, _ = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ASYM-B", Role: "consume", SwapMode: "sequential",
		PayloadCode: "PART-ASYM", UOPCapacity: 100,
		// PairedCoreNode intentionally empty — B doesn't know about A
	})

	db.EnsureProcessNodeRuntime(nodeAID)
	db.EnsureProcessNodeRuntime(nodeBID)
	binA := int64(11)
	binB := int64(12)
	db.SetProcessNodeRuntimeWithBin(nodeAID, &claimAID, &binA, 80)
	db.SetProcessNodeRuntimeWithBin(nodeBID, &claimBID, &binB, 80)
	db.SetActivePull(nodeAID, true)
	db.SetActivePull(nodeBID, false)

	return
}

// Flip during active changeover — flip succeeds but auto-reorder blocked.
func TestWiring_ABFlip_DuringChangeover(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, claimAID, _ := seedABPair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Create a second style and start changeover
	style2, _ := db.CreateStyle("AB-STYLE-2", "second style", processID)
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: style2, CoreNodeName: "AB-NODE-A", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-NEW", UOPCapacity: 100, InboundSource: "AB-SRC",
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: style2, CoreNodeName: "AB-NODE-B", Role: "consume", SwapMode: "simple",
		PayloadCode: "PART-NEW", UOPCapacity: 100, InboundSource: "AB-SRC",
	})
	abDestination(t, db, styleID)

	if _, err := eng.StartProcessChangeover(processID, style2, "test", "flip during co"); err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	// A CHANGEOVER DOES NOT BLOCK THE FLIP — that is still what this asserts.
	// What changed (owner ruling 2026-08-28) is that the flip now asks whether
	// the TARGET can feed the line, and during a changeover that means its own
	// changeover order has delivered. So make the target ready, which is the
	// state the operator would actually be flipping from; the guard's override
	// is exercised separately by the flip-guard tests.
	// AB-NODE-B is a CONSUME position, so "ready" is two facts, not one: its own
	// order delivered AND the material now on it belongs to the INCOMING style.
	// A full bin of the outgoing part feeds a press about to run the new one
	// exactly as well as an empty carrier does — which is nothing. The second
	// half caught this fixture when the conjunct landed.
	if co, cErr := db.GetActiveProcessChangeover(processID); cErr == nil && co != nil {
		if task, tErr := db.GetChangeoverNodeTaskByNode(co.ID, nodeBID); tErr == nil &&
			task != nil && task.NextMaterialOrderID != nil {
			markOrderTerminal(db, *task.NextMaterialOrderID)
		}
		if toClaim, tcErr := db.GetStyleNodeClaimByNode(co.ToStyleID, "AB-NODE-B"); tcErr == nil &&
			toClaim != nil {
			testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeBID, &toClaim.ID, 50),
				"stock AB-NODE-B with the incoming style's material")
		}
	}
	if why := readinessOf(t, eng, db, nodeBID); why != "" {
		t.Fatalf("AB-NODE-B not ready after its own order delivered with the incoming material: %s", why)
	}
	testutil.MustNoErr(t, eng.writePullSide(nodeBID, nodeAID), "move the pull to B during changeover")

	// Verify flip happened
	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)
	if rtA.ActivePull {
		t.Error("Node A should be inactive after flip to B")
	}
	if !rtB.ActivePull {
		t.Error("Node B should be active after flip to B")
	}

	// But CanAcceptOrders should block new orders during changeover
	ok, reason := eng.CanAcceptOrders(nodeAID)
	if ok {
		t.Error("CanAcceptOrders should return false during changeover")
	}
	if reason != "changeover in progress" {
		t.Errorf("reason = %q, want 'changeover in progress'", reason)
	}

	// Counter delta should still be blocked by changeover guard (CanAcceptOrders)
	// But handleCounterDelta doesn't use CanAcceptOrders — it checks claim directly
	// Verify counter delta behavior during changeover
	_ = styleID
	_ = claimAID
}

// A/B pair with produce role — active node increments, inactive skipped.
func TestWiring_ABProducePair_ActiveIncrements(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, _, _ := seedABProducePair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Send delta — only Node A (active) should increment
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     5,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	if rtA.RemainingUOPCached != 15 {
		t.Errorf("Produce A RemainingUOP = %d, want 15 (10 + 5)", rtA.RemainingUOPCached)
	}
	if rtB.RemainingUOPCached != 10 {
		t.Errorf("Produce B RemainingUOP = %d, want 10 (inactive, should not increment)", rtB.RemainingUOPCached)
	}
}

// Flip + immediate counter delta — verify race-free sequencing.
func TestWiring_ABFlip_ImmediateDelta(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, _, _ := seedABPair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Flip then immediately send delta — Node B should get the decrement
	testutil.MustNoErr(t, eng.writePullSide(nodeBID, nodeAID), "pull side to B")

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     7,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	if rtA.RemainingUOPCached != 80 {
		t.Errorf("Node A RemainingUOP = %d, want 80 (inactive after flip)", rtA.RemainingUOPCached)
	}
	if rtB.RemainingUOPCached != 73 {
		t.Errorf("Node B RemainingUOP = %d, want 73 (80 - 7, active after flip)", rtB.RemainingUOPCached)
	}
}

// A/B pair across styles — pairing changes after changeover.
func TestWiring_ABPairsAcrossStyles(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, style1ID, _, _ := seedABPair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Create Style 2 with NO pairing (both nodes unpaired)
	style2ID, _ := db.CreateStyle("AB-STYLE-NO-PAIR", "no pairing", processID)
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: style2ID, CoreNodeName: "AB-NODE-A", Role: "consume", SwapMode: "sequential",
		PayloadCode: "PART-X", UOPCapacity: 100, InboundSource: "AB-SRC",
		// No PairedCoreNode
	})
	upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: style2ID, CoreNodeName: "AB-NODE-B", Role: "consume", SwapMode: "sequential",
		PayloadCode: "PART-X", UOPCapacity: 100, InboundSource: "AB-SRC",
		// No PairedCoreNode
	})
	abDestination(t, db, style1ID)

	// Start and complete changeover to Style 2
	co, err := eng.StartProcessChangeover(processID, style2ID, "test", "unpair")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	// Both node tasks are "swap" (PART-AB → PART-X). Satisfy the cutover
	// gate (canCompleteChangeover) by stamping linked orders to terminal
	// and tasks to "released" directly — bypassing the wiring event path
	// because this test exercises post-cutover counter behavior, not
	// changeover-flow side effects.
	tasks, _ := db.ListChangeoverNodeTasks(co.ID)
	for _, task := range tasks {
		for _, orderID := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
			if orderID == nil {
				continue
			}
			db.UpdateOrderStatus(*orderID, string(orders.StatusSubmitted))
			db.UpdateOrderStatus(*orderID, string(orders.StatusAcknowledged))
			db.UpdateOrderStatus(*orderID, string(orders.StatusInTransit))
			db.UpdateOrderStatus(*orderID, string(orders.StatusDelivered))
			db.UpdateOrderStatus(*orderID, string(orders.StatusConfirmed))
		}
		db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskReleased)
	}
	testutil.MustNoErr(t, eng.CompleteProcessProductionCutover(processID), "cutover")
	// The changeover's carts landed: both positions hold style 2's part (a
	// stroke never draws a cart of another part).
	for _, n := range []string{"AB-NODE-A", "AB-NODE-B"} {
		node, err := db.GetProcessNodeByCoreNodeName(n)
		testutil.MustNoErr(t, err, "node "+n)
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(node.ID, "PART-X", true, "landing"), "PART-X at "+n)
	}

	// After cutover, active style is style2. Claims have no PairedCoreNode.
	// Counter delta should decrement BOTH nodes (unpaired behavior).
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   style2ID,
		Delta:     3,
	})

	// Both should decrement — no pairing in new style
	// Need to look up nodes again since they were created in seedABPair
	nodes, _ := db.ListProcessNodesByProcess(processID)
	var nodeAID, nodeBID int64
	for _, n := range nodes {
		if n.CoreNodeName == "AB-NODE-A" {
			nodeAID = n.ID
		}
		if n.CoreNodeName == "AB-NODE-B" {
			nodeBID = n.ID
		}
	}

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	// Both should decrement (unpaired nodes always decrement independently)
	totalDelta := (80 - rtA.RemainingUOPCached) + (80 - rtB.RemainingUOPCached)
	if totalDelta != 6 {
		t.Errorf("after unpairing: total delta = %d, want 6 (each node gets 3 independently)", totalDelta)
	}

	// Document: with two unpaired consume nodes for same payload, delta hits both.
	// This is expected — pairing is the mechanism that prevents double-counting.
	_ = style1ID
}

// Asymmetric A/B pair — only A names B as partner.
func TestWiring_AB_AsymmetricPair(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeAID, nodeBID, styleID, claimAID, _ := seedAsymmetricABPair(t, db)

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Send counter delta — Node A is paired (checks ActivePull), Node B is unpaired (always decrements)
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     5,
	})

	rtA, _ := db.GetProcessNodeRuntime(nodeAID)
	rtB, _ := db.GetProcessNodeRuntime(nodeBID)

	// Node A: paired with ASYM-B, ActivePull=true → should decrement
	if rtA.RemainingUOPCached != 75 {
		t.Errorf("Asym A RemainingUOP = %d, want 75 (active paired node)", rtA.RemainingUOPCached)
	}
	// Node B: unpaired (PairedCoreNode="") → always decrements regardless of ActivePull
	if rtB.RemainingUOPCached != 75 {
		t.Errorf("Asym B RemainingUOP = %d, want 75 (unpaired always decrements)", rtB.RemainingUOPCached)
	}

	// Flip: make B active, A inactive
	db.SetActivePull(nodeAID, false)
	db.SetActivePull(nodeBID, true)

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     3,
	})

	rtA, _ = db.GetProcessNodeRuntime(nodeAID)
	rtB, _ = db.GetProcessNodeRuntime(nodeBID)

	// Node A: inactive, and NOT a pair — B does not name it back — so it is no
	// fallback either (SYNTH-round3 finding 8). This test documented the old
	// double charge here: the fallthrough charged A beside B, two carts per
	// stroke. TestFallthrough_OneWayPairNeverDoubleCharges pins the rule.
	if rtA.RemainingUOPCached != 75 {
		t.Errorf("Asym A after flip (inactive, one-way, no fallthrough): RemainingUOP = %d, want 75", rtA.RemainingUOPCached)
	}
	// Node B: unpaired → always decrements
	if rtB.RemainingUOPCached != 72 {
		t.Errorf("Asym B after flip: RemainingUOP = %d, want 72 (75 - 3, unpaired always decrements)", rtB.RemainingUOPCached)
	}

	_ = claimAID
}

// ── Lineside-first drain tests ──────────────────────────────────────

// TestWiring_CounterDelta_DrainsLinesideBeforeNodeCounter verifies that
// counter deltas decrement an active lineside bucket before touching
// RemainingUOP on the node.
func TestWiring_CounterDelta_DrainsLinesideBeforeNodeCounter(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "LSD-DRAIN", PayloadCode: "P-500", UOPCapacity: 100, InitialUOP: 100,
	})

	// Capture 60 parts to lineside for this (node, style, part).
	if _, err := db.CaptureLinesideBucket(nodeID, "P-500", 60); err != nil {
		t.Fatalf("CaptureLinesideBucket: %v", err)
	}

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Drain 15 — should come entirely from the bucket, node counter untouched.
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     15,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 100 {
		t.Errorf("RemainingUOP = %d, want 100 (drain came from lineside)", runtime.RemainingUOPCached)
	}

	if qty, ok := activePile(t, db, nodeID, "P-500"); !ok || qty != 45 {
		t.Errorf("bucket qty = %d (present %v), want 45 (60 - 15)", qty, ok)
	}
}

// TestWiring_CounterDelta_CarriesRemainderToNodeCounter verifies that
// when a delta exceeds the bucket qty, the bucket drains to zero (and
// is deleted) and the remainder flows to the node counter.
func TestWiring_CounterDelta_CarriesRemainderToNodeCounter(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "LSD-CARRY", PayloadCode: "P-600", UOPCapacity: 100, InitialUOP: 100,
	})
	if _, err := db.CaptureLinesideBucket(nodeID, "P-600", 10); err != nil {
		t.Fatalf("CaptureLinesideBucket: %v", err)
	}

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Drain 25 — 10 from bucket, 15 from node counter.
	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     25,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 85 {
		t.Errorf("RemainingUOP = %d, want 85 (100 - 15 remainder)", runtime.RemainingUOPCached)
	}

	// Bucket should be gone.
	if qty, ok := activePile(t, db, nodeID, "P-600"); ok {
		t.Errorf("expected drained bucket to be deleted, still holds %d", qty)
	}
}

// TestWiring_CounterDelta_NoLinesideBucket verifies that when no bucket
// exists, the full delta hits the node counter as before.
func TestWiring_CounterDelta_NoLinesideBucket(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "LSD-NONE", PayloadCode: "P-700", UOPCapacity: 100, InitialUOP: 100,
	})

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	eng.handleCounterDelta(CounterDeltaEvent{
		ProcessID: processID,
		StyleID:   styleID,
		Delta:     7,
	})

	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 93 {
		t.Errorf("RemainingUOP = %d, want 93 (no bucket, full delta hits counter)", runtime.RemainingUOPCached)
	}
}

// abDestination makes the A/B pair's claims of style 1-Robot Swaps with their
// stagings and an outbound destination, so a changeover out of it can plan
// both positions: START refuses a position it cannot plan (rule 13), and
// seedABPair's claims are in the retired "simple" mode, which has no trip.
func abDestination(t *testing.T, db *store.DB, styleID int64) {
	t.Helper()
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET swap_mode='single_robot', outbound_destination='AB-DEST',
		inbound_staging='AB-IN-'||core_node_name, outbound_staging='AB-OUT-'||core_node_name WHERE style_id=?`, styleID); err != nil {
		t.Fatalf("the A/B pair's destination: %v", err)
	}
}
