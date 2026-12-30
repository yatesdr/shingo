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
// order goes straight to staged. Refused, it would stay dispatched while the
// station was told staged, and Core would reject every release (as it did for
// a Springfield order).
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
	testutil.MustNoErr(t, eng.Dispatcher().Lifecycle().Release(staged, "test"), "release")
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
// The snapshot is a Hopkinsville order's, from a press. The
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

// stopWitness is the fleet with a witness on the stop: for each job Core asks
// the fleet to stop, what the order's row read at that moment. echo, when
// set, runs once inside the first stop, as a fleet that reports the job
// stopped before the stop call returns.
type stopWitness struct {
	*simulator.SimulatorBackend
	db   *store.DB
	mu   sync.Mutex
	seen []string // "<vendor order id>: <status> <code>"
	echo func(vendorOrderID string)
}

func (w *stopWitness) CancelOrder(vendorOrderID string) error {
	row := "no order"
	if o, err := w.db.GetOrderByVendorID(vendorOrderID); err == nil && o != nil {
		code := ""
		if h, err := w.db.LatestOrderHistoryForStatus(o.ID, o.Status); err == nil && h != nil {
			code = h.Code
		}
		row = string(o.Status) + " " + code
	}
	w.mu.Lock()
	w.seen = append(w.seen, vendorOrderID+": "+row)
	echo := w.echo
	w.echo = nil
	w.mu.Unlock()
	if echo != nil {
		echo(vendorOrderID)
	}
	return w.SimulatorBackend.CancelOrder(vendorOrderID)
}

// TestVendorStatus_GraceExpiryFailsBeforeItStopsTheJob: a faulted order whose
// grace runs out (handleGraceExpired) is written failed, coded
// grace_timeout, before Core asks the fleet to stop its job, and the stop is
// asked once. The fleet's STOPPED that follows (the poller's echo,
// handleFleetOrderCancelled) leaves the failure as the order's terminal: no
// cancelled row. The bin the robot lifted is not moved by either: it stays
// where the lift put it.
//
// MUTATION: in handleGraceExpired, call e.fleet.CancelOrder before
// FailWithRef; the stop then meets a faulted row and this fails.
func TestVendorStatus_GraceExpiryFailsBeforeItStopsTheJob(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-GRACE-1")
	sim := simulator.New()
	fl := &stopWitness{SimulatorBackend: sim, db: db}
	eng := newTestEngine(t, db, fl)
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID: "grace-1", OrderType: dispatch.OrderTypeRetrieve, PayloadCode: sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name, Quantity: 1,
	})
	order := testdb.RequireOrderStatus(t, db, "grace-1", dispatch.StatusDispatched)
	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMR-GRACE")
	for _, b := range sim.BlocksForOrder(order.VendorOrderID) {
		if b.Action == protocol.ActionPickup {
			sim.CompleteBlock(order.VendorOrderID, b.BlockID, b.Location, b.BinTask, 0, 0)
			break
		}
	}
	liftedTo := binNodeName(t, db, bin.ID)
	sim.DriveState(order.VendorOrderID, "FAILED")
	testdb.AssertOrderStatus(t, db, "grace-1", "faulted")

	eng.handleGraceExpired(GraceExpiredEvent{OrderID: order.ID, VendorOrderID: order.VendorOrderID})

	fl.mu.Lock()
	seen := append([]string(nil), fl.seen...)
	fl.mu.Unlock()
	want := order.VendorOrderID + ": failed " + string(protocol.TermGraceTimeout)
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("the stops Core asked of the fleet, with the order's row at each: %q; want one, %q", seen, want)
	}

	eng.handleVendorStatusChange(OrderStatusChangedEvent{
		OrderID: order.ID, VendorOrderID: order.VendorOrderID, OldStatus: "FAILED", NewStatus: "STOPPED",
		RobotID: "AMR-GRACE", Detail: "fleet state: FAILED -> STOPPED",
	})
	got := testdb.RequireOrder(t, db, "grace-1")
	h, err := db.LatestOrderHistoryForStatus(order.ID, dispatch.StatusCancelled)
	testutil.MustNoErr(t, err, "read a cancelled row")
	if got.Status != dispatch.StatusFailed || h != nil {
		t.Errorf("after the fleet's STOPPED the order is %q (cancelled row %+v), want failed with no cancelled row",
			got.Status, h)
	}
	if at := binNodeName(t, db, bin.ID); at != liftedTo {
		t.Errorf("the lifted bin is at %q after the failure, want where the lift put it, %q", at, liftedTo)
	}
	t.Logf("record: the lifted bin stands at %q after the failure", liftedTo)
}

// TestCancelOrder_TheFleetsStopEchoKeepsWhoCancelled: a person's cancel of a
// moving order is written before the fleet is asked to stop, so a fleet that
// reports the job STOPPED at once finds the order cancelled and the person's
// code stands, on the row and in what the station is told.
//
// MUTATION: stop the fleet job before the transition in CancelOrder and this
// fails: the echo ends the order first as a fleet stop, uncoded.
func TestCancelOrder_TheFleetsStopEchoKeepsWhoCancelled(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-ECHO-1")
	sim := simulator.New()
	fl := &stopWitness{SimulatorBackend: sim, db: db}
	eng := newTestEngine(t, db, fl)
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID: "echo-1", OrderType: dispatch.OrderTypeRetrieve, PayloadCode: sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name, Quantity: 1,
	})
	order := testdb.RequireOrderStatus(t, db, "echo-1", dispatch.StatusDispatched)
	sim.DriveStateWithRobot(order.VendorOrderID, "RUNNING", "AMR-ECHO")
	order = testdb.RequireOrder(t, db, "echo-1")
	fl.echo = func(job string) {
		eng.handleVendorStatusChange(OrderStatusChangedEvent{
			OrderID: order.ID, VendorOrderID: job, OldStatus: "RUNNING", NewStatus: "STOPPED",
			RobotID: "AMR-ECHO", Detail: "fleet state: RUNNING -> STOPPED",
		})
	}

	eng.Dispatcher().Lifecycle().CancelOrder(order, order.Requester(), "cancelled by person-1",
		dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "person-1"})

	fl.mu.Lock()
	seen := append([]string(nil), fl.seen...)
	fl.mu.Unlock()
	want := order.VendorOrderID + ": cancelled " + string(protocol.TermOperatorCancelled)
	if len(seen) == 0 || seen[0] != want {
		t.Fatalf("the stops Core asked of the fleet, with the order's row at each: %q; want the first %q", seen, want)
	}
	got := testdb.RequireOrder(t, db, "echo-1")
	h, err := db.LatestOrderHistoryForStatus(order.ID, dispatch.StatusCancelled)
	testutil.MustNoErr(t, err, "read the cancelled row")
	if got.Status != dispatch.StatusCancelled || h == nil || h.Code != string(protocol.TermOperatorCancelled) {
		t.Errorf("after the fleet's STOPPED echo the order is %q (cancelled row %+v); want cancelled, coded %s",
			got.Status, h, protocol.TermOperatorCancelled)
	}
}
