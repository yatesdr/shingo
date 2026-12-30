package engine

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/orders"
	ordertestutil "shingoedge/orders/testutil"
	"shingoedge/plc"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// seedProduceNode creates a process, process node, style, claim, and runtime
// suitable for produce-node finalization tests. Returns all the IDs needed.
func seedProduceNode(t *testing.T, db *store.DB, swapMode protocol.SwapMode) (processID, nodeID, styleID, claimID int64) {
	t.Helper()

	processID, err := db.CreateProcess("PRODUCE-PROC", "produce test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "PRODUCE-NODE",
		Code:         "PN1",
		Name:         "Produce Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create process node")

	styleID, err = db.CreateStyle("PROD-STYLE", "produce style", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")

	// A blank swap mode is the legacy simple-produce default (blank historically
	// coerced to "simple"); map it explicitly so the seed routes through the
	// legacy-simple test shim (upsertClaimRetiredMode) below.
	if swapMode == "" {
		swapMode = protocol.SwapModeSimple
	}
	claimID, err = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "PRODUCE-NODE",
		Role:                "produce",
		SwapMode:            swapMode,
		PayloadCode:         "WIDGET-A",
		UOPCapacity:         100,
		AutoReorder:         domain.Ptr(true),
		InboundSource:       "EMPTY-STORAGE",
		InboundStaging:      "PRODUCE-IN-STAGING",
		OutboundStaging:     "PRODUCE-OUT-STAGING",
		OutboundDestination: "FILLED-STORAGE",
	})
	testutil.MustNoErr(t, err, "upsert claim")

	// Initialize runtime with some UOP (50 parts produced)
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	cID := claimID
	testutil.MustNoErr(t, seatClaimCount(db, nodeID, &cID, 50), "set runtime")

	return processID, nodeID, styleID, claimID
}

// countStrokes counts a counter's strokes as the poll does (countRead), with no
// row of the counter's own to write: a test of what strokes do names the
// process, the style and how many. No Kind is today's part.
func countStrokes(e *Engine, d CounterDeltaEvent) {
	if d.Kind == "" {
		d.Kind = plc.TickToday
	}
	e.countRead(plc.CountedRead{PointID: d.ReportingPointID, CounterID: d.CounterID, ProcessID: d.ProcessID,
		Tags: []plc.TagRead{{Value: d.NewCount, Delta: d.Delta}}, Delta: d.Delta, Anomaly: d.Anomaly,
		ID: plc.TickIdentity{StyleID: d.StyleID, CATID: d.CATID, Kind: d.Kind}, At: time.Now(),
		Write: func(counters.DBTX, stationlog.Ref) (bool, error) { return true, nil }})
}

// testEngine creates a minimal Engine with a real order manager backed by the
// given SQLite DB. The engine is suitable for testing RequestProduceSwap and
// wiring handlers. No PLC manager or network services are created.
func testEngine(t *testing.T, db *store.DB) *Engine {
	t.Helper()
	cfg := &config.Config{
		Web: config.WebConfig{AutoConfirm: true},
	}
	eng := &Engine{
		cfg:      cfg,
		db:       db,
		orderMgr: orders.NewManager(db, ordertestutil.NoOpOrderEmitter{}, "test.station"),
		Events:   NewEventBus(),
		stopChan: make(chan struct{}),
		// logFn is initialized to a no-op for tests that exercise diagnostic
		// logging paths (e.g. ReleaseOrderWithLineside's toClaim==nil case,
		// the trunk's terminal-skip branch). Production sets
		// this in engine.New; this fixture mirrors that contract so tests
		// don't nil-pointer panic on log calls.
		logFn:   func(string, ...any) {},
		debugFn: func(string, ...any) {},
	}
	eng.link = newCoreLink(eng)
	eng.copies = newCoreCopies(eng, "")
	eng.hourlyTracker = NewHourlyTracker(db)
	eng.coreSync = newCoreSyncService(eng)
	// Each ask kind's answer applied as engine.New applies it.
	eng.askAppliers = askAppliersByKind()
	// A Core that answers a changeover's look and act, picking nothing: a
	// START goes through Core's act as on a plant.
	installChangeoverCore(t, eng)
	// Core's release points, answered from the database (release_fake_points_test.go).
	eng.points = dbPoints{db: db}
	eng.stationService = service.NewStationService(db)
	eng.stationService.SetOldOrdersResolver(eng.OldOrdersAt)
	eng.stationService.SetCoreWaitResolver(cardCoreWait)
	eng.stationService.SetWorksLineResolver(worksTheCell)
	eng.changeoverService = service.NewChangeoverService(db)
	// As engine.New wires them: a write that makes a seat asks the seat repair.
	eng.stationService.SetSeatsMade(eng.askMadeSeats)
	eng.stationService.SetPositionSeatsMade(eng.awaitClaimsReport)
	eng.changeoverService.SetSeatsMade(eng.askMadeSeats)
	// DeleteProcess composes its demand-episode closes on top of this one, so a
	// fixture without it nil-panics on the delete rather than on anything the
	// test is about.
	eng.processService = service.NewProcessService(db)
	// Wired as engine.New wires it: a claim save that leaves a keep-staged spot
	// tells the engine, which sends the spare back.
	eng.styleService = service.NewStyleService(db)
	eng.styleService.OnKeepStagedSpotsCleared(eng.spotsCleared)
	// And as engine.New wires it: a claim write makes the claims' seats.
	eng.styleService.SetSeatDeriver(eng.deriveSeats)
	// A default sink that does real DB writes, so tests of state-mutation
	// verbs see post-state without each injecting its own; tests asserting on
	// recorded calls override it with eng.SetInventoryDeltaSink.
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	eng.loaderStore = newLoaderStore(eng)
	// As engine.New wires it (wireEventHandlers): an order's end holds the
	// keeper the order was for.
	eng.orderMgr.KeeperOf = eng.keeperOf
	// Its group's spawns are counted before any is made, so a test can wait
	// until what a call handed off has finished (twiceWorld.settle).
	eng.loops.seen = newSpawnWatch()
	return eng
}

// TestDelivered_ComplexOrderBindsActiveBin: a bin delivered to a producing
// node by a complex order (DeliveryNode blank, the destination only in
// steps_json) binds active_bin_id, and a complex order whose final dropoff is
// elsewhere (a supermarket) does not rebind this node.
//
// Scar: the delivery handler bailed on the empty DeliveryNode, the bin never
// bound, and PLC ticks parked in pending_uop_delta for ever (HK PLN_04).
func TestDelivered_ComplexOrderBindsActiveBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	// Swap mode is irrelevant to the binding fix (handleNodeOrderDelivered keys
	// on order type + destination, not the claim's swap mode); use the default
	// to avoid the press-index paired-node requirement.
	_, nodeID, _, _ := seedProduceNode(t, db, "")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")

	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Complex order whose final dropoff lands at the producing node, with a
	// blank DeliveryNode (as complex orders have) — destination only in steps.
	const binID int64 = 4242
	orderID, err := db.CreateOrder("uuid-cmplx-bind", orders.TypeComplex,
		&nodeID, false, 1, "", "", "PAIRED", protocol.Height{}, true, "WIDGET-A", "", "")
	testutil.MustNoErr(t, err, "create complex order")
	steps := `[{"action":"wait","node":"PAIRED"},{"action":"pickup","node":"PAIRED"},{"action":"dropoff","node":"` + node.CoreNodeName + `"}]`
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(orderID, steps), "set steps")
	bid := binID
	testutil.MustNoErr(t, db.UpdateOrderBinID(orderID, &bid), "set bin id")

	// Core lands the bin at the order's final dropoff (the landing binds), and
	// the delivered that follows only checks; the steps' final dropoff still
	// decides whether the delivered is about this node.
	eng.HandleBinLanded(protocol.BinLanded{BinID: bid, CoreNodeName: node.CoreNodeName, PlacedSeq: 1})
	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID: orderID, OrderType: orders.TypeComplex, ProcessNodeID: &nodeID, BinID: &bid, FromNotice: true,
	}})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Fatalf("complex delivery to producing node: ActiveBinID = %v, want %d (must bind)", rt.ActiveBinID, binID)
	}

	// Removal-shaped complex order (final dropoff = a supermarket, not this
	// node) must NOT rebind — the active bin stays bin 4242.
	const binID2 int64 = 5555
	orderID2, err := db.CreateOrder("uuid-cmplx-removal", orders.TypeComplex,
		&nodeID, false, 1, "", "", node.CoreNodeName, protocol.Height{}, true, "WIDGET-A", "", "")
	testutil.MustNoErr(t, err, "create removal order")
	removalSteps := `[{"action":"pickup","node":"` + node.CoreNodeName + `"},{"action":"dropoff","node":"FILLED-STORAGE"}]`
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(orderID2, removalSteps), "set removal steps")
	bid2 := binID2
	testutil.MustNoErr(t, db.UpdateOrderBinID(orderID2, &bid2), "set removal bin id")

	// Its bin landed at FILLED-STORAGE, a storage slot: Core sends no landing
	// here, and the delivered binds nothing.
	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID: orderID2, OrderType: orders.TypeComplex, ProcessNodeID: &nodeID, BinID: &bid2, FromNotice: true,
	}})

	rt2, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime after removal")
	if rt2.ActiveBinID == nil || *rt2.ActiveBinID != binID {
		t.Errorf("after removal-shaped complex delivery: ActiveBinID = %v, want %d unchanged (removal must NOT rebind)", rt2.ActiveBinID, binID)
	}
}

// TestProduceSwap_FinalizeSendsIngestNoLocalOrder: a swap-mode produce
// finalize mints no local ingest order, and Core still receives the
// manifest-only ingest stamp through the fire-and-forget outbox, at the
// RELEASE, not at the call for parts (the count splits at RELEASE).
func TestProduceSwap_FinalizeSendsIngestNoLocalOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "single_robot")
	eng := testEngine(t, db)

	res, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	if n := countIngestStamps(t, db); n != 0 {
		t.Fatalf("the call for parts queued %d ingest stamp(s), want 0 — the bin keeps filling until RELEASE", n)
	}
	markStaged(t, db, res.Order.ID)
	testutil.MustNoErr(t, eng.ReleaseOrderWithLineside(res.Order.ID, ReleaseDisposition{CalledBy: "test-op"}), "RELEASE")

	// No local ingest order should exist — the swap's complex order carries
	// the bin; the ingest is now only a fire-and-forget manifest stamp.
	all, err := db.ListOrders()
	testutil.MustNoErr(t, err, "list orders")
	for _, o := range all {
		// Literal, not a constant: "ingest" is no longer a declared order type.
		// The guard still matters — a regression would write this string.
		if string(o.OrderType) == "ingest" {
			t.Errorf("swap finalize created local ingest order #%d (phantom should be gone)", o.ID)
		}
	}

	// Core still receives the manifest-only ingest stamp via the outbox.
	msgs, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	stamped := false
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderIngest {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var req protocol.OrderIngestRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "decode ingest payload")
		if req.PayloadCode != "WIDGET-A" {
			t.Errorf("ingest stamp PayloadCode = %q, want WIDGET-A", req.PayloadCode)
		}
		stamped = true
	}
	if !stamped {
		t.Error("expected a manifest-only TypeOrderIngest stamp in the outbox, found none")
	}
}

func TestProduceSequential_RemovalThenBackfill(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "sequential")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	if result.Order == nil {
		t.Fatal("expected a complex removal order")
	}
	if result.Order.OrderType != orders.TypeComplex {
		t.Errorf("OrderType = %q, want %q", result.Order.OrderType, orders.TypeComplex)
	}

	// The call for parts does not split the count: the bin keeps filling
	// until the operator's RELEASE, which finalizes it.
	runtime, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if runtime.RemainingUOPCached != 50 {
		t.Errorf("after the call for parts: RemainingUOP = %d, want 50 unchanged", runtime.RemainingUOPCached)
	}
	if n := countIngestStamps(t, db); n != 0 {
		t.Errorf("the call for parts queued %d ingest stamp(s), want 0", n)
	}
	// Active order should be the complex removal order (Order A)
	if runtime.ActiveOrderID == nil || *runtime.ActiveOrderID != result.Order.ID {
		t.Error("ActiveOrderID should match the removal order")
	}

	// Swap modes create no local ingest order: the swap's complex order
	// carries the bin and the manifest goes fire-and-forget (the outbox stamp
	// is TestProduceSwap_FinalizeSendsIngestNoLocalOrder's).
	allOrders, err := db.ListOrders()
	testutil.MustNoErr(t, err, "list orders")
	for _, o := range allOrders {
		// Literal, not a constant: "ingest" is no longer a declared order type.
		// The guard still matters — a regression would write this string.
		if string(o.OrderType) == "ingest" {
			t.Errorf("swap finalize created a local ingest order #%d (phantom should be gone)", o.ID)
		}
	}
}

func TestProduceSingleRobot_TenStepSwap(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "single_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	if result.Order == nil {
		t.Fatal("expected a complex swap order")
	}
	if result.Order.OrderType != orders.TypeComplex {
		t.Errorf("OrderType = %q, want %q", result.Order.OrderType, orders.TypeComplex)
	}

	// The call for parts does not split the count: the bin keeps filling
	// until the operator's RELEASE, which finalizes it.
	runtime, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if runtime.RemainingUOPCached != 50 {
		t.Errorf("after the call for parts: RemainingUOP = %d, want 50 unchanged", runtime.RemainingUOPCached)
	}
	if n := countIngestStamps(t, db); n != 0 {
		t.Errorf("the call for parts queued %d ingest stamp(s), want 0", n)
	}
}

func TestProduceTwoRobot_BothOrdersCreated(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	if result.OrderA == nil {
		t.Fatal("expected OrderA (fetch-and-stage)")
	}
	if result.OrderB == nil {
		t.Fatal("expected OrderB (remove filled)")
	}
	if result.OrderA.OrderType != orders.TypeComplex {
		t.Errorf("OrderA type = %q, want %q", result.OrderA.OrderType, orders.TypeComplex)
	}
	if result.OrderB.OrderType != orders.TypeComplex {
		t.Errorf("OrderB type = %q, want %q", result.OrderB.OrderType, orders.TypeComplex)
	}
	if result.OrderA.ID == result.OrderB.ID {
		t.Error("OrderA and OrderB should be different orders")
	}

	// Runtime: both order IDs tracked
	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.ActiveOrderID == nil || *runtime.ActiveOrderID != result.OrderA.ID {
		t.Error("ActiveOrderID should be OrderA")
	}
	if runtime.StagedOrderID == nil || *runtime.StagedOrderID != result.OrderB.ID {
		t.Error("StagedOrderID should be OrderB")
	}
	// Fix D: the REQUEST tap must NOT reset the count on two-robot modes —
	// the bin keeps filling until the RELEASE tap, and the release-time
	// manifest is built from this live count.
	if runtime.RemainingUOPCached != 50 {
		t.Errorf("RemainingUOP = %d, want 50 preserved at request (release owns the reset)", runtime.RemainingUOPCached)
	}
}

func TestProduceFinalize_RejectsZeroUOP(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedProduceNode(t, db, "")
	eng := testEngine(t, db)

	// Set UOP to 0 — nothing to finalize
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, 0), "set runtime")

	_, err := eng.RequestProduceSwap(nodeID, 0)
	if err == nil {
		t.Fatal("expected error when RemainingUOP is 0")
	}
}

func TestProduceFinalize_RejectsConsumeNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedProduceNode(t, db, "")
	eng := testEngine(t, db)

	// Override claim to consume role
	_, err := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:      styleID,
		CoreNodeName: "PRODUCE-NODE",
		Role:         "consume",
		SwapMode:     "simple",
		PayloadCode:  "WIDGET-A",
		UOPCapacity:  100,
	})
	testutil.MustNoErr(t, err, "upsert claim")
	_ = processID

	_, err = eng.RequestProduceSwap(nodeID, 0)
	if err == nil {
		t.Fatal("expected error for consume node")
	}
}

// markStaged forces an order directly into the "staged" status, bypassing
// the lifecycle state machine. Used in tests to simulate both robots arriving
// at their wait points without running Core's reply pipeline.
func markStaged(t *testing.T, db *store.DB, orderID int64) {
	t.Helper()
	if err := db.UpdateOrderStatus(orderID, string(orders.StatusStaged)); err != nil {
		t.Fatalf("mark order %d staged: %v", orderID, err)
	}
}

func TestReleaseStagedOrders_BothStaged(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	markStaged(t, db, result.OrderA.ID)
	markStaged(t, db, result.OrderB.ID)

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}), "ReleaseStagedOrders")

	a, err := db.GetOrder(result.OrderA.ID)
	testutil.MustNoErr(t, err, "get OrderA")
	b, err := db.GetOrder(result.OrderB.ID)
	testutil.MustNoErr(t, err, "get OrderB")
	if a.Status != orders.StatusInTransit {
		t.Errorf("OrderA status = %q, want in_transit", a.Status)
	}
	if b.Status != orders.StatusInTransit {
		t.Errorf("OrderB status = %q, want in_transit", b.Status)
	}
}

// TestReleaseStagedOrders_OnlyOneStaged: with Robot B (the lineside robot,
// StagedOrderID slot) staged and Robot A still in a status Core would refuse
// (acknowledged), one click releases only the staged leg. Order A is skipped,
// not flipped to in_transit (release.Releasable is false for acknowledged):
// it holds a release intent, which goes on its node's first wake once it is
// moving or staged (Core's OrderStaged is one such wake).
//
// Scar: the release fanned out on IsTerminal alone and moved Order A to
// in_transit; Core refused it ("invalid_state"), Edge and Core diverged with no
// heal path, and the RELEASE button hid on the Hopkinsville press-index hang.
func TestReleaseStagedOrders_OnlyOneStaged(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	// B at staged (lineside robot parked at the wait point). A at
	// acknowledged — post-dispatch but pre-staged, the state Core refuses with
	// invalid_state and the pre-hop path force-flipped to in_transit.
	markStaged(t, db, result.OrderB.ID)
	testutil.MustNoErr(t, db.UpdateOrderStatus(result.OrderA.ID, string(orders.StatusAcknowledged)), "seed A acknowledged")

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}), "ReleaseStagedOrders")

	a, _ := db.GetOrder(result.OrderA.ID)
	b, _ := db.GetOrder(result.OrderB.ID)
	if b.Status != orders.StatusInTransit {
		t.Errorf("OrderB status = %q, want in_transit (staged leg releases immediately)", b.Status)
	}
	// hop A4-i: A is NOT releasable at Core (acknowledged), so it is skipped and
	// left exactly where it was — never optimistically moved to in_transit. If
	// this fails with a.Status == in_transit, the pre-hop optimistic-flip
	// divergence has returned.
	if a.Status != orders.StatusAcknowledged {
		t.Errorf("OrderA status = %q, want acknowledged unchanged (a leg Core would refuse must be skipped, not force-flipped to in_transit)", a.Status)
	}
}

// TestReleaseStagedOrders_RejectsNonTwoRobot verifies the claim-mode guard:
// even if a node somehow has both ActiveOrderID and StagedOrderID populated,
// ReleaseStagedOrders refuses to release them unless the active claim is
// two_robot. This is defense-in-depth for direct API callers; the UI already
// gates the button on swap_ready.
func TestReleaseStagedOrders_RejectsNonTwoRobot(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, styleID, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	markStaged(t, db, result.OrderA.ID)
	markStaged(t, db, result.OrderB.ID)

	// Flip the claim's swap mode out from under the runtime. Both order IDs
	// remain tracked, but ReleaseStagedOrders should refuse.
	if _, err := upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "PRODUCE-NODE",
		Role:                "produce",
		SwapMode:            "single_robot",
		PayloadCode:         "WIDGET-A",
		UOPCapacity:         100,
		InboundStaging:      "PRODUCE-IN-STAGING",
		OutboundStaging:     "PRODUCE-OUT-STAGING",
		InboundSource:       "EMPTY-STORAGE",
		OutboundDestination: "FILLED-STORAGE",
	}); err != nil {
		t.Fatalf("flip claim swap mode: %v", err)
	}

	if err := eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}); err == nil {
		t.Fatal("expected error when claim swap mode is not two_robot")
	}

	// Neither order should have been released.
	a, _ := db.GetOrder(result.OrderA.ID)
	b, _ := db.GetOrder(result.OrderB.ID)
	if a.Status == orders.StatusInTransit {
		t.Error("OrderA should not have been released when claim is not two_robot")
	}
	if b.Status == orders.StatusInTransit {
		t.Error("OrderB should not have been released when claim is not two_robot")
	}
}

// TestReleaseStagedOrders_Idempotent verifies that a pair click with one leg
// already in_transit (driving to its wait) is not an error: that leg is
// released on its way, and the supply — which sets its bin on the press the
// evac has not lifted yet — holds with an intent until the lift (G7, S5).
func TestReleaseStagedOrders_Idempotent(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	markStaged(t, db, result.OrderA.ID)
	// B already advanced past staged.
	testutil.MustNoErr(t, db.UpdateOrderStatus(result.OrderB.ID, string(orders.StatusInTransit)), "force B in_transit")

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}), "ReleaseStagedOrders should be idempotent on already-released order")

	a, _ := db.GetOrder(result.OrderA.ID)
	if a.Status != orders.StatusStaged || a.ReleaseIntent == "" {
		t.Errorf("OrderA status = %q intent=%q, want staged and holding an intent (waiting for B's lift)", a.Status, a.ReleaseIntent)
	}
}

func TestReleaseStagedOrders_NoTrackedOrders(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	// No finalize called — runtime has no ActiveOrderID/StagedOrderID.
	err := eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{})
	if err == nil {
		t.Fatal("expected error when no orders are tracked on the node")
	}
}

// countIngestStamps counts the TypeOrderIngest rows in the outbox.
func countIngestStamps(t *testing.T, db *store.DB) int {
	t.Helper()
	msgs, err := db.ListPendingOutbox(1000)
	testutil.MustNoErr(t, err, "list outbox")
	n := 0
	for _, m := range msgs {
		if m.MsgType == protocol.TypeOrderIngest {
			n++
		}
	}
	return n
}
