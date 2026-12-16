//go:build docker

package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// --- Characterization tests for handleOrderCompleted (wiring_completion.go) ---
//
// handleOrderCompleted is the safety-net arrival path triggered by Edge receipt
// confirmation (HandleOrderReceipt → EventOrderCompleted). The bin should
// normally already be at its destination (moved by handleOrderDelivered at
// FINISHED), so the primary job is idempotency. These tests characterize
// each branch.

// deliveredOrder creates fixtures, dispatches a retrieve order, and drives it
// through RUNNING → FINISHED so it's in "delivered" status ready for receipt.
func deliveredOrder(t *testing.T) (db *store.DB, eng *Engine, sim *simulator.SimulatorBackend, d *dispatch.Dispatcher, order *orders.Order, lineNode *nodes.Node) {
	t.Helper()
	db = testDB(t)
	sd := testdb.SetupStandardData(t, db)
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-CO-1")

	sim = simulator.New()
	eng = newTestEngine(t, db, sim)
	d = eng.Dispatcher()

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "co-order-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name,
		Quantity:     1,
	})

	order = testdb.RequireOrder(t, db, "co-order-1")

	// Drive to delivered
	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "FINISHED")

	order = testdb.RequireOrderStatus(t, db, "co-order-1", "delivered")

	return db, eng, sim, d, order, sd.LineNode
}

// Normal receipt — bin already at destination (idempotent safety net).
// handleOrderCompleted should detect bin is already at dest and skip BinService.ApplyArrival.
func TestOrderCompleted_BinAlreadyAtDest(t *testing.T) {
	t.Parallel()
	db, _, _, d, order, lineNode := deliveredOrder(t)

	// Verify bin was already moved by handleOrderDelivered (FINISHED)
	if testdb.OnlyCart(t, order) != nil {
		bin, _ := db.GetBin(*testdb.OnlyCart(t, order))
		if bin.NodeID != nil && *bin.NodeID == lineNode.ID {
			t.Logf("bin already at line node before receipt — good, idempotency path will trigger")
		}
	}

	// Send receipt — triggers handleOrderCompleted
	env := testEnvelope()
	d.HandleOrderReceipt(env, &protocol.OrderReceipt{
		OrderUUID:   "co-order-1",
		ReceiptType: "confirmed",
		FinalCount:  1,
	})

	// Order should be confirmed after receipt
	got := testdb.AssertOrderStatus(t, db, "co-order-1", "confirmed")

	// Bin should still be at line node (no double-move)
	if testdb.OnlyCart(t, got) != nil {
		testdb.AssertBinAtNode(t, db, *testdb.OnlyCart(t, got), lineNode.ID)
	}
}

// handleOrderCompleted with missing BinID — early return, no crash.
func TestOrderCompleted_NoBinID(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Create an order with no bin assigned
	order := &orders.Order{
		EdgeUUID:     "co-no-bin",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		Status:       "delivered",
		SourceNode:   "STORAGE-A1",
		DeliveryNode: "LINE1-IN",
		// BinID is nil
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	// Should not panic — early return on nil BinID
	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   order.ID,
		EdgeUUID:  order.EdgeUUID,
		StationID: order.StationUID,
	})
}

// handleOrderCompleted with missing source/delivery nodes — early return.
func TestOrderCompleted_MissingNodes(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Order with empty source and delivery nodes
	order := &orders.Order{
		EdgeUUID:   "co-no-nodes",
		StationUID: "line-1",
		OrderType:  dispatch.OrderTypeRetrieve,
		Status:     "delivered",
		// SourceNode and DeliveryNode empty
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	// Should not panic — early return
	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   order.ID,
		EdgeUUID:  order.EdgeUUID,
		StationID: order.StationUID,
	})
}

// handleOrderCompleted for non-existent order — log and return.
func TestOrderCompleted_NonExistentOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Should not panic
	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   999999,
		EdgeUUID:  "ghost",
		StationID: "line-1",
	})
}

// handleOrderCompleted safety net — bin NOT at dest yet.
// Simulates the case where handleOrderDelivered failed or didn't move the bin.
// handleOrderCompleted should apply the arrival.
func TestOrderCompleted_SafetyNetArrival(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-CO-SN")

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Create a delivered order with bin still at source (simulating delivery arrival failure).
	order := &orders.Order{
		EdgeUUID:     "co-safety-net",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		Status:       "delivered",
		SourceNode:   sd.StorageNode.Name,
		DeliveryNode: sd.LineNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	order.HoldFromBirth(bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	// Claim the bin for this order: the safety net re-applies only a bin this
	// order still claims (reapplyRefused), as a delivering order's bin is in
	// production; unclaimed, the net rightly skips.
	testdb.ClaimBinForTest(t, db, bin.ID, order.ID)

	// Verify bin is still at storage node
	testdb.RequireBinAtNode(t, db, bin.ID, sd.StorageNode.ID)

	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   order.ID,
		EdgeUUID:  order.EdgeUUID,
		StationID: order.StationUID,
	})

	// Bin should now be at the delivery (line) node via BinService.ApplyArrival
	testdb.AssertBinAtNode(t, db, bin.ID, sd.LineNode.ID)
}

// TestOrderCompleted_ConfirmedNetNoOpsAfterClaimCleared is the negative twin of
// TestOrderCompleted_SafetyNetArrival: on Delivered→Confirmed, TerminalizeOrder
// clears claimed_by before EventOrderCompleted fires, and the net skips a
// terminal order (reapplyRefused), so it cannot recover a confirmed order whose
// delivery arrival failed. That residual shows instead as TerminalizeOrder's
// _TRANSIT anomaly stamp (store's TestTerminalizeOrder_AnomalyAndDetailByStatus).
// The setup omits the claim, as TerminalizeOrder leaves it.
func TestOrderCompleted_ConfirmedNetNoOpsAfterClaimCleared(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-CO-NOOP")

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// A confirmed order whose delivery-arrival never landed: bin still at source,
	// claimed_by cleared (as TerminalizeOrder leaves it on the confirmed transition).
	order := &orders.Order{
		EdgeUUID:     "co-confirmed-noop",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		Status:       "confirmed",
		SourceNode:   sd.StorageNode.Name,
		DeliveryNode: sd.LineNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	order.HoldFromBirth(bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	// Deliberately NOT claimed — the chokepoint already released it.
	testdb.RequireBinAtNode(t, db, bin.ID, sd.StorageNode.ID)

	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   order.ID,
		EdgeUUID:  order.EdgeUUID,
		StationID: order.StationUID,
	})

	// Net no-ops: the bin stays at source — the safety net can't recover it once
	// the claim is gone. (The stranded bin is surfaced via the anomaly stamp.)
	testdb.AssertBinAtNode(t, db, bin.ID, sd.StorageNode.ID)
}

// TestRegression_LinesideStagingPreventsFifoPoach is the load-bearing
// regression guard for the override removal. Asserts that after a complex
// order with WaitIndex>0 delivers a bin to a lineside (non-storage-slot)
// node, FindSourceBinFIFO does NOT return that bin. This is the exact poach
// path observed in the 4/14 incidents (two-robot swap + overnight loader).
//
// If a future well-meaning dev re-introduces a `staged=false` override for
// complex deliveries, this test fails with a clear message about the
// lineside bin being visible to FIFO retrieves.
func TestRegression_LinesideStagingPreventsFifoPoach(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Create a bin at storage, then deliver it to lineside via a complex
	// order with WaitIndex=1 (the path that previously triggered the
	// staged=false override).
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-FIFO-POACH")

	order := &orders.Order{
		EdgeUUID:     "regr-fifo-poach",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       "delivered",
		SourceNode:   sd.StorageNode.Name,
		DeliveryNode: sd.LineNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	order.HoldFromBirth(bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(order.ID, 0, 1), "update wait index")
	// Phase 3 of bin-transit-state moved the safety-net guard from
	// node-based to claim-based; in production every dispatched order
	// has a claimed bin. Mirror that here so the safety net actually
	// fires and the lineside-staging assertion below has something to
	// check.
	testdb.ClaimBinForTest(t, db, bin.ID, order.ID)

	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID: order.ID, EdgeUUID: order.EdgeUUID, StationID: order.StationUID,
	})

	// Sanity: bin moved to lineside and unclaimed
	binAfter := testdb.RequireBin(t, db, bin.ID)
	if binAfter.NodeID == nil || *binAfter.NodeID != sd.LineNode.ID {
		t.Fatalf("bin should be at lineNode after complete; got node=%v", binAfter.NodeID)
	}
	if binAfter.ClaimedBy != nil {
		t.Fatalf("bin should be unclaimed after delivery completion; got claimed_by=%v", binAfter.ClaimedBy)
	}

	// Critical: bin must be staged so FindSourceBinFIFO can't see it
	if binAfter.Status != "staged" {
		t.Fatalf("REGRESSION: lineside bin status = %q, want staged. The WaitIndex>0 "+
			"override has been re-introduced — lineside bins are now poachable by "+
			"FindSourceBinFIFO retrieve queries.", binAfter.Status)
	}

	// Direct assertion: FindSourceBinFIFO must not return this bin
	found, err := db.FindSourceBinFIFO(sd.Payload.Code, 0)
	if err == nil && found != nil && found.ID == bin.ID {
		t.Errorf("REGRESSION: FindSourceBinFIFO returned the lineside-staged bin %d — "+
			"the staged exclusion in bin_manifest.go is not protecting lineside deliveries", bin.ID)
	}
}

// Note: TC-CO-6 and TC-CO-7 were TestOrderCompleted_RetrieveEmptyOverride
// and TestOrderCompleted_ComplexWaitOverride, deleted in `fix: remove staging
// overrides so lineside bins are protected from poaching` along with
// the staging overrides they validated. The overrides at applyBinArrivalForOrder
// (and three other sites in wiring.go) forced staged=false for complex orders
// with WaitIndex > 0 and for retrieve_empty deliveries. They allowed lineside
// bins to be poached via FindSourceBinFIFO. With the overrides removed, the
// tests no longer have anything to assert. See TestOrderCompleted_LinesideStaging
// below for the new positive-case test.

// Lineside deliveries should arrive `staged` so that
// FindSourceBinFIFO excludes them — protecting from unloader/loader auto-request
// poaching. Covers both retrieve_empty (loader) and complex-order (swap) paths.
func TestOrderCompleted_LinesideStaging(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Case 1: retrieve_empty delivery to lineside (loader path).
	binEmpty := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-LSS-EMPTY")
	emptyOrder := &orders.Order{
		EdgeUUID:     "lss-retrieve-empty",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeRetrieveEmpty,
		Status:       "delivered",
		SourceNode:   sd.StorageNode.Name,
		DeliveryNode: sd.LineNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	emptyOrder.HoldFromBirth(binEmpty.ID)
	testutil.MustNoErr(t, db.CreateOrder(emptyOrder), "create empty order")
	testdb.ClaimBinForTest(t, db, binEmpty.ID, emptyOrder.ID)
	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID: emptyOrder.ID, EdgeUUID: emptyOrder.EdgeUUID, StationID: emptyOrder.StationUID,
	})
	testdb.AssertBinAtNode(t, db, binEmpty.ID, sd.LineNode.ID)
	emptyAfter := testdb.RequireBin(t, db, binEmpty.ID)
	if emptyAfter.Status != "staged" {
		t.Errorf("retrieve_empty delivery: bin status = %q, want staged "+
			"(lineside delivery must be protected from FindSourceBinFIFO poaching)",
			emptyAfter.Status)
	}

	// Case 2: complex order with WaitIndex > 0 delivery to lineside (swap path).
	binComplex := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-LSS-CPLX")
	complexOrder := &orders.Order{
		EdgeUUID:     "lss-complex-wait",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       "delivered",
		SourceNode:   sd.StorageNode.Name,
		DeliveryNode: sd.LineNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	complexOrder.HoldFromBirth(binComplex.ID)
	testutil.MustNoErr(t, db.CreateOrder(complexOrder), "create complex order")
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(complexOrder.ID, 0, 1), "update wait index")
	testdb.ClaimBinForTest(t, db, binComplex.ID, complexOrder.ID)
	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID: complexOrder.ID, EdgeUUID: complexOrder.EdgeUUID, StationID: complexOrder.StationUID,
	})
	testdb.AssertBinAtNode(t, db, binComplex.ID, sd.LineNode.ID)
	complexAfter := testdb.RequireBin(t, db, binComplex.ID)
	if complexAfter.Status != "staged" {
		t.Errorf("complex order WaitIndex>0 delivery: bin status = %q, want staged "+
			"(WaitIndex>0 override removed; lineside bins now stage like simple orders)",
			complexAfter.Status)
	}
}

// TestRegression_LateConfirmDoesNotTeleportReclaimedBin: an order delivers a
// bin, the scanner re-claims it for a queued order whose robot moves it to a
// third node, and only then does the first order's late CONFIRMED receipt
// arrive (the order still `delivered`); the safety net must not move the bin
// back to the first order's destination. The net re-applies only a bin that
// has not landed and that this order still claims (reapplyRefused).
//
// Scar: at a plant test a late confirm teleported an empty back to its
// destination, so the UI showed it there while it stood at the bin loader.
func TestRegression_LateConfirmDoesNotTeleportReclaimedBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)

	// Third node — stand-in for the bin-loader (SMN_001) the bin physically
	// landed at after a newer order re-claimed it.
	thirdNode := &nodes.Node{Name: "BIN-LOADER", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(thirdNode), "create third node")

	// Bin currently at the third node (the newer order has already moved it).
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, thirdNode.ID, "BIN-RECLAIM")

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Stale order: source LINE1-IN → dest STORAGE-A1 (the AMRSM in the plant
	// scenario). Its FINISHED arrival completed; the bin then got re-claimed
	// elsewhere; now the late CONFIRMED is firing.
	order := &orders.Order{
		EdgeUUID:     "regr-late-confirm",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		Status:       "delivered",
		SourceNode:   sd.LineNode.Name,
		DeliveryNode: sd.StorageNode.Name,
		PayloadCode:  sd.Payload.Code,
	}
	order.HoldFromBirth(bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	// Sanity: bin starts at the third node.
	testdb.RequireBinAtNode(t, db, bin.ID, thirdNode.ID)

	eng.handleOrderCompleted(OrderCompletedEvent{
		OrderID:   order.ID,
		EdgeUUID:  order.EdgeUUID,
		StationID: order.StationUID,
	})

	// Critical: bin must STILL be at the third node. If the safety-net guard
	// regressed, the bin would teleport to STORAGE-A1.
	after := testdb.RequireBin(t, db, bin.ID)
	if after.NodeID == nil || *after.NodeID != thirdNode.ID {
		t.Fatalf("REGRESSION: bin teleported on late confirm — NodeID=%v, want %d (BIN-LOADER). "+
			"The handleOrderCompleted safety-net guard at wiring_completion.go (single-bin path) "+
			"is back to checking 'bin at dest' instead of 'bin at source'; a re-claimed bin at a "+
			"third node is being clobbered by this order's stale arrival.", after.NodeID, thirdNode.ID)
	}
}
