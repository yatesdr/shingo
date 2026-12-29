package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/catalog"
	"shingoedge/store/stationlog"
)

// The told census, the Edge's half: the seats that hold a cart with no told
// stamp (told_seq NULL), and the told stamp each puts on its draws. A draw's
// body carries the seat's told stamp ("told", null for none), and Core judges
// the draw by it: with none, DESIGN M6 row 0, which Core counts only on a cart
// whose latest declaration is at the drawing station. Core's half is
// shingo-core's TestToldCensus_* (store/stationlog/told_census_docker_test.go);
// the seam is the draw body's told.

// lastDrawAt is the last draw row in eng's log: the seat and cart it names,
// its told stamp (-1 for none) and the parts it charged.
func lastDrawAt(t *testing.T, eng *Engine) (seat, cart, told int64, charge int) {
	t.Helper()
	var d stationlog.Draw
	lastOf(t, eng.db, stationlog.KindDraw, &d)
	told = -1
	if d.Told != nil {
		told = *d.Told
	}
	return d.Seat, d.Cart, told, d.Out.Charge
}

// TestToldCensus_APersonsCountAtAnEmptySeatBindsItsCartUntold: a person's
// count Core announces for a cart standing at an empty seat binds the cart
// with the count (bindStagedByCount) and tells no stamp, so a seat no cart
// word reached holds Core's cart with none, and its next stroke draws on the
// cart with no told stamp. Core counts such a draw: the count at Core is the
// cart's latest declaration, made at the station alone claiming the node
// (TestToldCensus_AnUntoldDrawCountsOnlyAfterADeclarationAtItsOwnStation).
func TestToldCensus_APersonsCountAtAnEmptySeatBindsItsCartUntold(t *testing.T) {
	t.Parallel()
	const node, x = "TCP-NODE", int64(9601)
	eng := testEngine(t, testEngineDB(t))
	processID, nodeID, styleID, _ := emptySeat(t, eng, "TCP", "PART-TCP", 100)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: x, CoreNodeName: node, NewRemaining: 40, Epoch: 2,
		Actor: "operator"})
	if cart, told := cartOf(runtimeOf(t, eng, nodeID).ActiveBinID), toldOf(t, eng, nodeID); cart != x || told != -1 {
		t.Fatalf("after a person's count of %d at the empty seat it holds %d told %d, want %d told none (-1)",
			x, cart, told, x)
	}
	eng.handleCounterDelta(CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1})
	if seat, cart, told, charge := lastDrawAt(t, eng); seat != nodeID || cart != x || told != -1 || charge != 1 {
		t.Errorf("the stroke after draws at seat %d on cart %d told %d charging %d; want seat %d, cart %d, told "+
			"none (-1), charging 1", seat, cart, told, charge, nodeID, x)
	}
}

// TestToldCensus_AHandLoadAtAnEmptySeatBindsItsCartUntold: a LOAD with no
// delivered L1 (a cart set down by hand) binds Core's answer's cart at an empty
// seat (seatManuallyLoadedBin) and tells no stamp, so a seat no cart word
// reached draws on the cart with none. Core counts such a draw: the LOAD is
// the cart's latest declaration at Core (BinManifestService.LoadAtLine), made
// at the station alone claiming the node.
func TestToldCensus_AHandLoadAtAnEmptySeatBindsItsCartUntold(t *testing.T) {
	t.Parallel()
	const x = int64(9611)
	eng := testEngine(t, testEngineDB(t))
	processID, nodeID, styleID, _ := emptySeat(t, eng, "TCL", "PART-TCL", 100)
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read the seat's node")
	rt := runtimeOf(t, eng, nodeID)
	bin := x
	eng.seatManuallyLoadedBin(node, rt, rt.ActiveClaimID, &bin, 2, 40, "PART-TCL")
	if cart, told := cartOf(runtimeOf(t, eng, nodeID).ActiveBinID), toldOf(t, eng, nodeID); cart != x || told != -1 {
		t.Fatalf("after a hand LOAD of %d at the empty seat it holds %d told %d, want %d told none (-1)",
			x, cart, told, x)
	}
	eng.handleCounterDelta(CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1})
	if seat, cart, told, charge := lastDrawAt(t, eng); seat != nodeID || cart != x || told != -1 || charge != 1 {
		t.Errorf("the stroke after draws at seat %d on cart %d told %d charging %d; want seat %d, cart %d, told "+
			"none (-1), charging 1", seat, cart, told, charge, nodeID, x)
	}
}

// TestToldCensus_ARestoredSeatHoldingCoresCartIsNeverAskedAndDrawsUntold: a
// restore brings back each seat as the backup held it, its told stamp with it
// (nothing writes told_seq on the way up but v68 and v70, which start it). A
// seat backed up holding a cart with no told stamp, bound by a door that tells
// none or before the word that told one, holds Core's cart with none. The
// floor pass never asks it, Core's copy stamped above or not (compareSeats: a
// stamp differs only above a told stamp), so it stays untold through three
// passes and its strokes draw on the cart with no told stamp until a stamped
// cart word reaches its node. The seat here is that row, bound with no word.
func TestToldCensus_ARestoredSeatHoldingCoresCartIsNeverAskedAndDrawsUntold(t *testing.T) {
	t.Parallel()
	const node, x = "TCR-NODE", int64(9621)
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	processID, nodeID, styleID, claimID := emptySeat(t, eng, "TCR", "PART-TCR", 100)
	bin := x
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, &bin, 30), "the restored seat: X, no told stamp")
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, stampedRow(node, x, 1, 9)), "Core's copy: X at the node, placed at 9")
	asks := 0
	for range 3 {
		floorPass(eng)
		asks += len(answerSeatRepairs(t, eng, noCart, true))
		ackHeld(eng)
	}
	if told := toldOf(t, eng, nodeID); asks != 0 || told != -1 {
		t.Fatalf("three floor passes over the restored seat asked %d time(s) and left it told %d; want 0 asks, "+
			"told none (-1)", asks, told)
	}
	eng.handleCounterDelta(CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1})
	if seat, cart, told, charge := lastDrawAt(t, eng); seat != nodeID || cart != x || told != -1 || charge != 1 {
		t.Errorf("the restored seat's stroke draws at seat %d on cart %d told %d charging %d; want seat %d, cart "+
			"%d, told none (-1), charging 1", seat, cart, told, charge, nodeID, x)
	}
}

// TestToldCensus_AReleaseKeepsTheToldStampAndItsStrokesChargeNoCart: a
// produce RELEASE closes the seat's cart and writes no told stamp: the seat
// keeps the one it held, a stamp or none (a cart bound by a door that tells
// none). Its strokes until the cart leaves charge nothing (held for the next
// cart), each carrying that told stamp, so Core counts none of them, told or
// not. v70 started each seat holding only a closed cart at the upgrade at 0
// (TestV70_UpDownUpKeepsEverySeatsClosedCart).
func TestToldCensus_AReleaseKeepsTheToldStampAndItsStrokesChargeNoCart(t *testing.T) {
	t.Parallel()
	for _, untold := range []bool{false, true} {
		name := map[bool]string{false: "a seat told a stamp", true: "a seat with no told stamp"}[untold]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			testutil.MustNoErr(t, h.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: fxPart, Code: fxPart,
				UOPCapacity: releasedPack}), "the part's pack")
			pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply",
				protocol.StatusStaged)(h)
			h.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: releasedEpoch})
			// The harness binds its cart with no cart word: the seat is untold.
			want := int64(-1)
			if !untold {
				releasedAt(h.eng, fxPress, 9999, 7001)
				want = 7001
			}
			before := toldOf(t, h.eng, h.nodeID)
			if before != want {
				t.Fatalf("fixture: the seat is told %d, want %d (-1: none)", before, want)
			}
			testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
			h.mutator.Flush()
			if after := toldOf(t, h.eng, h.nodeID); after != before {
				t.Fatalf("the RELEASE moved the seat's told stamp from %d to %d", before, after)
			}
			h.mark()
			strokes(h.eng, h.processID, activeStyleOf(t, h.eng, h.processID), 2)
			noChargeTo(t, h, fxBin)
			rows, err := h.db.Query(`SELECT body FROM station_log WHERE kind = ? AND (era > ? OR (era = ? AND id > ?))`,
				string(stationlog.KindDraw), h.logMark.Era, h.logMark.Era, h.logMark.ID)
			testutil.MustNoErr(t, err, "the draws since the RELEASE")
			defer rows.Close()
			for rows.Next() {
				var body string
				testutil.MustNoErr(t, rows.Scan(&body), "scan a draw")
				var d stationlog.Draw
				testutil.MustNoErr(t, json.Unmarshal([]byte(body), &d), "decode a draw")
				told := int64(-1)
				if d.Told != nil {
					told = *d.Told
				}
				if told != before || d.Out.Charge != 0 {
					t.Errorf("a stroke at the closed seat draws told %d charging %d, want told %d (-1: none) charging 0",
						told, d.Out.Charge, before)
				}
			}
			testutil.MustNoErr(t, rows.Err(), "the draws since the RELEASE")
		})
	}
}
