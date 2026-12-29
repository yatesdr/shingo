package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
)

// carrier_left_test.go — the carrier left, so its identity left with it, at
// every door that says so.
//
// These drive the DOORS (the handlers and engine paths that null
// active_bin_id), not a verb, so they hold whichever layer the departure's
// identity write lives in. Each door starts from a bound carrier whose
// resident identity Core's delivery envelope named, and must end with the
// slot empty, the count zero, and the identity cleared as a departure:
// lineside_payload_code '', known false, source 'departed'.

const carrierLeftBin int64 = 31007

// seedCarrierAtSlot binds a carrier with a known resident identity at a fresh
// consume node, and returns the node's id and core name.
func seedCarrierAtSlot(t *testing.T, db *store.DB, prefix string) (nodeID, claimID int64, core string) {
	t.Helper()
	_, nodeID, _, claimID = seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: prefix, PayloadCode: "PART-CL", UOPCapacity: 100, InitialUOP: 50,
	})
	bid := carrierLeftBin
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, &bid, 50), "bind the carrier")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-CL", true, "delivery"),
		"seat the resident identity, as Core's delivery envelope does")
	return nodeID, claimID, prefix + "-NODE"
}

func assertCarrierLeft(t *testing.T, db *store.DB, nodeID int64, door string) {
	t.Helper()
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("%s: read runtime: %v", door, err)
	}
	if rt.ActiveBinID != nil {
		t.Errorf("%s: active_bin_id = %d, want nil — the carrier left", door, *rt.ActiveBinID)
	}
	if rt.RemainingUOPCached != 0 {
		t.Errorf("%s: remaining_uop_cached = %d, want 0 — the count goes with the carrier", door, rt.RemainingUOPCached)
	}
	if rt.LinesidePayloadCode != "" || rt.LinesidePayloadKnown || rt.LinesideSource != string("departed") {
		t.Errorf("%s: identity code=%q known=%v source=%q, want '' / false / departed — the carrier's "+
			"identity must leave with the carrier, or the next occupant inherits it",
			door, rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
	}
}

// TestCarrierLeft_EveryDoorClearsTheIdentity walks the doors a carrier leaves
// by: the admin-Move release announcement, the bin pickup, the cancel
// reconcile's confirmed-empty arm, and the produce finalize reset. Order B's
// completion (applyOrderBSimple) calls the same verb as the produce reset and
// is covered by its own completion tests' pointer assertions.
func TestCarrierLeft_EveryDoorClearsTheIdentity(t *testing.T) {
	t.Parallel()

	t.Run("uop adjustment released", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, core := seedCarrierAtSlot(t, db, "CL-REL")
		eng := testEngine(t, db)
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{CoreNodeName: core, BinID: carrierLeftBin, Released: true})
		assertCarrierLeft(t, db, nodeID, "released")
	})

	t.Run("bin picked up", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, core := seedCarrierAtSlot(t, db, "CL-PICK")
		bid := carrierLeftBin
		orderID, err := db.CreateOrder("uuid-cl-pick", orders.TypeRetrieve,
			&nodeID, false, 1, core, "", "", protocol.Height{}, false, "PART-CL", "", "")
		testutil.MustNoErr(t, err, "create order")
		testutil.MustNoErr(t, db.UpdateOrderBinID(orderID, &bid), "order bin")
		eng := testEngine(t, db)
		eng.HandleBinPickedUp("uuid-cl-pick", carrierLeftBin, core)
		assertCarrierLeft(t, db, nodeID, "pickup")
	})

	t.Run("cancel reconcile confirmed empty", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, _ := seedCarrierAtSlot(t, db, "CL-CAN")
		eng := testEngine(t, db)
		eng.setAskKinds([]string{protocol.AskReseat})
		eng.reconcileActiveBinAfterCancel(nodeID)
		// Core: nothing physically at the node (the reseat answers not landed).
		answerReseats(t, eng, func(string) *protocol.BinLanded { return nil })
		assertCarrierLeft(t, db, nodeID, "cancel reconcile")
	})

	t.Run("produce finalize at release", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, core := seedCarrierAtSlot(t, db, "CL-PROD")
		orderID, err := db.CreateOrder("uuid-cl-prod", orders.TypeComplex,
			&nodeID, false, 1, core, "", "", protocol.Height{}, false, "PART-CL", "", "")
		testutil.MustNoErr(t, err, "create departing order")
		departing, err := db.GetOrder(orderID)
		testutil.MustNoErr(t, err, "read departing order")
		node, err := db.GetProcessNode(nodeID)
		testutil.MustNoErr(t, err, "read node")
		eng := testEngine(t, db)
		testutil.MustNoErr(t, eng.finalizeDepartingProduce(node, departing, finalizeBy{}), "finalize")
		assertCarrierLeft(t, db, nodeID, "produce finalize")
	})
}

// bindOnFlush is the fake sink with a cart binding at the seat during a
// flush: inside finalizeDepartingProduce, after its read of the seat under the
// count lock and before its clear.
type bindOnFlush struct {
	*fakeDeltaSink
	bind func()
}

func (s *bindOnFlush) Flush() {
	s.bind()
	s.fakeDeltaSink.Flush()
}

// TestCarrierLeft_TheProduceReleaseLeavesOnlyTheCartItRead: the produce
// release's clear lets go of the cart its ingest declared, the one it read
// under the count lock. A cart bound since (at 40, during the release's flush)
// keeps its seat, its count and its identity.
func TestCarrierLeft_TheProduceReleaseLeavesOnlyTheCartItRead(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, claimID, core := seedCarrierAtSlot(t, db, "CL-PROD-B")
	orderID, err := db.CreateOrder("uuid-cl-prod-b", orders.TypeComplex,
		&nodeID, false, 1, core, "", "", protocol.Height{}, false, "PART-CL", "", "")
	testutil.MustNoErr(t, err, "create departing order")
	departing, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "read departing order")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read node")
	eng := testEngine(t, db)
	const landed = carrierLeftBin + 3
	eng.SetInventoryDeltaSink(&bindOnFlush{fakeDeltaSink: &fakeDeltaSink{db: db}, bind: func() {
		b := landed
		if err := db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, 1, 40); err != nil {
			t.Errorf("bind %d: %v", landed, err)
		}
	}})
	testutil.MustNoErr(t, eng.finalizeDepartingProduce(node, departing, finalizeBy{}), "finalize")
	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != landed || rt.RemainingUOPCached != 40 {
		t.Errorf("the seat holds %s at %d, want %d at 40: the release read %d",
			binIDText(rt.ActiveBinID), rt.RemainingUOPCached, landed, carrierLeftBin)
	}
	if rt.LinesideSource == "departed" {
		t.Errorf("the seat records a departure for a cart that did not leave")
	}
}

// TestCarrierBound_ByAdjustmentIsTheClaimsPartAssumed pins the bind arms' identity: a
// carrier bound by Core's announcement (admin Move onto the node, or a count
// correction binding a staged carrier) arrives with no payload on the
// envelope, so the slot records the claim's part assumed, not known (decision
// 57) — never the previous occupant's.
func TestCarrierBound_ByAdjustmentIsTheClaimsPartAssumed(t *testing.T) {
	t.Parallel()

	t.Run("bound by admin move", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, core := seedCarrierAtSlot(t, db, "CB-MOVE")
		eng := testEngine(t, db)
		eng.HandleBinLanded(protocol.BinLanded{
			BinID:        31008,
			CoreNodeName: core,
			Count:        60,
			Epoch:        3,
			PlacedSeq:    testPlacedSeq.Add(1),
		})
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read runtime")
		if rt.ActiveBinID == nil || *rt.ActiveBinID != 31008 || rt.RemainingUOPCached != 60 {
			t.Fatalf("bind: active_bin_id=%v remaining=%d, want 31008/60", rt.ActiveBinID, rt.RemainingUOPCached)
		}
		if rt.LinesidePayloadCode != "PART-CL" || rt.LinesidePayloadKnown || rt.LinesideSource != "assumed" {
			t.Errorf("bind recorded code=%q known=%v from %q, want the claim's PART-CL assumed: the previous occupant's known identity is a "+
				"confident wrong answer about this one", rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
		}
	})

	t.Run("bound by count correction", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID, _, core := seedCarrierAtSlot(t, db, "CB-CORR")
		// The slot is empty (the carrier left) but still says PART-CL: the
		// staged-bind arm must not keep it.
		testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "empty the slot")
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-CL", true, "delivery"),
			"stale identity")
		eng := testEngine(t, db)
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{
			CoreNodeName: core, BinID: 31009, NewRemaining: 40, Epoch: 2, Actor: "operator:test",
		})
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read runtime")
		if rt.ActiveBinID == nil || *rt.ActiveBinID != 31009 {
			t.Fatalf("correction did not bind the staged carrier: active_bin_id=%v", rt.ActiveBinID)
		}
		if rt.LinesidePayloadCode != "PART-CL" || rt.LinesidePayloadKnown || rt.LinesideSource != "assumed" {
			t.Errorf("correction bind recorded code=%q known=%v from %q, want the claim's PART-CL assumed",
				rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
		}
	})
}

// TestPullbackAutoClear_TheCarrierStaysKnownEmpty pins the clear-in-place
// identity: the market pullback's auto-clear zeroes the delivered carrier
// through Core and the carrier stays at the window, so it is not a departure
// — it is known-empty, said by the operator whose clear it was (the same
// answer operator_bin_ops.go's CLEAR records).
func TestPullbackAutoClear_TheCarrierStaysKnownEmpty(t *testing.T) {
	t.Parallel()
	f := armPullback(t)
	defer f.db.Close()

	deliverTo(f.eng, f.order, f.nodeID)

	if got := f.clears.Load(); got != 1 {
		t.Fatalf("bin-clear calls after the pullback delivered = %d, want 1", got)
	}
	rt, err := f.db.GetProcessNodeRuntime(f.nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.LinesidePayloadCode != "" || !rt.LinesidePayloadKnown || rt.LinesideSource != "operator" {
		t.Errorf("identity after the auto-clear code=%q known=%v source=%q, want '' / true / operator — "+
			"the carrier is still here and the clear says it is empty",
			rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
	}
}
