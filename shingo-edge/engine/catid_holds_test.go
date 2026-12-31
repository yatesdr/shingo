// catid_holds_test.go — a counted stroke Shingo cannot place by the PLC's
// part draws no cart, its draw row its record; its production record still
// ships.
package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// holdRig is attributeRig with A proven (1001 observed), the event handlers
// wired, and the produce node's seat empty (no cart) — a draw there would be
// the seat hold.
func holdRig(t *testing.T, live string) (eng *Engine, pid, a, b, produceNode int64) {
	t.Helper()
	eng, pid, a, b, _ = attributeRig(t, live, "1001")
	eng.wireEventHandlers()
	nodes, err := eng.db.ListProcessNodesByProcess(pid)
	testutil.MustNoErr(t, err, "nodes")
	return eng, pid, a, b, nodes[0].ID
}

// strokeAt counts one delta the way the poll does: attributed first.
func strokeAt(eng *Engine, pid, pointStyle int64, delta int64) plc.TickIdentity {
	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, pointStyle)
	countStrokes(eng, CounterDeltaEvent{ProcessID: pid, StyleID: id.StyleID, CATID: id.CATID, Kind: id.Kind, Delta: delta})
	return id
}

// cartNode adds a consume node the style claims for part, with a cart of
// cartPart (known) holding 40.
func cartNode(t *testing.T, eng *Engine, pid, styleID int64, name, part, cartPart string, bin int64) int64 {
	t.Helper()
	nodeID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: name, Code: name, Name: name, Enabled: true})
	testutil.MustNoErr(t, err, "node "+name)
	claimID, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: styleID, CoreNodeName: name, Role: "consume",
		SwapMode: "simple", PayloadCode: part, UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "claim "+name)
	_, err = eng.db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime "+name)
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, new(bin), 40), "cart "+name)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeLinesidePayload(nodeID, cartPart, true, "test"), "cart part "+name)
	return nodeID
}

// pinnedStyle creates a style whose set is catid.
func pinnedStyle(t *testing.T, eng *Engine, pid int64, name, catid string) int64 {
	t.Helper()
	id, err := eng.db.CreateStyle(name, "", pid)
	testutil.MustNoErr(t, err, "style "+name)
	testutil.MustNoErr(t, eng.db.SetStyleExpectedCATID(id, catid), "pin "+name)
	return id
}

// ledgerLine is one draw no cart took: its position ("cell" for the cell's
// whole draw), its arm, the strokes' parts (Ledger, the wrong part, or Logged,
// no cart of its part), the stroke's part and the PLC's part's place.
type ledgerLine struct {
	node string
	kind protocol.StrokeKind
	qty  int
	part string
	plc  protocol.PLCPart
}

// ledgerLines is every draw no cart took, oldest first.
func ledgerLines(t *testing.T, db *store.DB) []ledgerLine {
	t.Helper()
	var out []ledgerLine
	for _, row := range logRows(t, db) {
		if row.Kind != string(stationlog.KindDraw) {
			continue
		}
		var d stationlog.Draw
		testutil.MustNoErr(t, json.Unmarshal([]byte(row.Body), &d), "decode a draw")
		if q := d.Out.Ledger + d.Out.Logged; q > 0 {
			node := d.Node
			if d.Seat == 0 {
				node = "cell"
			}
			out = append(out, ledgerLine{node: node, kind: d.Out.Kind, qty: q, part: d.In.Part, plc: d.In.PLCPart})
		}
	}
	return out
}

func hourlyUnder(t *testing.T, eng *Engine, pid, styleID int64) int64 {
	t.Helper()
	bucket := counters.HourBucket(time.Now())
	rows, err := eng.db.ListHourlyCounts(pid, styleID, bucket-3600, bucket+3600)
	testutil.MustNoErr(t, err, "hourly")
	n := int64(0)
	for _, r := range rows {
		n += r.Delta
	}
	return n
}

// landOn lands the process on style to through the door, forced (the rig's
// produce node would gate it).
func landOn(t *testing.T, eng *Engine, pid, from, to int64) int64 {
	t.Helper()
	coID, err := eng.changeoverService.Create(pid, &from, to, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "open a changeover")
	_, err = eng.completeCutover(pid, coID, triggeredManual, CutoverForced)
	testutil.MustNoErr(t, err, "land it")
	return coID
}

// TestHold_HeldTickStillShipsUnderTodaysStyle: a stroke on a CATID no style
// runs counts the hour under the running style, draws no cart and writes no
// seat hold; each stroke's draw is the cell's whole draw (seat 0), its draw
// row its record. Before, the walk charged it to the running style's seat.
func TestHold_HeldTickStillShipsUnderTodaysStyle(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, pn := holdRig(t, "1007")
	if id := strokeAt(eng, pid, a, 3); id.Kind != plc.TickHeld || id.StyleID != a {
		t.Fatalf("attribution = %+v, want held on A", id)
	}
	strokeAt(eng, pid, a, 1)
	if n := hourlyUnder(t, eng, pid, a); n != 4 {
		t.Errorf("hourly under A = %d, want 4: the record ships", n)
	}
	if rt := runtimeOf(t, eng, pn); rt.PendingUOPDelta != 0 || rt.RemainingUOPCached != 50 {
		t.Errorf("seat after held strokes: pending %d, count %d, want 0 and 50", rt.PendingUOPDelta, rt.RemainingUOPCached)
	}
	want := []ledgerLine{{"cell", protocol.StrokeWrongPart, 3, "", protocol.PLCPartUnplaced},
		{"cell", protocol.StrokeWrongPart, 1, "", protocol.PLCPartUnplaced}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Fatalf("draws no cart took = %+v, want the cell's two held draws of 3 and 1", got)
	}
}

// TestHold_OffPlanChargesNoCartHoldsEveryShare: a stroke on one other style's
// part charges none of that style's carts, of its part or another, and its
// share at each of its nodes is a draw row of the wrong part. Before, the
// carts of its part were charged.
func TestHold_OffPlanChargesNoCartHoldsEveryShare(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := holdRig(t, "1003")
	s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
	var same, other []int64
	for i := 0; i < 3; i++ {
		same = append(same, cartNode(t, eng, pid, s, fmt.Sprintf("S-SAME-%d", i), "PART-S", "PART-S", int64(9501+i)))
	}
	for i := 0; i < 2; i++ {
		other = append(other, cartNode(t, eng, pid, s, fmt.Sprintf("S-OTHER-%d", i), "PART-S", "PART-A", int64(9601+i)))
	}
	if id := strokeAt(eng, pid, a, 2); id.Kind != plc.TickOffPlan || id.StyleID != s {
		t.Fatalf("attribution = %+v, want off-plan on S", id)
	}
	every := append(append([]int64{}, same...), other...)
	for _, n := range every {
		if got := runtimeOf(t, eng, n).RemainingUOPCached; got != 40 {
			t.Errorf("S's cart at node %d = %d, want 40 (held)", n, got)
		}
	}
	var want []ledgerLine
	for _, name := range []string{"S-SAME-0", "S-SAME-1", "S-SAME-2", "S-OTHER-0", "S-OTHER-1"} {
		want = append(want, ledgerLine{name, protocol.StrokeWrongPart, 2, "PART-S", protocol.PLCPartOther})
	}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Fatalf("draws no cart took = %+v, want the five nodes' shares of 2 PART-S", got)
	}
	if n := hourlyUnder(t, eng, pid, s); n != 2 {
		t.Errorf("hourly under S = %d, want 2", n)
	}
}

// TestHold_UnprovenActiveSetNeverHolds: with the running style's set never
// seen on the PLC, a stroke on another style's part is today's, and nothing
// is held.
func TestHold_UnprovenActiveSetNeverHolds(t *testing.T) {
	t.Parallel()
	eng, _, pid, a, _, cm := healthRig(t, "1003")
	eng.tickMonitor.Store(cm)
	eng.wireEventHandlers()
	s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
	cartNode(t, eng, pid, s, "S-OTHER", "PART-S", "PART-A", 9701)
	if id := strokeAt(eng, pid, a, 1); id.Kind != plc.TickToday || id.StyleID != a {
		t.Fatalf("attribution = %+v, want today on A", id)
	}
	if got := ledgerLines(t, eng.db); len(got) != 0 {
		t.Errorf("draws no cart took = %+v, want none", got)
	}
	// And the 'no part' value: a -1 stroke is today's, never held.
	setLive(cm, pid, "-1")
	if id := strokeAt(eng, pid, a, 1); id.Kind != plc.TickToday {
		t.Errorf("-1 attribution = %+v, want today", id)
	}
	if got := ledgerLines(t, eng.db); len(got) != 0 {
		t.Errorf("draws no cart took after -1 = %+v, want none", got)
	}
}

// TestHold_NeverWritesTheSeatHold: neither a held stroke nor an off-plan
// share held at a node writes the node's seat hold (pending_uop_*), which is
// one slot for one cart's absent carrier. Before, a held stroke walked under
// the running style into the empty seat's pending.
func TestHold_NeverWritesTheSeatHold(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, pn := holdRig(t, "1007")
	strokeAt(eng, pid, a, 2)
	s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
	empty, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "S-EMPTY", Code: "S-EMPTY", Name: "S-EMPTY", Enabled: true})
	testutil.MustNoErr(t, err, "node")
	claimID, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: s, CoreNodeName: "S-EMPTY", Role: "consume",
		SwapMode: "simple", PayloadCode: "PART-S", UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "claim")
	_, err = eng.db.EnsureProcessNodeRuntime(empty)
	testutil.MustNoErr(t, err, "runtime")
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBin(empty, &claimID, nil, 0), "an empty seat")
	setLive(eng.catidMon, pid, "1003")
	eng.catidMon.snapshots.Store(pid, &catidSnapshot{value: "1003", lastOK: time.Now(), observed: set("1001")})
	if id := strokeAt(eng, pid, a, 3); id.Kind != plc.TickOffPlan {
		t.Fatalf("attribution = %+v, want off-plan", id)
	}
	for _, n := range []int64{pn, empty} {
		if rt := runtimeOf(t, eng, n); rt.PendingUOPDelta != 0 || rt.PendingUOPPayload != "" {
			t.Errorf("node %d seat hold = %d %q, want none", n, rt.PendingUOPDelta, rt.PendingUOPPayload)
		}
	}
	want := []ledgerLine{{"cell", protocol.StrokeWrongPart, 2, "", protocol.PLCPartUnplaced},
		{"S-EMPTY", protocol.StrokeWrongPart, 3, "PART-S", protocol.PLCPartOther}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Errorf("draws no cart took = %+v, want the held draw and the empty seat's off-plan share", got)
	}
}

// TestHold_OffPlanStrokeAtAnABPairHoldsOneShare: an off-plan stroke at an A/B
// pair whose carts are not its style's part draws one share, the lit side's:
// the dark side is skipped first, as for any stroke. Before, both sides held
// one.
func TestHold_OffPlanStrokeAtAnABPairHoldsOneShare(t *testing.T) {
	t.Parallel()
	r := newPairRig(t)
	r.consume("O-A", "O-B", protocol.SwapModeSequential, true)
	r.consume("O-B", "O-A", protocol.SwapModeSequential, false)
	s, err := r.db.CreateStyle("OFF-STYLE", "", r.pid)
	testutil.MustNoErr(t, err, "style")
	for _, side := range [][2]string{{"O-A", "O-B"}, {"O-B", "O-A"}} {
		_, err := upsertClaimRetiredMode(r.db, processes.NodeClaimInput{StyleID: s, CoreNodeName: side[0], Role: "consume",
			SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-S", UOPCapacity: 100, InboundSource: "SRC",
			OutboundDestination: "DST", PairedCoreNode: side[1]})
		testutil.MustNoErr(t, err, "claim "+side[0])
	}
	countStrokes(r.eng, CounterDeltaEvent{ProcessID: r.pid, StyleID: s, Delta: 2, CATID: "1003", Kind: plc.TickOffPlan})
	want := []ledgerLine{{"O-A", protocol.StrokeWrongPart, 2, "PART-S", protocol.PLCPartOther}}
	if got := ledgerLines(t, r.db); !slices.Equal(got, want) {
		t.Errorf("draws no cart took = %+v, want one share of 2 at the lit side", got)
	}
}

// wrongPartBands are the strokes the wrong-part pins take, 1, 5, 10, 25 and
// 50% of the pack (100) of the position they take them at.
var wrongPartBands = []int64{1, 5, 10, 25, 50}

// emptyNode adds a consume position the style claims for part, pack 100,
// with the claim's seat and no cart.
func emptyNode(t *testing.T, eng *Engine, pid, styleID int64, name, part string) int64 {
	t.Helper()
	nodeID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: name, Code: name, Name: name, Enabled: true})
	testutil.MustNoErr(t, err, "node "+name)
	claimID, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: styleID, CoreNodeName: name, Role: "consume",
		SwapMode: "simple", PayloadCode: part, UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "claim "+name)
	_, err = eng.db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime "+name)
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, nil, 0), "an empty seat "+name)
	return nodeID
}

// TestNoCart_AStrokeOnASeatChangedSinceItsReadReReadsIt: a consume stroke read
// the seat empty, and a cart of its part landed before the count wrote it. The
// no-cart write refuses the changed seat (processes.SeatStillAsRead), and the
// stroke re-reads it and charges the cart that stands there now: one charged
// draw, no no-cart draw.
func TestNoCart_AStrokeOnASeatChangedSinceItsReadReReadsIt(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := holdRig(t, "1001")
	nodeID := emptyNode(t, eng, pid, a, "NC-RACE", "PART-A")
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	claim, err := eng.db.GetStyleNodeClaimByNode(a, "NC-RACE")
	testutil.MustNoErr(t, err, "claim")
	stale := runtimeOf(t, eng, nodeID)
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claim.ID, new(int64(9981)), 40), "a cart lands")
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-A", true, "landing"), "its part")

	var charged int
	testutil.MustNoErr(t, eng.inCountTx(func() error {
		_, charged = eng.chargeOrLog(node, stale, claim, tickScope{processID: pid, styleID: a}, 2)
		return nil
	}), "the count")
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; charged != 2 || got != 38 {
		t.Errorf("charged %d, cart %d; want 2 and 38: the stroke re-reads the seat and charges the cart there", charged, got)
	}
	if got := ledgerLines(t, eng.db); len(got) != 0 {
		t.Errorf("draws no cart took = %+v, want none: a cart stood there when the stroke was written", got)
	}
}

// drawsAt is the log's draws at the seat of node, oldest first.
func drawsAt(t *testing.T, db *store.DB, node int64) []stationlog.Draw {
	t.Helper()
	var out []stationlog.Draw
	for _, row := range logRows(t, db) {
		if row.Kind != string(stationlog.KindDraw) {
			continue
		}
		var d stationlog.Draw
		testutil.MustNoErr(t, json.Unmarshal([]byte(row.Body), &d), "decode a draw")
		if d.Seat == node {
			out = append(out, d)
		}
	}
	return out
}

// drawnAt is the strokes no cart took at the position, as its draw rows record
// them: each draw's Logged (no cart of its part) and Ledger (the wrong part).
func drawnAt(t *testing.T, db *store.DB, node int64) int64 {
	t.Helper()
	n := int64(0)
	for _, d := range drawsAt(t, db, node) {
		n += int64(d.Out.Logged + d.Out.Ledger)
	}
	return n
}

// seatDrawn is a position's cart, hold and logged strokes, the last read from
// its draw rows (drawnAt).
func seatDrawn(t *testing.T, eng *Engine, nodeID int64) seat55 {
	t.Helper()
	rt := runtimeOf(t, eng, nodeID)
	return seat55{cart: rt.RemainingUOPCached, hold: rt.PendingUOPDelta, logged: drawnAt(t, eng.db, nodeID)}
}

// wantWrongPartRecord fails unless the seat's one draw is n strokes of part,
// the PLC's part there, with the outcome wrong part and no cart charged, and
// no other draw went uncharged.
func wantWrongPartRecord(t *testing.T, eng *Engine, node int64, part string, n int64) {
	t.Helper()
	ds := drawsAt(t, eng.db, node)
	if len(ds) != 1 {
		t.Fatalf("%d strokes: %d draws at the seat, want 1: %+v", n, len(ds), ds)
	}
	d := ds[0]
	if d.In.Part != part || d.In.PLCPart != protocol.PLCPartOther || d.Out.Kind != protocol.StrokeWrongPart ||
		int64(d.Out.Ledger) != n || d.Out.Charge != 0 {
		t.Errorf("%d strokes: draw in %+v out %+v, want %d of %s, the PLC's part, wrong part, no cart charged",
			n, d.In, d.Out, n, part)
	}
	if got := ledgerLines(t, eng.db); len(got) != 1 {
		t.Errorf("%d strokes: draws no cart took = %+v, want the seat's one", n, got)
	}
}

// TestWrongPart_NoCartIsRecordedUnderThePLCsPart: an off-plan stroke at a
// position the PLC's style claims, with no cart there, charges no cart and is
// recorded under the PLC's part: the draw names the part with the outcome
// wrong part, and the hour's row is the PLC's style's, not the running
// style's.
func TestWrongPart_NoCartIsRecordedUnderThePLCsPart(t *testing.T) {
	t.Parallel()
	for _, n := range wrongPartBands {
		eng, pid, a, _, _ := holdRig(t, "1003")
		s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
		node := emptyNode(t, eng, pid, s, "S-EMPTY", "PART-S")
		if id := strokeAt(eng, pid, a, n); id.Kind != plc.TickOffPlan || id.StyleID != s {
			t.Fatalf("%d strokes: attribution = %+v, want off-plan on S", n, id)
		}
		if rt := runtimeOf(t, eng, node); rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 || rt.PendingUOPDelta != 0 {
			t.Errorf("%d strokes: the seat %+v, want no cart, no count and no seat hold", n, rt)
		}
		wantWrongPartRecord(t, eng, node, "PART-S", n)
		if got, gotA := hourlyUnder(t, eng, pid, s), hourlyUnder(t, eng, pid, a); got != n || gotA != 0 {
			t.Errorf("%d strokes: hourly under S %d and under A %d, want %d and 0", n, got, gotA, n)
		}
	}
}

// TestWrongPart_ACartAtTheSeatIsNotCharged: an off-plan stroke at a position
// the PLC's style claims, with a cart of its part there, charges no cart and is
// recorded under the PLC's part, as with none: the cart keeps its count, the
// draw names the part with the outcome wrong part, and the hour's row is the
// PLC's style's. Before, the cart was charged: a guess at which cart the PLC
// draws while another style's part runs.
func TestWrongPart_ACartAtTheSeatIsNotCharged(t *testing.T) {
	t.Parallel()
	for _, n := range wrongPartBands {
		eng, pid, a, _, _ := holdRig(t, "1003")
		s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
		node := cartNode(t, eng, pid, s, "S-CART", "PART-S", "PART-S", 9801)
		if id := strokeAt(eng, pid, a, n); id.Kind != plc.TickOffPlan || id.StyleID != s {
			t.Fatalf("%d strokes: attribution = %+v, want off-plan on S", n, id)
		}
		if got := runtimeOf(t, eng, node).RemainingUOPCached; got != 40 {
			t.Errorf("%d strokes: the cart of the PLC's part = %d, want 40: no cart is charged by guess", n, got)
		}
		wantWrongPartRecord(t, eng, node, "PART-S", n)
		if got, gotA := hourlyUnder(t, eng, pid, s), hourlyUnder(t, eng, pid, a); got != n || gotA != 0 {
			t.Errorf("%d strokes: hourly under S %d and under A %d, want %d and 0", n, got, gotA, n)
		}
	}
}

// TestWrongPart_ACommonPositionsCartIsCharged: an off-plan stroke at a position
// whose claim names the same part under the running style and the PLC's style
// charges the cart of that part there, as a planned stroke would: the part
// drawn there is not in doubt whichever style the PLC runs, so the charge is
// no guess. The cart counts down, the draw is charged, no draw goes
// uncharged, and the hour's row is the PLC's style's. So it is of a bare cart
// whose LOAD of that part waits for Core.
func TestWrongPart_ACommonPositionsCartIsCharged(t *testing.T) {
	t.Parallel()
	for i, n := range append(wrongPartBands, wrongPartBands...) {
		eng, pid, a, _, _ := holdRig(t, "1003")
		s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
		loads := i >= len(wrongPartBands)
		node := cartNode(t, eng, pid, s, "COMMON", "PART-C", map[bool]string{false: "PART-C", true: ""}[loads], 9901)
		if loads {
			actAt(t, eng.db, node, "a1", protocol.AskBinLoad, 9901, protocol.BinLoadRequest{NodeName: "COMMON", BinID: 9901, PayloadCode: "PART-C"}, 0)
			adoptActs(eng)
		}
		_, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: a, CoreNodeName: "COMMON", Role: "consume",
			SwapMode: "simple", PayloadCode: "PART-C", UOPCapacity: 100, InboundSource: "SRC"})
		testutil.MustNoErr(t, err, "A's claim of the common part")
		if id := strokeAt(eng, pid, a, n); id.Kind != plc.TickOffPlan || id.StyleID != s {
			t.Fatalf("%d strokes: attribution = %+v, want off-plan on S", n, id)
		}
		if got := int64(runtimeOf(t, eng, node).RemainingUOPCached); got != 40-n {
			t.Errorf("%d strokes: the common position's cart = %d, want %d: its part is drawn there either way", n, got, 40-n)
		}
		if got := ledgerLines(t, eng.db); len(got) != 0 {
			t.Errorf("%d strokes: draws no cart took = %+v, want none", n, got)
		}
		ds := drawsAt(t, eng.db, node)
		if len(ds) != 1 || ds[0].In.Part != "PART-C" || ds[0].Out.Kind != protocol.StrokeCharged ||
			int64(ds[0].Out.Charge) != n || ds[0].Out.Ledger != 0 {
			t.Errorf("%d strokes: draws %+v, want one charging %d of PART-C to the cart", n, ds, n)
		}
		if got := hourlyUnder(t, eng, pid, s); got != n {
			t.Errorf("%d strokes: hourly under S %d, want %d", n, got, n)
		}
	}
}
