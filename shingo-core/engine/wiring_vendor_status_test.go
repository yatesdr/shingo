//go:build docker

package engine

import (
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/rds"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// --- Characterization tests for handleVendorStatusChange (wiring_vendor_status.go) ---
//
// handleVendorStatusChange is called via EventBus when the fleet backend
// fires a status update. These tests drive state through the simulator,
// which fires events synchronously, matching production behavior.

// dispatchRetrieveOrder is a test helper that creates standard fixtures and
// dispatches a retrieve order. Returns everything needed for vendor status tests.
func dispatchRetrieveOrder(t *testing.T) (db *store.DB, eng *Engine, sim *simulator.SimulatorBackend, order *orders.Order, storageNode, lineNode *nodes.Node) {
	t.Helper()
	db = testDB(t)
	sd := testdb.SetupStandardData(t, db)
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-VS-1")

	sim = simulator.New()
	eng = newTestEngine(t, db, sim)
	d := eng.Dispatcher()

	env := testEnvelope()
	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "vs-order-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name,
		Quantity:     1,
	})

	order = testdb.RequireOrderStatus(t, db, "vs-order-1", dispatch.StatusDispatched)
	return db, eng, sim, order, sd.StorageNode, sd.LineNode
}

// RUNNING state updates order to in_transit and assigns robot ID.
// Updated to use DriveStateWithRobot for full robot ID coverage.
func TestVendorStatus_RunningUpdatesStatus(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMB-01")

	got := testdb.RequireOrderStatus(t, db, "vs-order-1", "in_transit")
	if got.RobotID != "AMB-01" {
		t.Errorf("robot_id after RUNNING: got %q, want %q", got.RobotID, "AMB-01")
	}
}

// A ROBOT ALREADY ON ITS WAIT NODE. The fleet finishes the Wait block within a
// poll and reports CREATED -> WAITING with no RUNNING between, so a dispatched
// order goes straight to staged. Refused, it stayed dispatched while the station
// was told staged, and Core rejected every release (SPR order 7664, 2026-10-08).
func TestVendorStatus_WaitingStraightFromDispatchedStages(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveStateWithRobot(order.VendorOrderID, "WAITING", "AMB-01")

	testdb.AssertOrderStatus(t, db, "vs-order-1", "staged")
}

// Idempotent status — driving same state twice doesn't error.
func TestVendorStatus_IdempotentStatus(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "RUNNING")

	testdb.AssertOrderStatus(t, db, "vs-order-1", "in_transit")
}

// A RELEASE MOVES THE STATUS BEFORE THE FLEET DOES. The complex release marks
// the order in_transit, so the fleet's WAITING -> RUNNING that follows maps to
// the status the order already has; the vendor state must still be recorded
// (SPR 6903 read WAITING for its whole last leg).
func TestVendorStatus_RunningAfterReleaseRecordsVendorState(t *testing.T) {
	t.Parallel()
	db, eng, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMB-01")
	sim.DriveState(order.VendorOrderID, "WAITING")
	staged := testdb.RequireOrderStatus(t, db, "vs-order-1", "staged")
	if err := eng.Dispatcher().Lifecycle().Release(staged, "test"); err != nil {
		t.Fatalf("release: %v", err)
	}
	sim.DriveState(order.VendorOrderID, "RUNNING")

	got := testdb.RequireOrderStatus(t, db, "vs-order-1", "in_transit")
	if got.VendorState != "RUNNING" {
		t.Errorf("vendor_state = %q after the fleet reported RUNNING, want RUNNING", got.VendorState)
	}
}

// DO NOT ANNOUNCE A STATUS CORE REFUSED, for the dispatched arm too. RDS reports
// an in-transit order unassigned again (TOBEDISPATCHED, then CREATED), which
// maps to dispatched. Core does not move it, and it used to tell the station
// `dispatched` anyway, so the station walked back from in_transit while Core
// held it there. The vendor state is still recorded.
func TestVendorStatus_UnassignedAfterRunningTellsTheStationNothing(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMB-01")
	told := len(robotsOnUpdates(t, db, order.EdgeUUID))
	for _, state := range []rds.OrderState{rds.StateToBeDispatched, rds.StateCreated} {
		sim.DriveState(order.VendorOrderID, string(state))
		got := testdb.RequireOrderStatus(t, db, "vs-order-1", "in_transit")
		if got.VendorState != string(state) {
			t.Errorf("vendor_state = %q after the fleet reported %s", got.VendorState, state)
		}
	}
	if updates := robotsOnUpdates(t, db, order.EdgeUUID); len(updates) != told {
		t.Errorf("the station was told %v for a status Core refused", updates[told:])
	}
}

// The same rule for a vendor state the adapter does not map. The simulator maps
// one it does not define to "unknown", and the station used to be told that
// word as the order's status.
func TestVendorStatus_UnmappedStateTellsTheStationNothing(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, _ := dispatchRetrieveOrder(t)

	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMB-01")
	told := len(robotsOnUpdates(t, db, order.EdgeUUID))
	sim.DriveState(order.VendorOrderID, "NOT_A_STATE")
	testdb.RequireOrderStatus(t, db, "vs-order-1", "in_transit")
	if updates := robotsOnUpdates(t, db, order.EdgeUUID); len(updates) != told {
		t.Errorf("the station was told %v for a status Core never wrote", updates[told:])
	}
}

// FINISHED terminal state → order delivered, bin moved to dest.
func TestVendorStatus_FinishedDelivers(t *testing.T) {
	t.Parallel()
	db, _, sim, order, _, lineNode := dispatchRetrieveOrder(t)

	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "FINISHED")

	got := testdb.AssertOrderStatus(t, db, "vs-order-1", "delivered")

	// handleOrderDelivered should move the bin to the delivery node.
	if testdb.OnlyCart(t, got) != nil {
		testdb.AssertBinAtNode(t, db, *testdb.OnlyCart(t, got), lineNode.ID)
	}
}

// FAILED terminal state → order failed, EventOrderFailed emitted.
func TestVendorStatus_FailedTerminal(t *testing.T) {
	t.Parallel()
	db, eng, sim, order, _, _ := dispatchRetrieveOrder(t)

	// Subscribe to capture the failed event.
	var faultedEvt *OrderFaultedEvent
	var mu sync.Mutex
	eng.Events.SubscribeTypes(func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		if payload, ok := e.Payload.(OrderFaultedEvent); ok {
			faultedEvt = &payload
		}
	}, EventOrderFaulted)

	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "FAILED")

	testdb.AssertOrderStatus(t, db, "vs-order-1", "faulted")

	mu.Lock()
	defer mu.Unlock()
	if faultedEvt == nil {
		t.Fatal("expected EventOrderFaulted to be emitted")
	}
	if faultedEvt.OrderID != order.ID {
		t.Errorf("faulted event order ID: got %d, want %d", faultedEvt.OrderID, order.ID)
	}
}

// STOPPED terminal state → order cancelled, EventOrderCancelled emitted
// with PreviousStatus captured before the status update.
func TestVendorStatus_StoppedCancels(t *testing.T) {
	t.Parallel()
	db, eng, sim, order, _, _ := dispatchRetrieveOrder(t)

	var cancelledEvt *OrderCancelledEvent
	var mu sync.Mutex
	eng.Events.SubscribeTypes(func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		if payload, ok := e.Payload.(OrderCancelledEvent); ok {
			cancelledEvt = &payload
		}
	}, EventOrderCancelled)

	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "STOPPED")

	testdb.AssertOrderStatus(t, db, "vs-order-1", "cancelled")

	mu.Lock()
	defer mu.Unlock()
	if cancelledEvt == nil {
		t.Fatal("expected EventOrderCancelled to be emitted")
	}
	if cancelledEvt.OrderID != order.ID {
		t.Errorf("cancelled event order ID: got %d, want %d", cancelledEvt.OrderID, order.ID)
	}
	// PreviousStatus should be the status before the cancelled update was applied.
	// The function captures order.Status at the top (after GetOrder), which should be
	// "in_transit" (from RUNNING). But the status UPDATE runs before the terminal block,
	// so order.Status was read before the update. Let's characterize the actual value.
	if cancelledEvt.PreviousStatus == "" {
		t.Error("cancelled event should have non-empty PreviousStatus")
	}
	t.Logf("PreviousStatus captured: %q (characterization)", cancelledEvt.PreviousStatus)
}

// STOPPED with the fleet's errors[] on the snapshot → the cancel carries the
// fleet's code and text, on the order row, the history row and the event the
// Edge's OrderCancelled is built from.
//
// The snapshot is HK core order 3166's (2026-11-04, the 400t press). The
// simulator emits no snapshot, so the poller's event is driven directly — the
// same call the bus makes. MUTATION: pass nil instead of ev.Snapshot to
// handleFleetOrderCancelled and all three assertions fail.
func TestVendorStatus_StoppedCarriesFleetReason(t *testing.T) {
	t.Parallel()
	db, eng, sim, order, _, _ := dispatchRetrieveOrder(t)

	var cancelledEvt *OrderCancelledEvent
	var mu sync.Mutex
	eng.Events.SubscribeTypes(func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		if payload, ok := e.Payload.(OrderCancelledEvent); ok {
			cancelledEvt = &payload
		}
	}, EventOrderCancelled)

	sim.DriveState(order.VendorOrderID, "RUNNING")
	eng.handleVendorStatusChange(OrderStatusChangedEvent{
		OrderID: order.ID, VendorOrderID: order.VendorOrderID,
		OldStatus: "RUNNING", NewStatus: "STOPPED", RobotID: "AMR-06",
		Detail: "fleet state: RUNNING -> STOPPED",
		Snapshot: &fleet.OrderSnapshot{
			VendorOrderID: order.VendorOrderID, State: "STOPPED", Vehicle: "AMR-06",
			Errors: []fleet.OrderMessage{{
				Code: 60009, Desc: "Cannot find path to new block target [PLN_05]",
				Times: 1, Timestamp: 1793802602,
			}},
		},
	})

	const want = "fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"
	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload order")
	if got.Status != dispatch.StatusCancelled {
		t.Fatalf("status = %q, want cancelled", got.Status)
	}
	if got.ErrorDetail != want {
		t.Errorf("error_detail = %q, want %q", got.ErrorDetail, want)
	}
	h, err := db.LatestOrderHistoryForStatus(order.ID, dispatch.StatusCancelled)
	testutil.MustNoErr(t, err, "read cancelled history row")
	if h == nil || h.Detail != want {
		t.Errorf("cancelled history row = %+v, want detail %q", h, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if cancelledEvt == nil || cancelledEvt.Reason != want {
		t.Errorf("cancelled event = %+v, want Reason %q (it is what the Edge is sent)", cancelledEvt, want)
	}
}

// Non-existent order — handleVendorStatusChange logs and returns gracefully.
func TestVendorStatus_NonExistentOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	// Should not panic.
	eng.handleVendorStatusChange(OrderStatusChangedEvent{
		OrderID:   999999,
		NewStatus: "RUNNING",
	})
}
