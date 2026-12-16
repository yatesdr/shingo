package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// carrier_handoff_pending_test.go — the Edge pins that need the landing
// itself: protocol.BinLanded on protocol.SubjectBinLanded
// ("transit.bin_landed"), Engine.HandleBinLanded, and the landing's placement
// stamp (PlacedSeq).

func landing(node string, binID, epoch int64, count int, part string, seq int64) protocol.BinLanded {
	return protocol.BinLanded{
		BinID: binID, CoreNodeName: node, Count: count, Epoch: epoch,
		PayloadCode: part, PayloadKnown: part != "", OrderUUID: "uuid-landing",
		PlacedSeq: seq,
	}
}

// TestPinH5_LandingSubjectThenDeliveredKeepsTheTicks — H.1/H.5: the landing
// binds; the delivered binds nothing and writes no count.
func TestPinH5_LandingSubjectThenDeliveredKeepsTheTicks(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, _ := emptySeat(t, eng, "HPL1", "PART-HPL1", 100)

	const bin, epoch, n, k = int64(9101), int64(4), 100, 3
	eng.HandleBinLanded(landing("HPL1-NODE", bin, epoch, n, "PART-HPL1", 11))
	for i := 0; i < k; i++ {
		tickConsume(eng, processID, styleID, 1)
	}
	deliver(t, eng, nodeID, "uuid-hpl1", "HPL1-NODE", bin)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-k {
		t.Errorf("count = %d, want %d (H.5: delivered writes no count)", got, n-k)
	}
}

// TestPinH4_RedeliveredLandingSubjectKeepsTheTicks — H.4 / D10: the same
// landing again (same placement stamp) is refused by the bind's WHERE.
func TestPinH4_RedeliveredLandingSubjectKeepsTheTicks(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, _ := emptySeat(t, eng, "HPL2", "PART-HPL2", 100)

	l := landing("HPL2-NODE", 9102, 4, 100, "PART-HPL2", 12)
	eng.HandleBinLanded(l)
	for i := 0; i < 3; i++ {
		tickConsume(eng, processID, styleID, 1)
	}
	eng.HandleBinLanded(l)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 97 {
		t.Errorf("count = %d, want 97: the redelivered landing rewrote the count", got)
	}
}

// TestLanding_TheSameCartTakesCoresCountOnlyAboveTheToldStamp: a landing of
// the cart the seat holds binds Core's count when its placement stamp is above
// the told stamp the seat held before the landing's word, and keeps the seat's
// own at or below it; the generation decides neither. The seat holds A, landed
// at 10, generation 4, count 100, and counts 3. Above: A's lift went unheard
// and A lands again at 30, generation 4, as at a seat whose lift bumps
// nothing. Not above: a lift of another cart there tells the seat 40, then A
// lands at 35, generation 5, a reset the seat never heard. So a decision by
// the generation, or by the told stamp after the landing told its own, fails
// one case.
func TestLanding_TheSameCartTakesCoresCountOnlyAboveTheToldStamp(t *testing.T) {
	t.Parallel()
	const a, other = int64(9131), int64(9132)
	for _, tc := range []struct {
		name      string
		toldFirst int64 // a lift of another cart there first, 0 for none
		seq, gen  int64
		want      int
	}{
		{"above the told stamp, the same generation", 0, 30, 4, 80},
		{"below the told stamp, a higher generation", 40, 35, 5, 97},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			eng.wireEventHandlers()
			processID, nodeID, styleID, _ := emptySeat(t, eng, "HPL9", "PART-HPL9", 100)
			eng.HandleBinLanded(landing("HPL9-NODE", a, 4, 100, "PART-HPL9", 10))
			for range 3 {
				tickConsume(eng, processID, styleID, 1)
			}
			if tc.toldFirst != 0 {
				liftAt(eng, "HPL9-NODE", other, tc.toldFirst)
			}
			eng.HandleBinLanded(landing("HPL9-NODE", a, tc.gen, 80, "PART-HPL9", tc.seq))

			rt := runtimeOf(t, eng, nodeID)
			if cartOf(rt.ActiveBinID) != a || rt.RemainingUOPCached != tc.want {
				t.Errorf("the seat holds cart %d at %d, want cart %d at %d (Core's 80 above the told stamp, "+
					"the seat's 97 at or below it)", cartOf(rt.ActiveBinID), rt.RemainingUOPCached, a, tc.want)
			}
		})
	}
}

// TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier: a late landing for a
// carrier that has since been replaced carries an older placement stamp than
// the seat's and is refused.
func TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "HPL3", "PART-HPL3", 100)

	eng.HandleBinLanded(landing("HPL3-NODE", 9104, 1, 70, "PART-HPL3", 21))
	eng.HandleBinLanded(landing("HPL3-NODE", 9103, 1, 100, "PART-HPL3", 20)) // the older drop, late

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 9104 || rt.RemainingUOPCached != 70 {
		t.Errorf("seat = bin %v count %d, want 9104/70: an older placement displaced the newer carrier",
			rt.ActiveBinID, rt.RemainingUOPCached)
	}
}

// TestRepairLanding_NeverOutranksAMove: the seat missed cart B's landing and
// Core's reseat repairs it, while a move at the node that Core stamped before
// the repair reaches the Edge after it: cart C set down there, or B moved off
// (its Released). The move is the later fact at the node, so it must stand. The
// repair is asked as the changeover cancel asks it (the seat repair) and
// applied as Reseat sends it (answerSeatRepairs: a landing with no order,
// naming what the seat saw); the seat was empty at stamp 5, Core placed B at
// 7 and the move is stamped 10, so the repair carries 7, the placement's
// stamp, never a draw of its own (Reseat drew 11 for it before the seat
// repair). A pickup carries no placement stamp, so it is not a case.
func TestRepairLanding_NeverOutranksAMove(t *testing.T) {
	t.Parallel()
	const seatAt, placedB, moveAt, repairAt = int64(5), int64(7), int64(10), int64(11)
	const a, b, c = int64(9111), int64(9112), int64(9113)
	for _, tc := range []struct {
		name string
		move func(eng *Engine)
		want int64 // the cart the seat holds after the move; 0 for none
	}{
		{"a landing of another cart", func(eng *Engine) {
			eng.HandleBinLanded(landing("HPL8-NODE", c, 1, 60, "PART-HPL8", moveAt))
		}, c},
		{"the repaired cart's departure", func(eng *Engine) {
			eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: b, CoreNodeName: "HPL8-NODE", Released: true,
				PlacedSeq: moveAt, Actor: protocol.AuditActorUI})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			_, nodeID, _, _ := emptySeat(t, eng, "HPL8", "PART-HPL8", 100)
			eng.HandleBinLanded(landing("HPL8-NODE", a, 1, 30, "PART-HPL8", seatAt))
			testutil.MustNoErr(t, eng.carrierLeft(nodeID, "HPL8-NODE"), "cart A leaves")

			eng.setAskKinds([]string{protocol.AskSeatRepair})
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, stampedCartAt("HPL8-NODE", b, 2, 40, "PART-HPL8", placedB), false)
			if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID == nil || *rt.ActiveBinID != b {
				t.Fatalf("the repair bound %v, want cart %d", rt.ActiveBinID, b)
			}
			tc.move(eng)

			rt := runtimeOf(t, eng, nodeID)
			var got int64
			if rt.ActiveBinID != nil {
				got = *rt.ActiveBinID
			}
			if got != tc.want {
				t.Errorf("after the move stamped %d the seat holds cart %d, want %d (0: none): the repair, carrying "+
					"%d, outranked a move Core made before it as a draw of its own (%d) would", moveAt, got, tc.want,
					placedB, repairAt)
			}
		})
	}
}

// TestPinH1_TheLandingRecordsThePartAsKnown — H.1 (part with a known flag) and
// H.5 (recordDeliveredCarrier re-homed onto the landing): the landing's part
// is the seat's identity, known. The base's Bound arm records the claim's part
// assumed (TestCarrierBound_ByAdjustmentIsTheClaimsPartAssumed), which is the
// door this replaces.
func TestPinH1_TheLandingRecordsThePartAsKnown(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "HPL4", "PART-HPL4", 100)

	eng.HandleBinLanded(landing("HPL4-NODE", 9105, 2, 100, "PART-HPL4", 31))

	rt := runtimeOf(t, eng, nodeID)
	if rt.LinesidePayloadCode != "PART-HPL4" || !rt.LinesidePayloadKnown {
		t.Errorf("identity = %q known=%v, want PART-HPL4 known", rt.LinesidePayloadCode, rt.LinesidePayloadKnown)
	}

	// A landing that says the carrier's part is not known records the claim's
	// part assumed, not known, never the previous occupant's.
	testutil.MustNoErr(t, eng.carrierLeft(nodeID, "HPL4-NODE"), "the lift")
	eng.HandleBinLanded(landing("HPL4-NODE", 9106, 1, 0, "", 32))
	rt = runtimeOf(t, eng, nodeID)
	if rt.LinesidePayloadCode != "PART-HPL4" || rt.LinesidePayloadKnown || rt.LinesideSource != "assumed" {
		t.Errorf("identity = %q known=%v from %q, want the claim's PART-HPL4 assumed", rt.LinesidePayloadCode,
			rt.LinesidePayloadKnown, rt.LinesideSource)
	}
}

// TestControlH_EmptySeatLandingSubjectSeedsCoresCount — CONTROL with the
// landing subject: an empty seat binds with Core's count and generation.
func TestControlH_EmptySeatLandingSubjectSeedsCoresCount(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "HPL5", "PART-HPL5", 100)

	eng.HandleBinLanded(landing("HPL5-NODE", 9107, 7, 64, "PART-HPL5", 41))

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 9107 || rt.RemainingUOPCached != 64 || rt.ActiveBinEpoch != 7 {
		t.Errorf("seat = bin %v count %d epoch %d, want 9107/64/7", rt.ActiveBinID, rt.RemainingUOPCached, rt.ActiveBinEpoch)
	}
}

// TestH5_ADeliveredFromALandingCoreBindsNothing — H.5: a delivered whose Core
// announced the landing (the only Core at the floor) closes the order, binds nothing and
// writes no count, even onto an empty seat.
func TestH5_ADeliveredFromALandingCoreBindsNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	_, nodeID, _, _ := emptySeat(t, eng, "HPL6", "PART-HPL6", 100)

	orderID, err := eng.db.CreateOrder("uuid-hpl6", orders.TypeRetrieve, &nodeID, false, 1, "HPL6-NODE", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")
	bid := int64(9108)
	testutil.MustNoErr(t, eng.db.UpdateOrderBinID(orderID, &bid), "order bin")
	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID: orderID, OrderUUID: "uuid-hpl6", OrderType: orders.TypeRetrieve,
		ProcessNodeID: &nodeID, BinID: &bid, FromNotice: true,
	}})

	if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
		t.Errorf("seat = bin %v count %d, want empty/0: the delivered bound (H.5)", rt.ActiveBinID, rt.RemainingUOPCached)
	}
}

// TestH5_ADeliveredNeverDisplacesADifferentCarrier — H.5: a delivered naming
// a carrier other than the one bound leaves the seat and its count as they
// stand (that it is said: TestDeliveredNotBound_TheCheckCoversEveryOrigin).
func TestH5_ADeliveredNeverDisplacesADifferentCarrier(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	_, nodeID, _, _ := emptySeat(t, eng, "HPL7", "PART-HPL7", 100)

	eng.HandleBinLanded(landing("HPL7-NODE", 9109, 2, 70, "PART-HPL7", 51))
	deliver(t, eng, nodeID, "uuid-hpl7", "HPL7-NODE", 9110)

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 9109 || rt.RemainingUOPCached != 70 {
		t.Errorf("seat = bin %v count %d, want 9109/70: a delivered displaced the carrier on the seat",
			rt.ActiveBinID, rt.RemainingUOPCached)
	}
}
