package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/logship"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// produce_release_ingest_test.go — Fix D: the produce manifest snapshots at
// the RELEASE tap, not the REQUEST tap. Every part pressed while the robots
// travel still lands in the departing bin, so the request-time snapshot
// understated the shipped tote and pre-credited the next one.

// listIngests decodes every TypeOrderIngest in the outbox, keeping outbox ids
// so ordering against the release envelopes can be asserted.
func listIngests(t *testing.T, db *store.DB) (reqs []protocol.OrderIngestRequest, ids []int64) {
	t.Helper()
	msgs, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderIngest {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var req protocol.OrderIngestRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "decode ingest")
		reqs = append(reqs, req)
		ids = append(ids, m.ID)
	}
	return reqs, ids
}

// TestProduceTwoRobot_RequestDefersPaperwork: the REQUEST tap on a two-robot
// produce node dispatches the legs but stamps NO manifest and keeps the count
// ticking — both halves of the deferred paperwork.
func TestProduceTwoRobot_RequestDefersPaperwork(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	if _, err := eng.RequestProduceSwap(nodeID, 0); err != nil {
		t.Fatalf("RequestProduceSwap: %v", err)
	}

	if ingests, _ := listIngests(t, db); len(ingests) != 0 {
		t.Fatalf("ingest stamps at request = %d, want 0 — the manifest locks at release", len(ingests))
	}
	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 50 {
		t.Errorf("RemainingUOP = %d, want 50 still ticking on the departing bin", runtime.RemainingUOPCached)
	}
}

// TestReleaseStagedOrders_IngestAtRelease is the disposition itself: the
// release-time manifest carries the LIVE count (parts pressed during robot
// transit included), pins the departing bin by id, lands in the outbox BEFORE
// both release envelopes (Core must apply the manifest first — the outbox
// drains strictly by id), and only then does the count reset.
func TestReleaseStagedOrders_IngestAtRelease(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	markStaged(t, db, result.OrderA.ID)
	markStaged(t, db, result.OrderB.ID)

	// Press keeps running during robot transit: 50 → 61. Bind the departing
	// bin so the manifest can pin it (Core seeded this id at delivery in
	// production; the seed here is direct).
	cID := claimID
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &cID, 61), "bump count")
	departing := int64(777)
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &departing), "bind departing bin")

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{CalledBy: "test-op"}), "release")

	ingests, ingestIDs := listIngests(t, db)
	if len(ingests) != 1 {
		t.Fatalf("release-time ingest stamps = %d, want exactly 1", len(ingests))
	}
	if ingests[0].Quantity != 61 {
		t.Errorf("manifest quantity = %d, want 61 — the LIVE count at release, not the request-time 50", ingests[0].Quantity)
	}
	if ingests[0].BinID != departing {
		t.Errorf("manifest bin id = %d, want %d — resolve-by-node can hit the freshly indexed tote", ingests[0].BinID, departing)
	}
	// No lines: Core resolves the payload's template and stamps this count.
	if len(ingests[0].Manifest) != 0 || ingests[0].PayloadCode != "WIDGET-A" {
		t.Errorf("ingest payload %q, lines %+v; want WIDGET-A and no lines", ingests[0].PayloadCode, ingests[0].Manifest)
	}

	// Ordering: the ingest must precede BOTH OrderRelease envelopes.
	msgs, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox for ordering")
	releases := 0
	for _, m := range msgs {
		if m.MsgType == protocol.TypeOrderRelease {
			releases++
			if m.ID < ingestIDs[0] {
				t.Errorf("OrderRelease outbox id %d precedes the ingest id %d — Core would apply the release-side manifest action first", m.ID, ingestIDs[0])
			}
		}
	}
	if releases != 2 {
		t.Errorf("OrderRelease envelopes = %d, want 2 (both legs)", releases)
	}

	// The paperwork's second half: count reset AFTER the snapshot, so the
	// hold-and-replay window starts at release.
	runtime, _ := db.GetProcessNodeRuntime(nodeID)
	if runtime.RemainingUOPCached != 0 {
		t.Errorf("RemainingUOP = %d, want 0 after release", runtime.RemainingUOPCached)
	}
	if runtime.ActiveBinID != nil {
		t.Errorf("ActiveBinID = %v, want cleared (ticks hold until the next bin binds)", runtime.ActiveBinID)
	}
}

// TestReleaseStagedOrders_RetrySkipsSecondIngest: the count-zero guard makes
// the release click idempotent — a retry re-fires the release envelopes but
// never a second manifest.
func TestReleaseStagedOrders_RetrySkipsSecondIngest(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)

	result, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "RequestProduceSwap")
	markStaged(t, db, result.OrderA.ID)
	markStaged(t, db, result.OrderB.ID)

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}), "first release")
	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{}), "retry release")

	if ingests, _ := listIngests(t, db); len(ingests) != 1 {
		t.Fatalf("ingest stamps after retry = %d, want exactly 1 (zero-count guard)", len(ingests))
	}
}

// TestCharSP_FinalizeShipsTheCountAtTheFinalize, through the real door (door 1,
// the HMI's bare body, on a two_robot produce pair): the act loads the pair's
// runtime (PlanPair, NeedActive), asks Core's release points
// (gatesOnThePoint), then commits; the fake Core's points answer interposes a
// tick after the act's read and before the finalize. The finalize reads the
// seat under countMu through the flush, the ingest and the clear: the ingest
// ships 45, and a tick after the clear is held for the next bin (the supply
// leg is placing one), never charged to the departed bin. Shipping the act's
// read (42) instead would lose the 3 from every ingest and hold.
func TestCharSP_FinalizeShipsTheCountAtTheFinalize(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	styleID := activeStyleOf(t, h.eng, h.processID)
	const tick = 3
	var once sync.Once
	ticked := false
	h.core.mu.Lock()
	h.core.points = func(req protocol.ReleasePointsRequest) protocol.ReleasePointsResponse {
		once.Do(func() {
			charSPTick(h.eng, h.processID, styleID, tick)
			ticked = true
		})
		return h.fakePoints(req)
	}
	h.core.mu.Unlock()
	h.mark()

	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "pair click")
	if !ticked {
		t.Fatal("fixture: the act never asked Core's points, so no tick was interposed")
	}

	h.mutator.Flush()
	var ingests []protocol.OrderIngestRequest
	for _, m := range h.sinceMark() {
		if m.MsgType == protocol.TypeOrderIngest {
			var env protocol.Envelope
			testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal ingest envelope")
			var req protocol.OrderIngestRequest
			testutil.MustNoErr(t, env.DecodePayload(&req), "decode ingest")
			ingests = append(ingests, req)
		}
	}
	if len(ingests) != 1 {
		t.Fatalf("ingests = %d, want 1", len(ingests))
	}
	if ingests[0].Quantity != fxCount+tick {
		t.Errorf("ingest quantity = %d, want %d: the finalize ships the seat as it stands at the finalize, the tick included",
			ingests[0].Quantity, fxCount+tick)
	}
	rt := runtimeOf(t, h.eng, h.nodeID)
	if rt.RemainingUOPCached != 0 || rt.PendingUOPDelta != 0 || rt.ActiveBinID != nil {
		t.Errorf("seat after the release = bin %v count %d hold %d, want unbound, 0, 0",
			rt.ActiveBinID, rt.RemainingUOPCached, rt.PendingUOPDelta)
	}

	// A tick after the clear is the next bin's: held, not charged.
	h.mark()
	charSPTick(h.eng, h.processID, styleID, 2)
	h.mutator.Flush()
	rt = runtimeOf(t, h.eng, h.nodeID)
	if rt.PendingUOPDelta != 2 || rt.PendingUOPPayload != fxPart || rt.ActiveBinID != nil {
		t.Errorf("seat after a later tick = bin %v hold %d of %q, want unbound holding 2 of %s",
			rt.ActiveBinID, rt.PendingUOPDelta, rt.PendingUOPPayload, fxPart)
	}
}

// TestFinalize_ATickRacingTheReleaseIsCountedOnce: a tick that arrives while
// the release is being committed is in the departing bin's ingest or in the
// hold for the next bin, never in neither. The tick runs on its own goroutine,
// started at Core's points answer (after the act's read), so it lands before
// the finalize takes countMu (in the ingest) or waits for it and lands after
// the clear (in the hold). At the base it usually landed before the finalize
// and was lost: the ingest shipped the act's read and the clear zeroed it.
func TestFinalize_ATickRacingTheReleaseIsCountedOnce(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	styleID := activeStyleOf(t, h.eng, h.processID)
	const tick = 3
	var once sync.Once
	done := make(chan struct{})
	h.core.mu.Lock()
	h.core.points = func(req protocol.ReleasePointsRequest) protocol.ReleasePointsResponse {
		once.Do(func() {
			go func() {
				charSPTick(h.eng, h.processID, styleID, tick)
				close(done)
			}()
		})
		return h.fakePoints(req)
	}
	h.core.mu.Unlock()
	h.mark()

	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "pair click")
	<-done

	ingests, _ := listIngests(t, h.db)
	if len(ingests) != 1 {
		t.Fatalf("ingests = %d, want 1", len(ingests))
	}
	rt := runtimeOf(t, h.eng, h.nodeID)
	if got := int(ingests[0].Quantity) + int(rt.PendingUOPDelta); got != fxCount+tick || rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
		t.Errorf("ingest %d + hold %d = %d (seat bin %v count %d), want %d: every stroke in the ingest or the hold, the seat unbound",
			ingests[0].Quantity, rt.PendingUOPDelta, got, rt.ActiveBinID, rt.RemainingUOPCached, fxCount+tick)
	}
}

// ── The seat a produce RELEASE leaves, before the lift ──

// releasedPack is the pack of fxPart in releasedProduce, the most a seat holds
// between carts, and releasedEpoch the released cart's generation there.
const (
	releasedPack  = 100
	releasedEpoch = 3
)

// releasedProduce is a two-robot produce pair of fxPart (a pack of
// releasedPack) whose operator RELEASE has run: the ingest shipped the seat's
// fxCount on fxBin, at generation releasedEpoch, and the robot has not lifted
// the cart. It returns the harness and the active style.
func releasedProduce(t *testing.T) (*relHarness, int64) {
	t.Helper()
	h := newRelHarness(t)
	testutil.MustNoErr(t, h.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: fxPart, Code: fxPart,
		UOPCapacity: releasedPack}), "the part's pack")
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	h.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: releasedEpoch})
	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
	h.mutator.Flush()
	return h, activeStyleOf(t, h.eng, h.processID)
}

// noChargeTo fails for any draw row since the harness's mark that charged
// bin: one naming it as the seat's cart with a charge. A cart a RELEASE closed
// takes no stroke, so its draws name it Closed and charge nothing. It fails as
// well when no draw follows the mark, which leaves it nothing to judge.
func noChargeTo(t *testing.T, h *relHarness, bin int64) {
	t.Helper()
	rows, err := h.db.Query(`SELECT body FROM station_log
		WHERE kind = ? AND (era > ? OR (era = ? AND id > ?)) ORDER BY era, id`,
		string(stationlog.KindDraw), h.logMark.Era, h.logMark.Era, h.logMark.ID)
	testutil.MustNoErr(t, err, "the draws since the mark")
	defer rows.Close()
	draws := 0
	for rows.Next() {
		var body string
		testutil.MustNoErr(t, rows.Scan(&body), "scan a draw")
		var d stationlog.Draw
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &d), "decode a draw")
		draws++
		if d.Cart == bin && d.Out.Charge != 0 {
			t.Errorf("a stroke after the release was charged to the released cart: %+v", d)
		}
	}
	testutil.MustNoErr(t, rows.Err(), "the draws since the mark")
	if draws == 0 {
		t.Error("no draw since the mark: there was no stroke to judge")
	}
}

// TestProduceRelease_AStrokeBeforeTheLiftIsTheNextCarts: a produce stroke
// after the operator's RELEASE and before the robot lifts the released cart is
// held for the next cart, up to one pack, and said on that cart's count. With
// the supply leg coming, 3 strokes before the lift and 2 after it are held, and
// the cart the supply leg sets down at 0 reads 3 + 2 + 1 after its own first
// stroke; with nothing coming, the departure holds them the same. The ingest
// ships the seat's count, and nothing after it is charged to the released cart.
func TestProduceRelease_AStrokeBeforeTheLiftIsTheNextCarts(t *testing.T) {
	t.Parallel()
	const before, after = 3, 2
	for _, coming := range []bool{true, false} {
		t.Run(fmt.Sprintf("carrier coming %t", coming), func(t *testing.T) {
			t.Parallel()
			h, styleID := releasedProduce(t)
			if !coming {
				h.setStatus("supply", protocol.StatusCancelled)
			}
			h.mark()
			strokes(h.eng, h.processID, styleID, before)
			h.pickedUp("evac")
			strokes(h.eng, h.processID, styleID, after)
			rt := runtimeOf(t, h.eng, h.nodeID)
			if rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 || rt.PendingUOPDelta != before+after || rt.PendingUOPPayload != fxPart {
				t.Fatalf("seat before the next cart = bin %s count %d hold %d of %q, want no bin, 0, %d of %s",
					binIDText(rt.ActiveBinID), rt.RemainingUOPCached, rt.PendingUOPDelta, rt.PendingUOPPayload, before+after, fxPart)
			}
			if ingests, _ := listIngests(t, h.db); len(ingests) != 1 || ingests[0].Quantity != fxCount {
				t.Errorf("ingests = %+v, want one of %d: the release ships the seat's count and no stroke after it",
					ingests, fxCount)
			}
			noChargeTo(t, h, fxBin)
			if !coming {
				return
			}
			const next = int64(9101)
			h.eng.HandleBinLanded(protocol.BinLanded{BinID: next, CoreNodeName: fxPress, Epoch: 1,
				OrderUUID: h.order("supply").UUID, PlacedSeq: testPlacedSeq.Add(1)})
			charSPTick(h.eng, h.processID, styleID, 1)
			rt = runtimeOf(t, h.eng, h.nodeID)
			if rt.ActiveBinID == nil || *rt.ActiveBinID != next || rt.RemainingUOPCached != before+after+1 || rt.PendingUOPDelta != 0 {
				t.Errorf("next cart = bin %v count %d hold %d, want bin %d at %d (the held strokes and its own) and none held",
					rt.ActiveBinID, rt.RemainingUOPCached, rt.PendingUOPDelta, next, before+after+1)
			}
		})
	}
}

// TestProduceRelease_ALiftLaterThanTwoSeatChecksDoesNotReopenTheCart: a
// produce RELEASE at a seat being filled, its robot late: Core still has the
// released cart at the node, and the seat repair compares the seat with Core's
// copy through three confirmed acks (compareSeats asks after two), each with a
// stroke, its asks answered as Core's Reseat answers them (answerSeatRepairs),
// with the cart at the generation the RELEASE's ingest gave it.
// The seat holds the cart closed throughout: the checks do not bind it open,
// and none of the strokes is charged to it, each held for the next cart. The
// lift that comes after the checks ends the closed cart, and the next cart
// takes the hold with its own first stroke.
func TestProduceRelease_ALiftLaterThanTwoSeatChecksDoesNotReopenTheCart(t *testing.T) {
	t.Parallel()
	const checks, after, next = 3, 2, int64(9101)
	h, styleID := releasedProduce(t)
	h.eng.setAskKinds([]string{protocol.AskSeatRepair})
	h.eng.feeds.now = func() time.Time { return time.Now().Add(-time.Second) }
	seat := func() string {
		rt := runtimeOf(t, h.eng, h.nodeID)
		return fmt.Sprintf("open %s, closed %s", binIDText(rt.ActiveBinID), binIDText(rt.ClosedBinID))
	}
	closed := fmt.Sprintf("open none, closed %d", fxBin)
	h.mark()
	testutil.MustNoErr(t, pushBins(h.eng, occupiedRow(fxPress, fxBin, releasedEpoch+1)), "Core still has the released cart")
	var asked []protocol.SeatRepairRequest
	for range checks {
		strokes(h.eng, h.processID, styleID, 1)
		ackHeld(h.eng)
		floorPass(h.eng)
		asked = append(asked, answerSeatRepairs(t, h.eng, cartAt(fxPress, fxBin, releasedEpoch+1, fxCount, fxPart), false)...)
	}
	if len(asked) != 0 {
		t.Errorf("the seat checks asked %+v about a seat holding cart %d closed, want nothing asked: the seat repair "+
			"reads the closed cart as no cart (seatSawOf, seatHolds), and Core's answer is a landing that opens it",
			asked, fxBin)
	}
	if got := seat(); got != closed {
		t.Errorf("after %d seat checks the seat holds %s, want %s: the checks re-opened the released cart",
			checks, got, closed)
	}
	h.pickedUp("evac")
	strokes(h.eng, h.processID, styleID, after)
	rt := runtimeOf(t, h.eng, h.nodeID)
	if got := seat(); got != "open none, closed none" || rt.PendingUOPDelta != checks+after || rt.PendingUOPPayload != fxPart {
		t.Errorf("after the lift the seat holds %s with %d of %q held, want none and %d of %s held",
			got, rt.PendingUOPDelta, rt.PendingUOPPayload, checks+after, fxPart)
	}
	noChargeTo(t, h, fxBin)
	h.eng.HandleBinLanded(protocol.BinLanded{BinID: next, CoreNodeName: fxPress, Epoch: 1,
		OrderUUID: h.order("supply").UUID, PlacedSeq: testPlacedSeq.Add(1)})
	charSPTick(h.eng, h.processID, styleID, 1)
	rt = runtimeOf(t, h.eng, h.nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != next || rt.RemainingUOPCached != checks+after+1 || rt.PendingUOPDelta != 0 {
		t.Errorf("the next cart = bin %s count %d hold %d, want bin %d at %d (the held strokes and its own) and none held",
			binIDText(rt.ActiveBinID), rt.RemainingUOPCached, rt.PendingUOPDelta, next, checks+after+1)
	}
}

// TestProduceRelease_TheReleaseRowReachesCoreWhenTheReleaseRings: a produce
// RELEASE at an idle line writes its RELEASE row (stationlog.KindRelease,
// Close) in the transaction that ships the cart's count, and the log's shipper
// (logship), rung by that write and by nothing else (it has no timer), sends
// it to Core with no stroke since: a log.page carrying the row, the seat
// after it holding the cart closed. The page is what Core's copy applies
// (integration/scenarios holds the Edge-to-Core pin).
func TestProduceRelease_TheReleaseRowReachesCoreWhenTheReleaseRings(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	testutil.MustNoErr(t, h.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: fxPart, Code: fxPart,
		UOPCapacity: releasedPack}), "the part's pack")
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	h.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: releasedEpoch})
	type releaseRow struct {
		stationlog.Release
		After *stationlog.Seat `json:"after"`
	}
	var (
		mu   sync.Mutex
		sent []releaseRow
	)
	sh := logship.New(h.db.DB, func(data []byte) error {
		var env protocol.Envelope
		var d protocol.Data
		var p protocol.LogPage
		if err := json.Unmarshal(data, &env); err != nil {
			return err
		}
		if err := env.DecodePayload(&d); err != nil {
			return err
		}
		if err := json.Unmarshal(d.Body, &p); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, raw := range p.Rows {
			var r protocol.LogRow
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
			if r.Kind == string(stationlog.KindRelease) {
				var rel releaseRow
				if err := json.Unmarshal(r.Body, &rel); err != nil {
					return err
				}
				sent = append(sent, rel)
			}
		}
		return nil
	}, "test.station")
	sh.Start()
	t.Cleanup(sh.Stop)
	var head *protocol.LogHead
	for deadline := time.Now().Add(5 * time.Second); head == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the shipper named no log 5 s after it started")
		}
		testutil.MustNoErr(t, sh.Beat(func(lh *protocol.LogHead) error { head = lh; return nil }), "a beat")
	}
	// Core holds every row written so far.
	sh.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: head.Era, Applied: head.Head})
	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		for _, r := range sent {
			if r.Close && r.Seat == h.nodeID && r.Cart == fxBin && r.Node == fxPress && r.Count == fxCount &&
				r.Gen == releasedEpoch && r.After != nil && r.After.Closed && r.After.Cart == fxBin {
				mu.Unlock()
				return
			}
		}
		got := fmt.Sprintf("%+v", sent)
		mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("5 s after the RELEASE the shipper had sent Core release rows %s, want one closing cart %d at %s "+
				"(seat %d) at %d, generation %d, the seat after it holding the cart closed: Core's copy has no "+
				"closed state until a stroke", got, fxBin, fxPress, h.nodeID, fxCount, releasedEpoch)
		}
	}
}

// TestProduceRelease_CoresEchoDoesNotReopenTheReleasedCart: Core's own answers
// to a produce RELEASE, its lifecycle count for the released cart's next life
// and its generation refresh, leave the seat as the release left it: no cart to
// charge, and the next stroke held for the next cart.
func TestProduceRelease_CoresEchoDoesNotReopenTheReleasedCart(t *testing.T) {
	t.Parallel()
	h, styleID := releasedProduce(t)
	h.mark()
	h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, NewRemaining: 0,
		Epoch: releasedEpoch + 1, Actor: protocol.ActorCoreLifecycle})
	h.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: releasedEpoch + 1})
	charSPTick(h.eng, h.processID, styleID, 1)
	rt := runtimeOf(t, h.eng, h.nodeID)
	if rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 || rt.PendingUOPDelta != 1 {
		t.Errorf("seat after Core's echo and a stroke = bin %s count %d hold %d, want no bin, 0, 1 held",
			binIDText(rt.ActiveBinID), rt.RemainingUOPCached, rt.PendingUOPDelta)
	}
	noChargeTo(t, h, fxBin)
}

// TestProduceRelease_EveryReaderReadsTheSeatAsEmpty: after a produce RELEASE
// and before the lift, each reader of an empty seat gives an empty seat's
// answer: no cart to charge, count, place or show. One row per reader; the
// stroke itself is TestProduceRelease_AStrokeBeforeTheLiftIsTheNextCarts, and
// Core's answers TestProduceRelease_CoresEchoDoesNotReopenTheReleasedCart.
func TestProduceRelease_EveryReaderReadsTheSeatAsEmpty(t *testing.T) {
	t.Parallel()
	h, _ := releasedProduce(t)
	node, err := h.db.GetProcessNode(h.nodeID)
	testutil.MustNoErr(t, err, "read the node")
	rt := runtimeOf(t, h.eng, h.nodeID)
	claim := requestedClaimAtNode(h.db, node)
	if claim == nil {
		t.Fatal("fixture: no claim at the node")
	}
	stepsJSON, err := h.db.GetOrderStepsJSON(h.leg("supply"))
	testutil.MustNoErr(t, err, "the supply leg's steps")
	steps, err := decodeSteps(stepsJSON)
	testutil.MustNoErr(t, err, "decode the supply leg's steps")
	now := time.Now()
	for _, r := range []struct {
		reader, want string
		answer       func() string
	}{
		{"carrierGone", "true", func() string { return fmt.Sprint(carrierGone(rt)) }},
		{"betweenBins", "true false", func() string {
			hold, past := betweenBins(rt, fxPart, holdCap(claim), 1)
			return fmt.Sprint(hold, past)
		}},
		{"RecordsOtherPart", "false", func() string { return fmt.Sprint(rt.RecordsOtherPart(claim)) }},
		{"binAtNode", `0 "" 0`, func() string {
			bin, part, epoch := h.eng.binAtNode(rt, claim)
			return fmt.Sprintf("%d %q %d", bin, part, epoch)
		}},
		{"SeatPart", `""`, func() string { return fmt.Sprintf("%q", rt.SeatPart(fxPart)) }},
		{"seatRatio", fmt.Sprint(claim.PiecesPerCycle), func() string { return fmt.Sprint(h.eng.seatRatio(rt, claim)) }},
		{"cartOfThePart", "false", func() string { return fmt.Sprint(cartOfThePart(rt, claim)) }},
		{"seatEpoch", "0", func() string { return fmt.Sprint(seatEpoch(rt, fxBin)) }},
		{"drainOf", fmt.Sprint(DrainUnknown), func() string { return fmt.Sprint(drainOf(rt, true)) }},
		{"nodeStateOf", fmt.Sprint(SeatEmpty, DrainUnknown, false, false), func() string {
			st := nodeStateOf(rt, true, map[string]binAnswer{}, fxPress, now)
			return fmt.Sprint(st.Seat, st.Drain, st.Empty, st.Answered)
		}},
		{"landedHere", "false", func() string { return fmt.Sprint(landedHere(rt, now)) }},
		{"binOnNode", fmt.Sprint(binUnanswered), func() string {
			return fmt.Sprint(binOnNode(map[string]binAnswer{}, fxPress, rt, now))
		}},
		{"cellPlacementOutstanding", "true", func() string {
			return fmt.Sprint(h.eng.cellPlacementOutstanding(node, claim, steps))
		}},
		{"flipTargetReady", fxPress + " has no bin on it", func() string { return h.eng.flipTargetReady(node) }},
		{"the board's tile (NO BIN, its ratio, countWaits)", `no bin key, ratio 0, ""`, func() string {
			view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
			testutil.MustNoErr(t, err, "BuildView")
			for _, tile := range view.Nodes {
				if tile.Node.CoreNodeName != fxPress {
					continue
				}
				js, err := json.Marshal(tile.Runtime)
				testutil.MustNoErr(t, err, "marshal the tile's runtime")
				key := "no bin key"
				if strings.Contains(string(js), `"active_bin_id"`) {
					key = "a bin key"
				}
				return fmt.Sprintf("%s, ratio %d, %q", key, tile.BinRatio, tile.CountWaits)
			}
			return "no tile"
		}},
	} {
		if got := r.answer(); got != r.want {
			t.Errorf("%s = %s, want %s: an empty seat's answer", r.reader, got, r.want)
		}
	}
}

// TestProduceRelease_ACountOfZeroKeepsTheCartBound: a produce RELEASE with a
// count of 0 or less ships no ingest and leaves the cart bound and charged
// (the finalize's zero-count return): the next stroke lands on it.
func TestProduceRelease_ACountOfZeroKeepsTheCartBound(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	rt := runtimeOf(t, h.eng, h.nodeID)
	testutil.MustNoErr(t, seatClaimCount(h.db, h.nodeID, rt.ActiveClaimID, 0), "the seat counts 0")
	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
	if ingests, _ := listIngests(t, h.db); len(ingests) != 0 {
		t.Errorf("ingests = %d, want none at a count of 0", len(ingests))
	}
	charSPTick(h.eng, h.processID, activeStyleOf(t, h.eng, h.processID), 1)
	rt = runtimeOf(t, h.eng, h.nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != fxBin || rt.RemainingUOPCached != 1 || rt.PendingUOPDelta != 0 {
		t.Errorf("seat after a stroke = bin %v count %d hold %d, want bin %d charged to 1, none held",
			rt.ActiveBinID, rt.RemainingUOPCached, rt.PendingUOPDelta, fxBin)
	}
}

// TestConsumeRelease_KeepsTheCartBound: a consume RELEASE keeps its cart bound
// at its count until the lift, at any count.
func TestConsumeRelease_KeepsTheCartBound(t *testing.T) {
	t.Parallel()
	for _, n := range []int{7, 0} {
		t.Run(fmt.Sprintf("count %d", n), func(t *testing.T) {
			t.Parallel()
			h, _ := dropConsumeRelease(t, dispPartial(n))
			rt := runtimeOf(t, h.eng, h.nodeID)
			if rt.ActiveBinID == nil || *rt.ActiveBinID != fxBin || rt.RemainingUOPCached != n {
				t.Errorf("seat after the release = bin %v count %d, want bin %d at %d",
					rt.ActiveBinID, rt.RemainingUOPCached, fxBin, n)
			}
		})
	}
}

// TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves: a produce RELEASE
// keeps its cart on the seat closed (RuntimeState.ClosedBinID), written in the
// transaction that ships its count, with the pointer cleared. The closed cart
// ends when it leaves (the lift, Core's Released naming it), when a pointer
// write binds a cart (the next cart's landing, a person's count at the empty
// seat, a LOAD), and when a count Core made for it lands (Record Count's and
// CLEAR's write); Core's lifecycle count for it, its generation refresh, a
// Released or a count for another cart, and the strokes leave it. A RELEASE at
// a count of 0 and a consume RELEASE close nothing.
func TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves(t *testing.T) {
	t.Parallel()
	seat := func(t *testing.T, h *relHarness) string {
		t.Helper()
		rt := runtimeOf(t, h.eng, h.nodeID)
		return fmt.Sprintf("open %s, closed %s", binIDText(rt.ActiveBinID), binIDText(rt.ClosedBinID))
	}
	const other, next = int64(9999), int64(9101)
	closedCart := fmt.Sprintf("open none, closed %d", fxBin)
	for _, c := range []struct {
		name, want string
		act        func(t *testing.T, h *relHarness, styleID int64)
	}{
		{"nothing after the RELEASE", closedCart, func(*testing.T, *relHarness, int64) {}},
		{"the lift", "open none, closed none", func(_ *testing.T, h *relHarness, _ int64) { h.pickedUp("evac") }},
		{"Core's Released naming it", "open none, closed none", func(_ *testing.T, h *relHarness, _ int64) {
			h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, Released: true,
				Actor: protocol.ActorCoreLifecycle})
		}},
		{"Core's Released naming another cart", closedCart, func(_ *testing.T, h *relHarness, _ int64) {
			h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: other, CoreNodeName: fxPress, Released: true,
				Actor: protocol.ActorCoreLifecycle})
		}},
		{"the next cart's landing", fmt.Sprintf("open %d, closed none", next), func(_ *testing.T, h *relHarness, _ int64) {
			h.eng.HandleBinLanded(protocol.BinLanded{BinID: next, CoreNodeName: fxPress, Epoch: 1,
				OrderUUID: h.order("supply").UUID, PlacedSeq: testPlacedSeq.Add(1)})
		}},
		{"a person's count at the empty seat", fmt.Sprintf("open %d, closed none", fxBin), func(_ *testing.T, h *relHarness, _ int64) {
			h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, NewRemaining: 40,
				Epoch: releasedEpoch + 1, Actor: "operator"})
		}},
		{"a count Core made for it (Record Count's, CLEAR's)", "open none, closed none", func(t *testing.T, h *relHarness, _ int64) {
			rt := runtimeOf(t, h.eng, h.nodeID)
			landed, err := h.eng.setSeatCountLocked(processes.CarrierOf(rt), rt.ActiveClaimID, 40, fxBin, releasedEpoch+1, "")
			testutil.MustNoErr(t, err, "the count")
			if !landed {
				t.Error("the count did not land on the empty seat")
			}
		}},
		{"a count Core made for another cart", closedCart, func(t *testing.T, h *relHarness, _ int64) {
			rt := runtimeOf(t, h.eng, h.nodeID)
			_, err := h.eng.setSeatCountLocked(processes.CarrierOf(rt), rt.ActiveClaimID, 40, other, 1, "")
			testutil.MustNoErr(t, err, "the count")
		}},
		{"a LOAD", fmt.Sprintf("open %d, closed none", next), func(t *testing.T, h *relHarness, _ int64) {
			node, err := h.db.GetProcessNode(h.nodeID)
			testutil.MustNoErr(t, err, "read the node")
			rt := runtimeOf(t, h.eng, h.nodeID)
			bin := next
			h.eng.seatManuallyLoadedBin(node, rt, rt.ActiveClaimID, &bin, 1, 10, fxPart)
		}},
		{"Core's lifecycle count and generation refresh", closedCart, func(_ *testing.T, h *relHarness, _ int64) {
			h.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, NewRemaining: 0,
				Epoch: releasedEpoch + 1, Actor: protocol.ActorCoreLifecycle})
			h.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: releasedEpoch + 1})
		}},
		{"strokes", closedCart, func(_ *testing.T, h *relHarness, styleID int64) { strokes(h.eng, h.processID, styleID, 3) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, styleID := releasedProduce(t)
			c.act(t, h, styleID)
			if got := seat(t, h); got != c.want {
				t.Errorf("seat = %s, want %s", got, c.want)
			}
		})
	}
	t.Run("a RELEASE at a count of 0", func(t *testing.T) {
		t.Parallel()
		h := newRelHarness(t)
		pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
		rt := runtimeOf(t, h.eng, h.nodeID)
		testutil.MustNoErr(t, seatClaimCount(h.db, h.nodeID, rt.ActiveClaimID, 0), "the seat counts 0")
		testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
		if got, want := seat(t, h), fmt.Sprintf("open %d, closed none", fxBin); got != want {
			t.Errorf("seat = %s, want %s", got, want)
		}
	})
	for _, n := range []int{7, 0} {
		t.Run(fmt.Sprintf("a consume RELEASE of %d", n), func(t *testing.T) {
			t.Parallel()
			h, _ := dropConsumeRelease(t, dispPartial(n))
			if got, want := seat(t, h), fmt.Sprintf("open %d, closed none", fxBin); got != want {
				t.Errorf("seat = %s, want %s", got, want)
			}
		})
	}
}

// TestFinalize_TheIngestIsAnchoredAtTheRowThatClosedTheSeat: a produce
// RELEASE's ingest names the row of the station log its count was read at,
// the RELEASE row that closed the seat on the released cart, so Core can tell
// the strokes in the count from the strokes after it. With 2 strokes before
// the RELEASE and 3 after, the ingest counts fxCount+2 and names the RELEASE
// row of fxBin; every draw at or below that row charges fxBin, and none above
// it does (they name the closed cart and hold their parts).
func TestFinalize_TheIngestIsAnchoredAtTheRowThatClosedTheSeat(t *testing.T) {
	t.Parallel()
	const before, after = 2, 3
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
	styleID := activeStyleOf(t, h.eng, h.processID)
	strokes(h.eng, h.processID, styleID, before)
	testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "RELEASE")
	strokes(h.eng, h.processID, styleID, after)

	ingests, _ := listIngests(t, h.db)
	if len(ingests) != 1 {
		t.Fatalf("ingests = %d, want 1", len(ingests))
	}
	in := ingests[0]
	var kind string
	var cart sql.NullInt64
	err := h.db.QueryRow(`SELECT kind, json_extract(body, '$.cart') FROM station_log WHERE era = ? AND id = ?`,
		in.LogEra, in.LogID).Scan(&kind, &cart)
	if err != nil || kind != string(stationlog.KindRelease) || cart.Int64 != fxBin || in.Quantity != fxCount+before {
		t.Fatalf("the ingest counts %d at row %d/%d, a %q of cart %d (%v); want %d at the RELEASE row of cart %d",
			in.Quantity, in.LogEra, in.LogID, kind, cart.Int64, err, fxCount+before, fxBin)
	}
	rows, err := h.db.Query(`SELECT era, id, COALESCE(json_extract(body, '$.cart'), 0),
		COALESCE(json_extract(body, '$.out.charge'), 0) FROM station_log WHERE kind = ? ORDER BY era, id`,
		string(stationlog.KindDraw))
	testutil.MustNoErr(t, err, "read the draws")
	defer rows.Close()
	var below, above []string
	for rows.Next() {
		var era, id, c, charge int64
		testutil.MustNoErr(t, rows.Scan(&era, &id, &c, &charge), "scan a draw")
		row := fmt.Sprintf("%d/%d cart %d charge %d", era, id, c, charge)
		charged := c == fxBin && charge != 0
		if era < in.LogEra || era == in.LogEra && id <= in.LogID {
			below = append(below, row)
		} else {
			above = append(above, row)
		}
		if inCount := era < in.LogEra || era == in.LogEra && id <= in.LogID; inCount != charged {
			t.Errorf("draw %s: at or below the ingest's row %t, charges cart %d %t; want both or neither",
				row, inCount, fxBin, charged)
		}
	}
	testutil.MustNoErr(t, rows.Err(), "the draws")
	if len(below) != before || len(above) != after {
		t.Errorf("draws at or below the ingest's row %v, above it %v: want %d and %d", below, above, before, after)
	}
}

// TestProduceRelease_ABinTheStrokesFilledShipsAsTheClaimsPart: bin 77,
// recorded as PART-OLD at 0, is filled to the level, asked for and released.
// Every draw that filled it names PART-NEW, the part Core binds the bin to at
// its first stroke (the first draw records the seat it read: PART-OLD), and
// the release's ingest names PART-NEW, bin 77 and its count of 40.
func TestProduceRelease_ABinTheStrokesFilledShipsAsTheClaimsPart(t *testing.T) {
	t.Parallel()
	e, db, f := otherPartsProduction(t, "PART-OLD", 0)
	nodeID := f.node(t, "PROD")
	charges := []int{1, 39}
	for _, n := range charges {
		e.handleCounterDelta(CounterDeltaEvent{ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: int64(n)})
	}
	draws := drawsAt(t, db, nodeID)
	if len(draws) != len(charges) || draws[0].In.CartPart != "PART-OLD" {
		t.Fatalf("draws %+v, want %d, the first reading the bin as PART-OLD", draws, len(charges))
	}
	for i, d := range draws {
		if d.In.Part != "PART-NEW" || d.In.Role != protocol.ClaimRoleProduce || d.Out.Charge != charges[i] {
			t.Errorf("draw %d: part %q, role %q, charge %d, want PART-NEW, produce, %d", i, d.In.Part, d.In.Role,
				d.Out.Charge, charges[i])
		}
	}
	e.sweepCellLevels()
	live, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the position's orders")
	if len(live) != 1 {
		t.Fatalf("at the level the keeper made %d order(s), want 1", len(live))
	}
	markStaged(t, db, live[0].ID)
	testutil.MustNoErr(t, e.ReleaseOrderWithLineside(live[0].ID, ReleaseDisposition{CalledBy: "Pat"}), "RELEASE")
	ingests, _ := listIngests(t, db)
	if len(ingests) != 1 || ingests[0].PayloadCode != "PART-NEW" || ingests[0].BinID != 77 || ingests[0].Quantity != 40 {
		t.Errorf("the release shipped %+v, want one ingest of PART-NEW, bin 77, 40", ingests)
	}
}
