package engine

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// TestBinPickedUp_FlushesAccumulator pins Item 11's flush trigger:
// when the robot picks up the released bin, the inventory delta
// accumulator must flush so any in-flight ticks ship before the
// active claim advances. Without the flush, Edge can lose a tick
// or two recorded between RELEASE PARTIAL and the physical pickup.
func TestBinPickedUp_FlushesAccumulator(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "BPU-FLUSH",
		PayloadCode: "PART-BPU",
		UOPCapacity: 100,
		InitialUOP:  50,
	})

	const binID int64 = 11001
	const orderUUID = "uuid-bpu-flush"
	orderID, err := db.CreateOrder(orderUUID, orders.TypeRetrieve,
		&nodeID, false, 1, "BPU-FLUSH-NODE", "", "", protocol.Height{}, false, "PART-BPU", "", "")
	testutil.MustNoErr(t, err, "create order")
	bid := binID
	_ = db.UpdateOrderBinID(orderID, &bid)
	_ = db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)
	// The released bin is the one bound at the slot: the flush is for what was
	// charged to it, and the pickup finds the seat by the carrier it lifted.
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 50), "seed the released bin")

	eng := testEngine(t, db)
	sink := &flushTrackingSink{fakeDeltaSink: fakeDeltaSink{db: db}}
	eng.SetInventoryDeltaSink(sink)

	// Pre-condition: zero flushes recorded.
	if sink.flushes != 0 {
		t.Fatalf("pre-handler flushes = %d, want 0", sink.flushes)
	}

	eng.HandleBinPickedUp(orderUUID, binID, "BPU-FLUSH-NODE")

	if sink.flushes == 0 {
		t.Errorf("Flush() not called — BinPickedUp must flush the released bin's accumulator")
	}

	// ActiveOrderID is left set: it is the cell-busy pointer the admission
	// guards read, and nulling it here would declare the cell free five steps
	// before the leg is done with it. orderWorksTheCell frees it instead, on
	// terminal or departure.
	rtRt, errRt := db.GetProcessNodeRuntime(nodeID)
	rt := testutil.Must(t, rtRt, errRt, "load node runtime")
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != orderID {
		t.Errorf("ActiveOrderID = %v, want %d — the pickup must not clear the cell-busy pointer",
			rt.ActiveOrderID, orderID)
	}
}

// TestBinPickedUp_HandlesMissingOrder pins the missing-order path:
// when the OrderUUID doesn't match a local order (terminal-order GC,
// cross-station envelope, etc.) the handler logs and returns
// without crashing.
func TestBinPickedUp_HandlesMissingOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	sink := &flushTrackingSink{fakeDeltaSink: fakeDeltaSink{db: db}}
	eng.SetInventoryDeltaSink(sink)

	// No order seeded — handler must early-return cleanly. Location
	// is irrelevant here (the order-lookup early-return fires before
	// the place match); empty string is fine.
	eng.HandleBinPickedUp("uuid-nonexistent", 99999, "")

	// No flush should fire for an unknown order — there's nothing to
	// flush against and the runtime is untouched. The tested path is
	// graceful degradation, not a hard error.
	if sink.flushes != 0 {
		t.Errorf("Flush() called for unknown order: flushes = %d, want 0", sink.flushes)
	}
}

// TestRegression_PartialBackTicksAttributeToReleasedBin: a RELEASE PARTIAL
// leaves the bin at the line, ticks fire, and they all attribute to the
// released bin's BinID until BinPickedUp. The pickup clears the seat's
// active_bin_id, so the next tick finds no bin (binAtNode returns 0) and is
// not charged to a bin that has left the slot.
func TestRegression_PartialBackTicksAttributeToReleasedBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "BPU-PARTIAL",
		PayloadCode: "PART-PB",
		UOPCapacity: 100,
		InitialUOP:  50,
	})
	const binID int64 = 11002
	const orderUUID = "uuid-bpu-partial"
	orderID, err := db.CreateOrder(orderUUID, orders.TypeRetrieve,
		&nodeID, false, 1, "BPU-PARTIAL-NODE", "", "", protocol.Height{}, false, "PART-PB", "", "")
	testutil.MustNoErr(t, err, "create order")
	bid := binID
	_ = db.UpdateOrderBinID(orderID, &bid)
	_ = db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 50), "seed runtime")

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)

	// Phase 1: 2 ticks during the pickup window — both must attribute
	// to the released bin.
	for i := 0; i < 2; i++ {
		eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
			ProcessID: processID, StyleID: styleID, Delta: 4,
		}})
	}
	for _, c := range sink.binCalls {
		if c.BinID != binID {
			t.Errorf("during-window tick attributed to bin=%d, want %d (released bin)", c.BinID, binID)
		}
	}
	preCalls := len(sink.binCalls)
	if preCalls != 2 {
		t.Fatalf("during-window bin calls = %d, want 2", preCalls)
	}

	// Phase 2: BinPickedUp fires.
	eng.HandleBinPickedUp(orderUUID, binID, "BPU-PARTIAL-NODE")

	// A tick after pickup: the seat's active_bin_id is clear, so binAtNode
	// returns 0 and no bin delta fires. No further call against the released
	// bin.
	eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
		ProcessID: processID, StyleID: styleID, Delta: 3,
	}})

	postCalls := len(sink.binCalls) - preCalls
	for _, c := range sink.binCalls[preCalls:] {
		if c.BinID == binID {
			t.Errorf("post-pickup tick attributed to released bin=%d (must not — pickup cleared ActiveOrderID)",
				c.BinID)
		}
	}
	// Acceptable shapes: no bin calls, or calls to a different bin if the
	// runtime advanced; the invariant is no more calls to binID.
	_ = postCalls
}

// TestRegression_TwoRobotSupplyLegSupermarketPickupDoesNotFreezeCache: the
// two-robot supply leg (Order A) picks up the new bin at the supermarket as its
// first step, before the operator's RELEASE. The handler's runtime mutations
// are gated on the pickup's location: a pickup at a node other than this
// consume node's CoreNodeName leaves the runtime alone, so the old bin, still
// in the slot during staging, keeps taking its PLC ticks.
//
// Scar: at Springfield ALN_001 the handler matched ActiveOrderID == orderA.ID
// and nulled the order pointer and active_bin_id, so ticks stopped decrementing
// remaining_uop_cached for the whole staging window and the release prompt
// opened on a count frozen at REQUEST MATERIAL time.
func TestRegression_TwoRobotSupplyLegSupermarketPickupDoesNotFreezeCache(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "TR-FREEZE",
		PayloadCode: "PART-TR",
		UOPCapacity: 1200,
		InitialUOP:  95, // mid-bin — operator hits REQUEST MATERIAL here
	})
	// Promote to two_robot. seedTwoRobotPair sets InboundSource="TR-SOURCE"
	// (the supermarket location Core will name in the BinPickedUp envelope
	// when the supply robot picks up the new bin).
	orderA, _ := seedTwoRobotPair(t, db, nodeID, "uuid-tr-freeze", protocol.SwapModeTwoRobot)

	// Stamp the runtime to match a real mid-cycle state: old bin
	// physically in the slot (active_bin_id set), cache at 95.
	const oldBinID int64 = 700
	bid := oldBinID
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 95), "seed active bin")

	// Pre-condition: old bin bound at the slot, cache=95.
	preRt, errRt := db.GetProcessNodeRuntime(nodeID)
	pre := testutil.Must(t, preRt, errRt, "load node runtime")
	if pre.ActiveBinID == nil || *pre.ActiveBinID != oldBinID {
		t.Fatalf("pre: ActiveBinID = %v, want %d", pre.ActiveBinID, oldBinID)
	}
	if pre.RemainingUOPCached != 95 {
		t.Fatalf("pre: RemainingUOPCached = %d, want 95", pre.RemainingUOPCached)
	}
	if pre.ActiveOrderID == nil || *pre.ActiveOrderID != orderA {
		t.Fatalf("pre: ActiveOrderID = %v, want %d (supply)", pre.ActiveOrderID, orderA)
	}

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)

	// Supply robot's first physical step: pickup at InboundSource
	// (the supermarket). Core publishes BinPickedUp with location set
	// to the source node, NOT the consume node's slot.
	supplyOrder, errOrder := db.GetOrder(orderA)
	supplyOrder = testutil.Must(t, supplyOrder, errOrder, "load supply order")
	const supplyBinID int64 = 800
	eng.HandleBinPickedUp(supplyOrder.UUID, supplyBinID, "TR-SOURCE")

	// Assertion 1 (the fix): runtime is untouched. active_bin_id still
	// points at the old bin; active_order_id still points at the supply
	// order. The old bin stays bound, so PLC ticks below will continue to
	// decrement remaining_uop_cached.
	postRt, errRt := db.GetProcessNodeRuntime(nodeID)
	post := testutil.Must(t, postRt, errRt, "load node runtime")
	if post.ActiveBinID == nil || *post.ActiveBinID != oldBinID {
		t.Errorf("post-supermarket-pickup ActiveBinID = %v, want %d (must stay — old bin physically still in slot)",
			post.ActiveBinID, oldBinID)
	}
	if post.ActiveOrderID == nil || *post.ActiveOrderID != orderA {
		t.Errorf("post-supermarket-pickup ActiveOrderID = %v, want %d (supply leg still in flight)",
			post.ActiveOrderID, orderA)
	}

	// Assertion 2 (the symptom): a PLC tick after the supermarket pickup
	// still decrements remaining_uop_cached. Pre-fix the cache would
	// have stayed at 95 because active_bin_id had been nulled.
	eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
		ProcessID: processID, StyleID: styleID, Delta: 3,
	}})

	afterRt, errRt := db.GetProcessNodeRuntime(nodeID)
	after := testutil.Must(t, afterRt, errRt, "load node runtime")
	if after.RemainingUOPCached != 92 {
		t.Errorf("post-tick RemainingUOPCached = %d, want 92 (95-3) — cache must continue decrementing through the staging window; pre-fix freeze at 95",
			after.RemainingUOPCached)
	}
	_ = processID
	_ = styleID
}

// TestRegression_AbortedEvacPickupClearsActiveBinByIdentity: a bin leaving the
// slot clears the node's active-bin pointer by bin identity, not by the
// active-order ref. In a two-robot swap the evac leg carries the old bin out
// but is usually not the runtime's ActiveOrderID, and a changeover abort
// (cancelProcessChangeover) nulls the order ref entirely. After the pickup of
// the active bin at the slot, active_bin_id is nil, so the next ticks are
// logged, not charged to the departed bin.
//
// Scar: an order-gated clear missed a departed carrier at Springfield: a bin
// left mid-swap, active_bin_id kept naming it, and consume ticks drained it
// while it sat in the supermarket.
func TestRegression_AbortedEvacPickupClearsActiveBinByIdentity(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "ABORT-EVAC",
		PayloadCode: "PART-AE",
		UOPCapacity: 120,
		InitialUOP:  60,
	})

	const oldBinID int64 = 1818
	bid := oldBinID
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 60), "seed active bin")
	// Post-changeover-cancel state: the active-ORDER ref was nulled by
	// cancelProcessChangeover, but the active-BIN pointer still points at the
	// old bin.
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, nil, nil), "null active order (cancel)")

	// The evac order that carries the old bin out, tied to this node.
	const evacUUID = "uuid-abort-evac"
	evacID, err := db.CreateOrder(evacUUID, orders.TypeRetrieve,
		&nodeID, false, 1, "ABORT-EVAC-NODE", "", "", protocol.Height{}, false, "PART-AE", "", "")
	testutil.MustNoErr(t, err, "create evac order")
	_ = db.UpdateOrderBinID(evacID, &bid)

	preRt, errRt := db.GetProcessNodeRuntime(nodeID)
	pre := testutil.Must(t, preRt, errRt, "load node runtime")
	if pre.ActiveBinID == nil || *pre.ActiveBinID != oldBinID {
		t.Fatalf("pre: ActiveBinID = %v, want %d", pre.ActiveBinID, oldBinID)
	}
	if pre.ActiveOrderID != nil {
		t.Fatalf("pre: ActiveOrderID = %v, want nil (cancel nulled it)", pre.ActiveOrderID)
	}

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)

	// Evac robot picks up the old bin AT the node's slot.
	eng.HandleBinPickedUp(evacUUID, oldBinID, "ABORT-EVAC-NODE")

	// Fix: active_bin_id cleared because the bin that left IS the active bin,
	// even though ActiveOrderID didn't match (it was nil).
	postRt, errRt := db.GetProcessNodeRuntime(nodeID)
	post := testutil.Must(t, postRt, errRt, "load node runtime")
	if post.ActiveBinID != nil {
		t.Errorf("post-pickup ActiveBinID = %v, want nil (departed bin must unbind by identity through an abort)",
			post.ActiveBinID)
	}

	// Symptom guard: a PLC tick now must be HELD, not charged to the departed
	// bin. The pickup zeroed the count with the departure (it was the departed
	// bin's), so the held tick lands in pending and the cached count stays 0.
	// Pre-fix the count would have drained from 60 against a bin that was gone.
	eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
		ProcessID: processID, StyleID: styleID, Delta: 5,
	}})
	afterRt, errRt := db.GetProcessNodeRuntime(nodeID)
	after := testutil.Must(t, afterRt, errRt, "load node runtime")
	if after.RemainingUOPCached != 0 {
		t.Errorf("post-tick RemainingUOPCached = %d, want 0 (pickup zeroed the departed bin's count; the tick is held in pending, not charged)",
			after.RemainingUOPCached)
	}
	if s := seatDrawn(t, eng, nodeID); after.PendingUOPDelta != 0 || s.logged != 5 {
		t.Errorf("post-tick hold %d, logged %d; want no hold and 5 logged (no cart stands there, decision 55)",
			after.PendingUOPDelta, s.logged)
	}
}

// landOnPickupFlush is the fake sink with a cart landing at the seat during
// the pickup's flush: after leaveSeatAtLift's read of the seat, before its
// leave.
type landOnPickupFlush struct {
	*fakeDeltaSink
	land func() error
}

func (s *landOnPickupFlush) OnBinPickedUp(nodeID *int64) error {
	if err := s.land(); err != nil {
		return err
	}
	return s.fakeDeltaSink.OnBinPickedUp(nodeID)
}

// TestBinPickedUp_ACartLandedSinceTheReadIsNotLeft: the pickup lets go only
// of the cart it read bound and Core lifted. The seat read 1818; 1819 lands
// at 40 during the pickup's flush. The leave writes nothing: 1819 keeps its
// seat and count, and the seat records no departure.
func TestBinPickedUp_ACartLandedSinceTheReadIsNotLeft(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "LIFT-LAND", PayloadCode: "PART-LL", UOPCapacity: 120, InitialUOP: 60})
	const lifted, landed int64 = 1818, 1819
	bid := lifted
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, &bid, 60), "seat the lifted cart")
	const evac = "uuid-lift-land"
	evacID, err := db.CreateOrder(evac, orders.TypeRetrieve,
		&nodeID, false, 1, "LIFT-LAND-NODE", "", "", protocol.Height{}, false, "PART-LL", "", "")
	testutil.MustNoErr(t, err, "create the evac")
	testutil.MustNoErr(t, db.UpdateOrderBinID(evacID, &bid), "the evac carries the lifted cart")

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.SetInventoryDeltaSink(&landOnPickupFlush{fakeDeltaSink: &fakeDeltaSink{db: db}, land: func() error {
		b := landed
		return db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, 1, 40)
	}})
	beforeRt, errRt := db.GetProcessNodeRuntime(nodeID)
	before := testutil.Must(t, beforeRt, errRt, "read the seat")

	eng.HandleBinPickedUp(evac, lifted, "LIFT-LAND-NODE")

	afterRt, errRt := db.GetProcessNodeRuntime(nodeID)
	after := testutil.Must(t, afterRt, errRt, "read the seat")
	if after.ActiveBinID == nil || *after.ActiveBinID != landed || after.RemainingUOPCached != 40 {
		t.Errorf("the seat holds %s at %d, want %d at 40: the pickup was for %d",
			binIDText(after.ActiveBinID), after.RemainingUOPCached, landed, lifted)
	}
	if after.LinesideSource != before.LinesideSource {
		t.Errorf("the seat's identity source moved from %q to %q: a refused leave records no departure",
			before.LinesideSource, after.LinesideSource)
	}
}

// TestBinPickedUp_ALatePickupDoesNotClearAReturnedCart: a pickup ends only the
// stay its lift ended. Bin 1830 lands at stamp 100, is lifted (stamp 101,
// generation 2) and lands back at the same seat at 35 (stamp 102) before the
// lift's pickup arrives. The seat keeps the returned cart, its count and its
// stamp, and the refusal is one line naming the cart still seated. Both
// landings go through the real door, so placed_seq is what a landing wrote.
func TestBinPickedUp_ALatePickupDoesNotClearAReturnedCart(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "LATE", "PART-LATE", 100)
	const bin = int64(1830)
	const uuid = "uuid-late-lift"
	_, err := db.CreateOrder(uuid, orders.TypeRetrieve, &nodeID, false, 1, "LATE-NODE", "", "",
		protocol.Height{}, false, "PART-LATE", "", "")
	testutil.MustNoErr(t, err, "the order that lifts the cart")
	land := func(count int, epoch, seq int64) {
		eng.HandleBinLanded(protocol.BinLanded{BinID: bin, CoreNodeName: "LATE-NODE", Count: count, Epoch: epoch,
			PayloadCode: "PART-LATE", PayloadKnown: true, PlacedSeq: seq})
	}
	land(40, 1, 100)
	land(35, 2, 102) // the return, its landing ahead of the lift's pickup
	buf := captureLog(t)

	eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: uuid, BinID: bin, Location: "LATE-NODE",
		PickedUpAt: time.Now(), Epoch: 2, PlacedSeq: 101})

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != bin || rt.RemainingUOPCached != 35 || rt.ActiveBinEpoch != 2 {
		t.Errorf("the seat holds %s at %d (generation %d), want bin %d at 35 (generation 2): "+
			"the pickup was for the lift before the cart came back", binIDText(rt.ActiveBinID),
			rt.RemainingUOPCached, rt.ActiveBinEpoch, bin)
	}
	var seq int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT placed_seq FROM process_node_runtime_states WHERE process_node_id=?`,
		nodeID).Scan(&seq), "read the seat's stamp")
	if seq != 102 {
		t.Errorf("the seat's stamp is %d, want 102, the return's landing", seq)
	}
	got := buf.String()
	want := "cart write refused: pickup's leave at node LATE-NODE was for bin 1830 placed at or before 101; " +
		"the seat holds bin 1830 epoch 2"
	if strings.Count(got, "cart write refused:") != 1 || !strings.Contains(got, want) {
		t.Errorf("the late pickup logged %q, want one refused-write line containing %q", got, want)
	}
}

// TestRegression_BinPickedUpAtRemoteLocationIsIgnored is the broader
// invariant: regardless of swap mode, a BinPickedUp event whose
// Location does not match the consume node's CoreNodeName must not
// touch runtime. Covers single_robot, two_robot, two_robot_press_index,
// and simple-move (all of which have at least one pickup at a remote
// source). Pre-fix any of those would have nulled active_bin_id /
// active_order_id and frozen the cache for the duration of the order.
func TestRegression_BinPickedUpAtRemoteLocationIsIgnored(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "REMOTE-IGN",
		PayloadCode: "PART-RI",
		UOPCapacity: 1200,
		InitialUOP:  500,
	})
	orderA, _ := seedTwoRobotPair(t, db, nodeID, "uuid-remote-ign", protocol.SwapModeTwoRobot)

	const oldBinID int64 = 900
	bid := oldBinID
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 500), "seed active bin")

	eng := testEngine(t, db)
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)

	supplyOrder, errOrder := db.GetOrder(orderA)
	supplyOrder = testutil.Must(t, supplyOrder, errOrder, "load supply order")

	// Hit every remote pickup location a supply leg can fire from:
	// the source supermarket and the inbound staging buffer. None
	// should touch runtime.
	for _, location := range []string{"TR-SOURCE", "TR-STAGING"} {
		eng.HandleBinPickedUp(supplyOrder.UUID, 1, location)
		rtRt, errRt := db.GetProcessNodeRuntime(nodeID)
		rt := testutil.Must(t, rtRt, errRt, "load node runtime")
		if rt.ActiveBinID == nil || *rt.ActiveBinID != oldBinID {
			t.Errorf("location=%q: ActiveBinID = %v, want %d (remote pickup must not touch runtime)",
				location, rt.ActiveBinID, oldBinID)
		}
		if rt.ActiveOrderID == nil || *rt.ActiveOrderID != orderA {
			t.Errorf("location=%q: ActiveOrderID = %v, want %d (remote pickup must not touch runtime)",
				location, rt.ActiveOrderID, orderA)
		}
	}

	// Sink should not have been touched (no flush from remote pickups).
	if sink.flushCount > 0 {
		t.Errorf("remote pickups triggered %d flushes, want 0", sink.flushCount)
	}
}

// TestRegression_BinPickedUpEmptyLocationFailsClosed pins the
// place match's fail-closed rule (pickupLocationIs). Pre-inversion the gate failed OPEN on
// empty Location — re-introducing the Springfield bug any time
// Core's wiring_block_completed.go failed to populate ev.Location.
// Post-inversion empty Location is treated as "couldn't verify,
// skip for safety."
func TestRegression_BinPickedUpEmptyLocationFailsClosed(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "EMPTY-LOC",
		PayloadCode: "PART-EL",
		UOPCapacity: 100,
		InitialUOP:  50,
	})

	const binID int64 = 12001
	bid := binID
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bid, 50), "seed active bin")

	const orderUUID = "uuid-empty-loc"
	orderID, err := db.CreateOrder(orderUUID, orders.TypeRetrieve,
		&nodeID, false, 1, "EMPTY-LOC-NODE", "", "", protocol.Height{}, false, "PART-EL", "", "")
	testutil.MustNoErr(t, err, "create order")
	_ = db.UpdateOrderBinID(orderID, &bid)
	_ = db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)

	eng := testEngine(t, db)
	sink := &flushTrackingSink{fakeDeltaSink: fakeDeltaSink{db: db}}
	eng.SetInventoryDeltaSink(sink)

	// Empty Location: gate must fail closed and skip all side effects.
	eng.HandleBinPickedUp(orderUUID, binID, "")

	// Runtime must be untouched — active state stays pinned.
	rtRt, errRt := db.GetProcessNodeRuntime(nodeID)
	rt := testutil.Must(t, rtRt, errRt, "load node runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Errorf("ActiveBinID = %v, want %d (empty-Location must not clear active state)", rt.ActiveBinID, binID)
	}
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != orderID {
		t.Errorf("ActiveOrderID = %v, want %d (empty-Location must not clear active state)", rt.ActiveOrderID, orderID)
	}
	if sink.flushes != 0 {
		t.Errorf("Flush() fired on empty-Location BinPickedUp: flushes = %d, want 0", sink.flushes)
	}
}

// TestRegression_BinPickedUpWhitespaceLocationMatches pins the
// defensive TrimSpace in the gate. The canonical write path trims
// (store/processes/processes.go) but Core's RDS-driven Location
// does not normalize. A stray space on either side must still
// match the at-slot path (gate fail-open on whitespace would
// re-introduce the Springfield class on a different trigger).
func TestRegression_BinPickedUpWhitespaceLocationMatches(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix:      "WS-LOC",
		PayloadCode: "PART-WS",
		UOPCapacity: 100,
		InitialUOP:  50,
	})
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, 50), "seed runtime")

	const binID int64 = 12002
	const orderUUID = "uuid-ws-loc"
	orderID, err := db.CreateOrder(orderUUID, orders.TypeRetrieve,
		&nodeID, false, 1, "WS-LOC-NODE", "", "", protocol.Height{}, false, "PART-WS", "", "")
	testutil.MustNoErr(t, err, "create order")
	bid := binID
	_ = db.UpdateOrderBinID(orderID, &bid)
	_ = db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil)
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &bid), "bind active bin")

	eng := testEngine(t, db)
	sink := &flushTrackingSink{fakeDeltaSink: fakeDeltaSink{db: db}}
	eng.SetInventoryDeltaSink(sink)

	// Location has stray whitespace; gate trims both sides at compare
	// time and the at-slot path fires normally.
	eng.HandleBinPickedUp(orderUUID, binID, " WS-LOC-NODE ")

	if sink.flushes == 0 {
		t.Errorf("Flush() not called on whitespace-padded Location — defensive TrimSpace should make the gate pass")
	}
	// The at-slot side effect is the BIN pointer, not the order pointer: the bin
	// physically left, and ticks must stop charging it. ActiveOrderID stays set
	// — it is the cell-busy pointer, and it is orderWorksTheCell's to release.
	rtRt, errRt := db.GetProcessNodeRuntime(nodeID)
	rt := testutil.Must(t, rtRt, errRt, "load node runtime")
	if rt.ActiveBinID != nil {
		t.Errorf("ActiveBinID = %v, want nil (the bin left the slot; the at-slot path must clear it)", rt.ActiveBinID)
	}
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != orderID {
		t.Errorf("ActiveOrderID = %v, want %d — the pickup must not clear the cell-busy pointer",
			rt.ActiveOrderID, orderID)
	}
}

// stopOnTheWay seeds the Hopkinsville shape: one process with a line seat
// (PLN_03's part, HK-LINE) and the press's back position (PLN_02's part,
// HK-BACK), which a swap's supply leg for the line stops at on its way. The
// line seat holds the old carrier (bin 1, seedConsumeNode's default) and the
// back position holds the leg's empty (bin 8), as the landing there left it.
func stopOnTheWay(t *testing.T) (eng *Engine, processID, lineID, backID int64) {
	t.Helper()
	db := testEngineDB(t)
	processID, lineID, _, _ = seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "HK-LINE", PayloadCode: "PART-HK", UOPCapacity: 100, InitialUOP: 50,
	})
	backID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "HK-BACK", Code: "HKB", Name: "HK Back", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "the back position")
	eng = testEngine(t, db)
	return eng, processID, lineID, backID
}

// TestBinPickedUp_LeavesTheSeatWhereTheCarrierWasLifted pins how the pickup
// finds its seat: by the place of the lift and the carrier lifted, as the
// landing does, never by the order's own node. Each row lifts at a place and
// names a carrier; the seats that must let go are named, and every other seat
// must keep what it holds.
func TestBinPickedUp_LeavesTheSeatWhereTheCarrierWasLifted(t *testing.T) {
	t.Parallel()
	const lineBin, backBin int64 = 1, 8
	for _, row := range []struct {
		name      string
		noNode    bool // the lifting order names no process node (threshold replenishment)
		at        string
		bin       int64
		wantLine  int64 // 0 = the seat let go
		wantBack  int64
		rationale string
	}{
		{name: "a stop on the way: the leg's order is the line's", at: "HK-BACK", bin: backBin,
			wantLine: lineBin, wantBack: 0,
			rationale: "the carrier left the back position; the order ending at the line does not make it the line's lift"},
		{name: "an order with no process node", noNode: true, at: "HK-BACK", bin: backBin,
			wantLine: lineBin, wantBack: 0,
			rationale: "what a seat holds is a fact about the place, not about whose order lifted it"},
		{name: "another carrier at the same place", at: "HK-BACK", bin: 999,
			wantLine: lineBin, wantBack: backBin,
			rationale: "a seat lets go only of the carrier lifted from it"},
		{name: "the seat's carrier, lifted at another place", at: "HK-LINE-NODE", bin: backBin,
			wantLine: lineBin, wantBack: backBin,
			rationale: "the line holds another carrier, and the back position is not where the lift was: " +
				"a record at another place is ended by the lift there, not guessed at here"},
		{name: "a lift at a place with no seat", at: "MARKET", bin: backBin,
			wantLine: lineBin, wantBack: backBin,
			rationale: "the supermarket pickup a supply leg starts with touches no seat (Springfield 2026-05-18)"},
		{name: "an empty location", at: "", bin: backBin,
			wantLine: lineBin, wantBack: backBin,
			rationale: "a pickup Core could not place matches no seat (fails closed)"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			eng, _, lineID, backID := stopOnTheWay(t)
			db := eng.db
			b := backBin
			_, err := db.EnsureProcessNodeRuntime(backID)
			testutil.MustNoErr(t, err, "the back position's runtime")
			testutil.MustNoErr(t, seatCart(db, backID, &b), "the empty waiting at the back position")

			nodeID := &lineID
			if row.noNode {
				nodeID = nil
			}
			const uuid = "uuid-stop-on-the-way"
			_, err = db.CreateOrder(uuid, orders.TypeRetrieve, nodeID, true, 1, "HK-LINE-NODE", "", "",
				protocol.Height{}, false, "PART-HK", "", "")
			testutil.MustNoErr(t, err, "the supply leg")

			eng.HandleBinPickedUp(uuid, row.bin, row.at)

			for _, seat := range []struct {
				name string
				id   int64
				want int64
			}{{"line", lineID, row.wantLine}, {"back position", backID, row.wantBack}} {
				rt := runtimeOf(t, eng, seat.id)
				switch {
				case seat.want == 0 && rt.ActiveBinID != nil:
					t.Errorf("%s still holds bin %d after the lift, want it let go: %s", seat.name, *rt.ActiveBinID, row.rationale)
				case seat.want != 0 && (rt.ActiveBinID == nil || *rt.ActiveBinID != seat.want):
					t.Errorf("%s holds %v after the lift, want bin %d: %s", seat.name, rt.ActiveBinID, seat.want, row.rationale)
				}
			}
		})
	}
}

// TestBinPickedUp_AClaimantWithoutTheOrderLeavesItsSeatByPlace: Core tells
// every station claiming the seat a cart left, and most do not hold the
// lifting order. Such a station lets go of its seat at the place of the lift
// only while it holds the lifted cart bound at a stamp not newer than the
// lift's; anything else writes only the seats' told stamp, one write statement
// (tellSeats). A pickup with no stamp comes from an older Core, which
// tells the order's station alone: a station without the order drops it, as it
// always has. Each row lands one cart at the seat through the real landing door
// (stamp seatedAt), then hands this station a pickup for an order it does not
// hold.
func TestBinPickedUp_AClaimantWithoutTheOrderLeavesItsSeatByPlace(t *testing.T) {
	t.Parallel()
	const lifted, other int64 = 1840, 1841
	generationAt := map[int64]int64{100: 1, 102: 2} // the lift (stamp 101) began generation 2
	for _, row := range []struct {
		name      string
		seated    int64
		seatedAt  int64 // the landing's stamp: 100 before the lift (generation 1), 102 after it (generation 2)
		at        string
		stamp     int64 // the pickup's PlacedSeq; 0 is an older Core's
		leaves    bool
		rationale string
	}{
		{name: "the seat holds the lifted cart", seated: lifted, seatedAt: 100, at: "CLM-NODE", stamp: 101, leaves: true,
			rationale: "the cart left this station's seat, whoever's order lifted it"},
		{name: "the seat holds another cart", seated: other, seatedAt: 100, at: "CLM-NODE", stamp: 101,
			rationale: "a seat lets go only of the cart lifted from it"},
		{name: "the lifted cart came back since", seated: lifted, seatedAt: 102, at: "CLM-NODE", stamp: 101,
			rationale: "the seat was bound after the lift: the return's stay is not the one the lift ended"},
		{name: "a lift at another place", seated: lifted, seatedAt: 100, at: "MARKET", stamp: 101,
			rationale: "the seat at the lift's place is the only one a pickup ends"},
		{name: "an older Core's pickup, with no stamp", seated: lifted, seatedAt: 100, at: "CLM-NODE",
			rationale: "an older Core addresses the pickup to the order's station; a station without the order drops it"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			eng := testEngine(t, db)
			_, nodeID, _, _ := emptySeat(t, eng, "CLM", "PART-CLM", 100)
			eng.HandleBinLanded(protocol.BinLanded{BinID: row.seated, CoreNodeName: "CLM-NODE", Count: 40,
				Epoch: generationAt[row.seatedAt], PayloadCode: "PART-CLM", PayloadKnown: true, PlacedSeq: row.seatedAt})
			before := runtimeOf(t, eng, nodeID)
			counter.Reset()

			eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "uuid-of-another-station", BinID: lifted,
				Location: row.at, PickedUpAt: time.Now(), Epoch: 2, PlacedSeq: row.stamp})

			writes := counter.Writes()
			rt := runtimeOf(t, eng, nodeID)
			switch {
			case row.leaves && (rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 ||
				rt.LinesideSource != string(domain.CarrierDeparted)):
				t.Errorf("the seat holds %s at %d (identity from %q), want none, its count zeroed and the cart "+
					"recorded as departed: %s", binIDText(rt.ActiveBinID), rt.RemainingUOPCached, rt.LinesideSource, row.rationale)
			case !row.leaves && (rt.ActiveBinID == nil || *rt.ActiveBinID != row.seated || rt.RemainingUOPCached != 40 ||
				rt.LinesideSource != before.LinesideSource):
				t.Errorf("the seat holds %s at %d (identity from %q), want bin %d at 40 as it stood (from %q): %s",
					binIDText(rt.ActiveBinID), rt.RemainingUOPCached, rt.LinesideSource, row.seated,
					before.LinesideSource, row.rationale)
			}
			if !row.leaves && row.seated != lifted && writes != 1 {
				t.Errorf("the pickup sent %d write statements to a station whose seat holds another cart, want one: "+
					"the told stamp of the seats at the lift's place", writes)
			}
		})
	}
}

// TestRegression_ASwapsStopAtTheBackPositionLeavesItEmpty replays it through
// the real landing and pickup doors: a swap's empty for the line (PLN_03)
// landed at the press's back position (PLN_02) to wait, was lifted there and
// landed at the line. After the lift the back position reads empty to the
// planner, which plans a plain delivery (pressHasVacantPosition).
//
// Scar: the pickup found its seat by order, so a carrier set down at a stop on
// its way was bound there and never let go. At Hopkinsville a swap's empties
// waited at a press's back positions on their way to the fronts; both stayed
// recorded at both places, and the next changeover asked Core to lift carriers
// Core knew were not there.
func TestRegression_ASwapsStopAtTheBackPositionLeavesItEmpty(t *testing.T) {
	t.Parallel()
	eng, processID, lineID, backID := stopOnTheWay(t)
	db := eng.db
	const empty int64 = 8
	const uuid = "uuid-hk-swap-supply"
	_, err := db.CreateOrder(uuid, orders.TypeRetrieve, &lineID, true, 1, "HK-LINE-NODE", "", "",
		protocol.Height{}, false, "PART-HK", "", "")
	testutil.MustNoErr(t, err, "the swap's supply leg")
	// The line's old carrier has gone with the evac before the empty comes on.
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(lineID, nil), "the evac lifted the old carrier")

	eng.HandleBinLanded(protocol.BinLanded{BinID: empty, CoreNodeName: "HK-BACK", Epoch: 1, OrderUUID: uuid, PlacedSeq: 100})
	if rt := runtimeOf(t, eng, backID); rt.ActiveBinID == nil || *rt.ActiveBinID != empty {
		t.Fatalf("the landing at the back position bound %v, want bin %d — the replay needs the stop recorded", rt.ActiveBinID, empty)
	}
	eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: uuid, BinID: empty, Location: "HK-BACK", Epoch: 2})
	eng.HandleBinLanded(protocol.BinLanded{BinID: empty, CoreNodeName: "HK-LINE-NODE", Epoch: 2, OrderUUID: uuid, PlacedSeq: 101})

	if rt := runtimeOf(t, eng, backID); rt.ActiveBinID != nil {
		t.Errorf("the back position still names bin %d after the carrier was lifted there and landed at the line", *rt.ActiveBinID)
	}
	if rt := runtimeOf(t, eng, lineID); rt.ActiveBinID == nil || *rt.ActiveBinID != empty {
		t.Errorf("the line holds %v, want bin %d — the carrier landed there", rt.ActiveBinID, empty)
	}
	if seat := eng.nodeStateAt(processID)("HK-BACK").Seat; seat != SeatEmpty {
		t.Errorf("the planner reads the back position as %v, want SeatEmpty — an occupied read is what planned "+
			"the pickup of a carrier that was not there", seat)
	}
}
