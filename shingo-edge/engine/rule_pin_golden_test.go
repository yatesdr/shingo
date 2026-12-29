package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// The rule pin. Each row drives strokes through the PLC's emit path (strokeAt)
// on a real SQLite file, or a RELEASE through the pair click (relHarness), and
// reads what the engine wrote: the runtime row, the pile, the sink's bin
// deltas, hold_dropped rows, hourly_counts and the strokes' draw rows
// (rowDraws). Its labels (checkLabel, checked against the writes both ways):
// charged, held (a produce hold, or a draw of a part no style makes), pile,
// logged no cart, dropped, wrong part, strict at the pack (chargeStrict) and
// stop (the HoldStopped arms). Landing, lift, cutover, flip, sweep and restart
// are setup.

var updateRulePinGolden = flag.Bool("update-rule-pin-golden", false,
	"rewrite testdata/rule-pin.golden.txt")

// TestRulePin_TodaysOutcomeOfEveryStrokeAndRelease renders the pin twice, in
// parallel, compares the renders, then the golden. Regenerate, then read the
// diff: go test ./engine -run TestRulePin_TodaysOutcomeOfEveryStrokeAndRelease
// -update-rule-pin-golden
//
// cost: about 360 rows, each on a cell of its own on one SQLite file (a
// fresh release harness per RELEASE row), through the PLC's emit path and
// read back from the file, rendered twice for the determinism pass: about 9 s.
func TestRulePin_TodaysOutcomeOfEveryStrokeAndRelease(t *testing.T) {
	t.Parallel()
	var renders [2]string
	t.Run("render", func(t *testing.T) {
		for i := range renders {
			t.Run(fmt.Sprint(i+1), func(t *testing.T) {
				t.Parallel()
				renders[i] = renderRulePin(t)
			})
		}
	})
	if t.Failed() {
		return
	}
	got := renders[0]
	if renders[1] != got {
		t.Fatalf("the rule pin's rendering is not deterministic:\n--- first\n%s\n--- second\n%s", got, renders[1])
	}
	path := filepath.Join("testdata", "rule-pin.golden.txt")
	if *updateRulePinGolden {
		testutil.MustNoErr(t, os.WriteFile(path, []byte(got), 0o644), "write golden")
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no %s (%v); regenerate with go test ./engine -run TestRulePin_TodaysOutcomeOfEveryStrokeAndRelease -update-rule-pin-golden", path, err)
	}
	wantLines := strings.Split(string(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))), "\n")
	gotLines := strings.Split(got, "\n")
	for i := 0; i < max(len(wantLines), len(gotLines)); i++ {
		w, g := "(none)", "(none)"
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if w != g {
			t.Fatalf("%s line %d moved: a stroke or a RELEASE has another outcome, or the seat after it differs.\n"+
				"  golden: %s\n  today:  %s\nIf the move is meant, regenerate with go test ./engine -run "+
				"TestRulePin_TodaysOutcomeOfEveryStrokeAndRelease -update-rule-pin-golden and read the diff.", path, i+1, w, g)
		}
	}
}

// rulePin is one rendering: the tick walk golden's harness (golden: its cells,
// claims and recording sink) on a file it can reopen, the CATID monitor the
// part rows publish their reads on, and the carts by the names the golden
// prints.
type rulePin struct {
	g    *golden
	path string
	cm   *catidMonitor
	// cells made so far, for the next cell's prefix.
	cells int
	// bins names each cart by its cell's order of arrival (c1, c2, ...).
	bins    map[int64]string
	nextBin int64
	// seq is the placement stamp the next landing carries.
	seq int64
}

// pinCell is one cell of the table, the golden's cell, with its seats by the
// name the golden prints and its styles by name.
type pinCell struct {
	*gwCell
	prefix string
	carts  int
	seats  map[string]*pinSeat
	order  []string
	styles map[int64]string
}

// pinSeat is one seat of a cell: its node, its claim under the cell's style,
// and the claim's pack (the strict check's).
type pinSeat struct {
	name   string
	nodeID int64
	core   string
	claim  int64
	pack   int
}

func renderRulePin(t *testing.T) string {
	t.Helper()
	path := testdb.Path(t)
	db, err := store.OpenMigrated(path)
	testutil.MustNoErr(t, err, "open the pin's file")
	g := &golden{t: t, db: db, names: map[int64]string{}}
	p := &rulePin{g: g, path: path, bins: map[int64]string{}, nextBin: 50000, seq: 1 << 30}
	t.Cleanup(func() { _ = p.g.db.Close() })
	p.start(db)

	p.consumeRows()
	p.pairRows()
	p.stationRows()
	p.produceRows()
	p.marginRows()
	p.partRows()
	p.strictShapeRows()
	p.namedTestRows()
	p.releaseRows()
	p.restartRows()
	return g.out.String()
}

// start builds the engine over db as testEngine does, with the recording sink
// writing the slot verbs through, the handlers subscribed and a CATID monitor
// published for the poll with no process on it.
func (p *rulePin) start(db *store.DB) {
	g := p.g
	g.db = db
	g.eng = testEngine(g.t, db)
	g.sink = &fakeDeltaSink{db: db}
	g.eng.SetInventoryDeltaSink(g.sink)
	g.eng.wireEventHandlers()
	p.cm = &catidMonitor{eng: g.eng, states: map[int64]*catidState{}}
	g.eng.tickMonitor.Store(p.cm)
}

// ── cells ───────────────────────────────────────────────────────────────

// cell seeds one cell through the golden's cell: spot names are prefixed so
// every core node is the file's own, and each spot with a cart (bin != 0) gets
// a fresh cart, its part recorded as the claim's.
func (p *rulePin) cell(spots ...gwSpot) *pinCell {
	p.g.t.Helper()
	p.cells++
	prefix := fmt.Sprintf("RP%03d", p.cells)
	c := &pinCell{prefix: prefix, seats: map[string]*pinSeat{}, styles: map[int64]string{}}
	short := make([]string, len(spots))
	for i := range spots {
		short[i] = spots[i].name
		spots[i].name = prefix + "_" + spots[i].name
		if spots[i].paired != "" {
			spots[i].paired = prefix + "_" + spots[i].paired
		}
		if spots[i].bin != 0 {
			spots[i].bin = p.newCart(c)
		}
	}
	c.gwCell = p.g.cell(prefix, spots...)
	c.styles[c.style] = "STYLE"
	for i, s := range spots {
		seat := &pinSeat{name: short[i], nodeID: c.nodes[s.name], core: s.name, claim: c.claims[s.name], pack: s.capacity}
		c.seats[short[i]], c.order = seat, append(c.order, short[i])
		if s.bin != 0 {
			testutil.MustNoErr(p.g.t, p.g.db.SetProcessNodeRuntimeLinesidePayload(seat.nodeID, s.part, true, "test"), "cart part")
		}
	}
	return c
}

// newCart is a cart id no other cell holds, named in c's order of arrival.
func (p *rulePin) newCart(c *pinCell) int64 {
	p.nextBin++
	c.carts++
	p.bins[p.nextBin] = fmt.Sprintf("c%d", c.carts)
	return p.nextBin
}

func (c *pinCell) seat(name string) *pinSeat { return c.seats[name] }

// one is the cell's only seat.
func (c *pinCell) one() *pinSeat { return c.seats[c.order[0]] }

// exec runs a fixture statement.
func (p *rulePin) exec(what, q string, args ...any) {
	p.g.t.Helper()
	_, err := p.g.db.DB.Exec(q, args...)
	testutil.MustNoErr(p.g.t, err, what)
}

// strictClaim sets the seat's claim strict at tolerance tol and hold limit
// limit (strict false clears all three).
func (p *rulePin) strictClaim(s *pinSeat, strict bool, tol, limit int) {
	p.exec("strict "+s.name, `UPDATE style_node_claims SET strict_pack=?, pack_tolerance_pct=?, hold_limit=? WHERE id=?`,
		strict, tol, limit, s.claim)
}

// hold seeds the seat's hold of n of part.
func (p *rulePin) hold(s *pinSeat, n int, part string) {
	p.g.t.Helper()
	testutil.MustNoErr(p.g.t, seatHold(p.g.db, s.nodeID, n, part), "hold "+s.name)
}

// stop sets the seat's stop flag (a throw-away's).
func (p *rulePin) stop(s *pinSeat) {
	p.g.t.Helper()
	testutil.MustNoErr(p.g.t, processes.StopSeatHold(p.g.db.DB, s.nodeID, ""), "stop "+s.name)
}

// lift is the robot's lift of the seat's cart (carrierLeft): the seat empty,
// its departure marked.
func (p *rulePin) lift(s *pinSeat) {
	p.g.t.Helper()
	testutil.MustNoErr(p.g.t, p.g.eng.carrierLeft(s.nodeID, s.core), "lift "+s.name)
}

// coming stores a live plain order delivering a cart to the seat: a cart
// coming (store.DB.LiveOrderPlacing). Returns its uuid.
func (p *rulePin) coming(s *pinSeat) string {
	p.g.t.Helper()
	id := p2Order(p.g.t, p.g.db, protocol.StatusInTransit, s.core, nil, false)
	o, err := p.g.db.GetOrder(id)
	testutil.MustNoErr(p.g.t, err, "read the coming order")
	return o.UUID
}

// land is Core's landing of a new cart of count at the seat (uuid: the order
// that delivered it, "" for none), stamped newer than any before.
func (p *rulePin) land(c *pinCell, s *pinSeat, count int, uuid string) int64 {
	p.seq++
	bin := p.newCart(c)
	p.g.eng.HandleBinLanded(protocol.BinLanded{BinID: bin, CoreNodeName: s.core, Count: count, Epoch: 1,
		OrderUUID: uuid, PlacedSeq: p.seq})
	return bin
}

// stroke is one counted poll of delta at the cell's counter, as the PLC
// manager makes it (strokeAt): attributed under the cell's style, emitted.
func (p *rulePin) stroke(c *pinCell, delta int64) func() {
	return func() { strokeAt(p.g.eng, c.pid, c.style, delta) }
}

// ── the rows ────────────────────────────────────────────────────────────

// seatSnap is one seat as a row reads it, before or after.
type seatSnap struct {
	rt   *processes.RuntimeState
	pile int
}

// rowMark is what a row reads before its act, to print what the act wrote.
type rowMark struct {
	seats          map[string]seatSnap
	hourly         map[int64]int64
	binCalls, pile int
	log            int64
	dropped        stationlog.Ref
}

// row runs act on the cell and prints one line per seat (labels in the cell's
// seat order): the row's name, the label, the seat before and after, and what
// the engine wrote there. Each label is checked against the writes.
func (p *rulePin) row(c *pinCell, name string, act func(), labels ...string) {
	p.g.t.Helper()
	if len(labels) != len(c.order) {
		p.g.t.Fatalf("row %q: %d labels for %d seats", name, len(labels), len(c.order))
	}
	m := p.mark(c)
	act()
	hourly := p.hourly(c)
	draws := p.rowDraws(m.log)
	for i, sn := range c.order {
		s := c.seats[sn]
		before, after := m.seats[sn], p.snap(s)
		w := p.writes(c, s, m, before, after, draws[s.nodeID])
		if i == 0 {
			// The cell's writes (hourly_counts) ride on its first seat's line.
			w.cell = append(w.cell, p.hourlyDiff(c, m.hourly, hourly)...)
		}
		label := labels[i]
		p.checkLabel(name, s, label, before, after, w, draws[0].held)
		head := name
		if len(c.order) > 1 {
			head += " [" + sn + "]"
		}
		writes := strings.Join(append(w.lines, w.cell...), "; ")
		if writes == "" {
			writes = "nothing"
		}
		fmt.Fprintf(&p.g.out, "%s | %s | %s -> %s | %s\n", head, label, p.seatText(before), p.seatText(after), writes)
	}
}

// section starts a block of rows.
func (p *rulePin) section(title string) { fmt.Fprintf(&p.g.out, "\n== %s\n", title) }

func (p *rulePin) mark(c *pinCell) rowMark {
	p.g.t.Helper()
	m := rowMark{seats: map[string]seatSnap{}, hourly: p.hourly(c), log: p.logHead(), dropped: p.dropMark()}
	for _, sn := range c.order {
		m.seats[sn] = p.snap(c.seats[sn])
	}
	p.g.sink.mu.Lock()
	m.binCalls, m.pile = len(p.g.sink.binCalls), len(p.g.sink.bucketCalls)
	p.g.sink.mu.Unlock()
	return m
}

func (p *rulePin) snap(s *pinSeat) seatSnap {
	p.g.t.Helper()
	rt, err := p.g.db.GetProcessNodeRuntime(s.nodeID)
	testutil.MustNoErr(p.g.t, err, "seat "+s.name)
	bs, err := p.g.db.ListLinesideBuckets(s.nodeID)
	testutil.MustNoErr(p.g.t, err, "pile "+s.name)
	n := 0
	for _, b := range bs {
		if b.State == "active" {
			n += b.Qty
		}
	}
	return seatSnap{rt: rt, pile: n}
}

// seatDraws is what one act's draw rows at one seat say no cart took: a
// stroke logged with no cart, a share of the wrong part, a held stroke (a
// part no style makes), and the strokes no cart took and no hold kept
// (protocol.StrokeOutcome.Stretch).
type seatDraws struct {
	noCart, wrongPart, held bool
	stretch                 int
}

// rowDraws is the draw rows written since the log's row mark, by seat (0: the
// cell's, a held stroke no seat takes).
func (p *rulePin) rowDraws(mark int64) map[int64]seatDraws {
	p.g.t.Helper()
	rows, err := p.g.db.DB.Query(`SELECT body FROM station_log WHERE id > ? AND kind = ? ORDER BY id`,
		mark, string(stationlog.KindDraw))
	testutil.MustNoErr(p.g.t, err, "read the log")
	defer rows.Close()
	out := map[int64]seatDraws{}
	for rows.Next() {
		var body string
		testutil.MustNoErr(p.g.t, rows.Scan(&body), "log row")
		var d stationlog.Draw
		testutil.MustNoErr(p.g.t, json.Unmarshal([]byte(body), &d), "decode a draw")
		sd := out[d.Seat]
		switch {
		case d.Out.Kind == protocol.StrokeNoCart:
			sd.noCart = true
		case d.Out.Kind == protocol.StrokeWrongPart && d.Out.Ledger > 0 && d.In.PLCPart == protocol.PLCPartUnplaced:
			sd.held = true
		case d.Out.Kind == protocol.StrokeWrongPart && d.Out.Ledger > 0:
			sd.wrongPart = true
		}
		sd.stretch += d.Out.Stretch
		out[d.Seat] = sd
	}
	testutil.MustNoErr(p.g.t, rows.Err(), "log rows")
	return out
}

// logHead is the newest station-log row's id.
func (p *rulePin) logHead() int64 {
	p.g.t.Helper()
	var id int64
	testutil.MustNoErr(p.g.t, p.g.db.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM station_log`).Scan(&id), "log head")
	return id
}

// hourly is the cell's hourly_counts, summed by style.
func (p *rulePin) hourly(c *pinCell) map[int64]int64 {
	p.g.t.Helper()
	out := map[int64]int64{}
	rows, err := p.g.db.DB.Query(`SELECT style_id, SUM(delta) FROM hourly_counts WHERE process_id=? GROUP BY style_id`, c.pid)
	testutil.MustNoErr(p.g.t, err, "hourly")
	defer rows.Close()
	for rows.Next() {
		var style, n int64
		testutil.MustNoErr(p.g.t, rows.Scan(&style, &n), "hourly row")
		out[style] = n
	}
	testutil.MustNoErr(p.g.t, rows.Err(), "hourly rows")
	return out
}

func (p *rulePin) hourlyDiff(c *pinCell, before, after map[int64]int64) []string {
	var out []string
	ids := make([]int64, 0, len(after))
	for id := range after {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return c.styles[ids[i]] < c.styles[ids[j]] })
	for _, id := range ids {
		if d := after[id] - before[id]; d != 0 {
			out = append(out, fmt.Sprintf("cell hourly %s %+d", c.styles[id], d))
		}
	}
	return out
}

// dropMark is the log's newest row, the mark dropsSince reads past.
func (p *rulePin) dropMark() stationlog.Ref {
	p.g.t.Helper()
	head, err := stationlog.Head(p.g.db.DB)
	testutil.MustNoErr(p.g.t, err, "log head")
	return head
}

// dropsSince is the drops the log records at the seat's node since mark
// (holdDropsAfter).
func (p *rulePin) dropsSince(mark stationlog.Ref, core string) []protocol.HoldDropped {
	p.g.t.Helper()
	var out []protocol.HoldDropped
	for _, d := range holdDropsAfter(p.g.t, p.g.db, mark) {
		if d.Node == core {
			out = append(out, d)
		}
	}
	return out
}

// seatWrites is what one row's act wrote at one seat.
type seatWrites struct {
	lines []string
	cell  []string
	// The evidence checkLabel reads.
	binDelta int
	drained  int
	drops    int // hold_dropped rows other than no_bin
	draws    seatDraws
}

func (p *rulePin) writes(c *pinCell, s *pinSeat, m rowMark, before, after seatSnap, draws seatDraws) seatWrites {
	w := seatWrites{draws: draws}
	bins := map[int64]bool{}
	for _, rt := range []*processes.RuntimeState{before.rt, after.rt} {
		if rt.ActiveBinID != nil {
			bins[*rt.ActiveBinID] = true
		}
	}
	p.g.sink.mu.Lock()
	for _, b := range p.g.sink.binCalls[m.binCalls:] {
		if bins[b.BinID] {
			w.binDelta += b.Delta
			w.lines = append(w.lines, fmt.Sprintf("bin %s %+d %s", p.cart(b.BinID), b.Delta, b.Reason))
		}
	}
	for _, d := range p.g.sink.bucketCalls[m.pile:] {
		if d.NodeID == s.nodeID && d.Drained > 0 {
			w.drained += d.Drained
			w.lines = append(w.lines, fmt.Sprintf("pile %s -%d", d.PayloadCode, d.Drained))
		}
	}
	p.g.sink.mu.Unlock()
	for _, d := range p.dropsSince(m.dropped, s.core) {
		if d.Reason != protocol.HoldDropNoBin {
			w.drops++
		}
		w.lines = append(w.lines, fmt.Sprintf("drop %s %s %d", d.Reason, d.PayloadCode, d.Qty))
	}
	return w
}

// cart is a cart's name in the golden.
func (p *rulePin) cart(bin int64) string {
	if n, ok := p.bins[bin]; ok {
		return n
	}
	return fmt.Sprintf("bin%d", bin)
}

// seatText renders a seat: its cart, the cart's recorded part, the count,
// the hold, and the marks that are set (stopped, departed, a closed cart, a
// cart released empty), with the pile when it holds anything.
func (p *rulePin) seatText(s seatSnap) string {
	rt := s.rt
	var b strings.Builder
	b.WriteString("cart=")
	if rt.ActiveBinID == nil {
		b.WriteString("-")
	} else {
		b.WriteString(p.cart(*rt.ActiveBinID))
		if rt.PartRecorded() {
			fmt.Fprintf(&b, "(%s)", rt.LinesidePayloadCode)
		}
	}
	fmt.Fprintf(&b, " count=%d hold=%d", rt.RemainingUOPCached, rt.PendingUOPDelta)
	if rt.PendingUOPPayload != "" {
		fmt.Fprintf(&b, "(%s)", rt.PendingUOPPayload)
	}
	if rt.HoldStopped {
		b.WriteString(" stopped")
	}
	if carrierGone(rt) {
		b.WriteString(" departed")
	}
	if rt.ClosedBinID != nil {
		fmt.Fprintf(&b, " closed=%s", p.cart(*rt.ClosedBinID))
	}
	if s.pile != 0 {
		fmt.Fprintf(&b, " pile=%d", s.pile)
	}
	return b.String()
}

// checkLabel holds a row's label to its writes both ways: each part of the
// label has its evidence, and each write is named by a part of the label.
// cellHeld: the act wrote the cell's draw of a held stroke (seat 0, its whole
// draw).
func (p *rulePin) checkLabel(row string, s *pinSeat, label string, before, after seatSnap, w seatWrites, cellHeld bool) {
	p.g.t.Helper()
	b, a := before.rt, after.rt
	holdMoved := a.PendingUOPDelta != b.PendingUOPDelta
	ev := map[string]bool{
		"charged":            w.binDelta != 0,
		"strict at the pack": w.binDelta > 0 && a.PendingUOPDelta > 0 && a.RemainingUOPCached >= s.pack,
		"held":               (a.PendingUOPDelta > 0 && holdMoved) || w.draws.held || cellHeld,
		"pile":               w.drained > 0,
		"logged no cart":     w.draws.noCart || (w.draws.stretch > 0 && !b.HoldStopped),
		"stop":               w.draws.stretch > 0 && b.HoldStopped,
		"dropped":            w.drops > 0,
		"wrong part":         w.draws.wrongPart,
	}
	parts := strings.Split(label, " + ")
	has := map[string]bool{}
	for _, part := range parts {
		has[part] = true
		if part == "-" {
			continue
		}
		ok, known := ev[part]
		if !known {
			p.g.t.Errorf("row %q seat %s: label %q is not one of the pin's words", row, s.name, part)
			continue
		}
		if !ok {
			p.g.t.Errorf("row %q seat %s: labelled %q, and the writes show no %s (%s -> %s)", row, s.name, label, part,
				p.seatText(before), p.seatText(after))
		}
	}
	unnamed := func(what string, names ...string) {
		for _, n := range names {
			if has[n] {
				return
			}
		}
		p.g.t.Errorf("row %q seat %s: labelled %q, but the act wrote %s", row, s.name, label, what)
	}
	if w.binDelta != 0 {
		unnamed("a bin delta", "charged", "strict at the pack")
	}
	if w.drained > 0 {
		unnamed("a pile drain", "pile")
	}
	if w.draws.noCart {
		unnamed("a draw logged with no cart", "logged no cart")
	}
	if w.draws.wrongPart {
		unnamed("a draw of the wrong part", "wrong part")
	}
	if w.draws.held || cellHeld {
		unnamed("a draw of a held stroke", "held")
	}
	if w.drops > 0 {
		unnamed("a hold_dropped row", "dropped")
	}
	if w.draws.stretch > 0 {
		unnamed("strokes no cart took", "logged no cart", "stop")
	}
	if holdMoved {
		unnamed("a hold change", "held", "strict at the pack", "charged", "dropped")
	}
}

// ── consume ─────────────────────────────────────────────────────────────

// consumeSpot is a single_robot consume spot of SYN-C, pack 100.
func consumeSpot(name string, cart bool, count int) gwSpot {
	s := gwSpot{name: name, part: "SYN-C", role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSingleRobot,
		capacity: 100, count: count}
	if cart {
		s.bin = 1
	}
	return s
}

func (p *rulePin) consumeRows() {
	p.section("consume seat (SYN-C, pack 100, 1 piece per cycle)")
	for _, r := range []struct {
		name  string
		count int
		delta int64
	}{
		{"cart present, stroke of 1", 50, 1},
		{"cart present, stroke of 10", 50, 10},
		{"cart present at 1, stroke of 2 (below zero)", 1, 2},
		{"cart over its pack (110), stroke of 1", 110, 1},
	} {
		c := p.cell(consumeSpot("S", true, r.count))
		p.row(c, r.name, p.stroke(c, r.delta), "charged")
	}
	c := p.cell(consumeSpot("S", false, 0))
	p.row(c, "cart absent, stroke of 1", p.stroke(c, 1), "logged no cart")
	p.row(c, "cart absent, the next stroke of 10", p.stroke(c, 10), "logged no cart")

	c = p.cell(consumeSpot("S", false, 0))
	p.coming(c.one())
	p.row(c, "cart absent, cart coming (an order in flight), stroke of 1", p.stroke(c, 1), "logged no cart")

	c = p.cell(consumeSpot("S", true, 30))
	p.lift(c.one())
	p.row(c, "cart lifted (departed), stroke of 1", p.stroke(c, 1), "logged no cart")

	c = p.cell(consumeSpot("S", true, 30))
	testutil.MustNoErr(p.g.t, p.g.db.SetProcessNodeRuntimeLinesidePayload(c.one().nodeID, "SYN-OTHER", true, "test"), "other part")
	p.row(c, "cart of another part (recorded), stroke of 1", p.stroke(c, 1), "logged no cart")

	p.section("consume seat with a lineside pile (pile drains first)")
	c = p.cell(consumeSpot("S", true, 40))
	_, err := p.g.db.CaptureLinesideBucket(c.one().nodeID, "SYN-C", 7)
	testutil.MustNoErr(p.g.t, err, "pile")
	p.row(c, "pile 7, cart present, stroke of 10", p.stroke(c, 10), "pile + charged")
	c = p.cell(consumeSpot("S", true, 40))
	_, err = p.g.db.CaptureLinesideBucket(c.one().nodeID, "SYN-C", 7)
	testutil.MustNoErr(p.g.t, err, "pile")
	p.row(c, "pile 7, cart present, stroke of 5", p.stroke(c, 5), "pile")
	c = p.cell(consumeSpot("S", false, 0))
	_, err = p.g.db.CaptureLinesideBucket(c.one().nodeID, "SYN-C", 7)
	testutil.MustNoErr(p.g.t, err, "pile")
	p.row(c, "pile 7, cart absent, stroke of 10", p.stroke(c, 10), "pile + logged no cart")
}

// ── the A/B pair ────────────────────────────────────────────────────────

// pairSpots is a sequential consume pair A/B of SYN-AB, pack 50, each with a
// cart at 50 when carts, A lit unless aDark, B dark unless bLit.
func pairSpots(carts, aDark, bLit bool) []gwSpot {
	a := gwSpot{name: "A", part: "SYN-AB", paired: "B", role: protocol.ClaimRoleConsume,
		mode: protocol.SwapModeSequential, capacity: 50, count: 50, dark: aDark}
	b := gwSpot{name: "B", part: "SYN-AB", paired: "A", role: protocol.ClaimRoleConsume,
		mode: protocol.SwapModeSequential, capacity: 50, count: 50, dark: !bLit}
	if carts {
		a.bin, b.bin = 1, 1
	}
	return []gwSpot{a, b}
}

func (p *rulePin) pairRows() {
	p.section("A/B consume pair (the split decides before the rule)")
	c := p.cell(pairSpots(true, false, false)...)
	p.row(c, "A lit, B dark, stroke of 4", p.stroke(c, 4), "charged", "-")
	c = p.cell(pairSpots(true, true, false)...)
	p.row(c, "both dark (fall-through to the first), stroke of 3", p.stroke(c, 3), "charged", "-")
	c = p.cell(pairSpots(true, false, true)...)
	p.row(c, "both lit (a new pair), stroke of 2", p.stroke(c, 2), "charged", "-")
	spots := pairSpots(true, false, false)
	spots[0].bin, spots[0].count = 0, 0
	c = p.cell(spots...)
	p.row(c, "A lit with no cart, B dark with a cart, stroke of 1", p.stroke(c, 1), "logged no cart", "-")
	spots = pairSpots(true, false, false)
	for i := range spots {
		spots[i].role, spots[i].count = protocol.ClaimRoleProduce, 20
	}
	c = p.cell(spots...)
	p.row(c, "a produce pair, A lit, B dark, stroke of 2", p.stroke(c, 2), "charged", "-")
}

// ── station counter ─────────────────────────────────────────────────────

func (p *rulePin) stationRows() {
	p.section("station counter (a position counted at its own counter)")
	c := p.cell(consumeSpot("ST", true, 40), consumeSpot("CELL", true, 40))
	lc, err := p.g.db.CreateLineCounter(c.pid, "load station", "plc", "SYN.Station_Counter_01", "")
	testutil.MustNoErr(p.g.t, err, "station counter")
	testutil.MustNoErr(p.g.t, p.g.db.SetNodeLineCounter(c.seat("ST").nodeID, &lc), "bind ST")
	p.row(c, "the cell counter's stroke of 2", p.stroke(c, 2), "-", "charged")
	p.row(c, "the station counter's stroke of 3", func() {
		(&plcEmitter{bus: p.g.eng.Events, eng: p.g.eng}).EmitLineCounterDelta(lc, c.pid, 3, "",
			plc.TickIdentity{StyleID: c.style, Kind: plc.TickToday})
	}, "charged", "-")
}

// ── produce ─────────────────────────────────────────────────────────────

// produceSpot is a single_robot produce spot of SYN-P, pack 100.
func produceSpot(name string, cart bool, count int) gwSpot {
	s := gwSpot{name: name, part: "SYN-P", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
		capacity: 100, count: count}
	if cart {
		s.bin = 1
	}
	return s
}

func (p *rulePin) produceRows() {
	p.section("produce seat, not strict (SYN-P, pack 100)")
	for _, r := range []struct {
		name  string
		count int
		delta int64
	}{
		{"cart present, stroke of 1", 50, 1},
		{"cart present, stroke of 10", 50, 10},
		{"cart at its pack, stroke of 1 (past the pack)", 100, 1},
	} {
		c := p.cell(produceSpot("S", true, r.count))
		p.row(c, r.name, p.stroke(c, r.delta), "charged")
	}
	c := p.cell(produceSpot("S", true, 50))
	p.hold(c.one(), 5, "SYN-P")
	p.row(c, "cart present with a hold of 5 of its part, stroke of 1", p.stroke(c, 1), "charged")
	c = p.cell(produceSpot("S", true, 50))
	p.hold(c.one(), 5, "SYN-OLD")
	p.row(c, "cart present with a hold of 5 of another part, stroke of 1", p.stroke(c, 1), "charged")
	c = p.cell(produceSpot("S", true, 50))
	testutil.MustNoErr(p.g.t, p.g.db.SetProcessNodeRuntimeLinesidePayload(c.one().nodeID, "SYN-OTHER", true, "test"), "other part")
	p.row(c, "cart recorded as another part, stroke of 1", p.stroke(c, 1), "charged")

	c = p.cell(produceSpot("S", false, 0))
	p.row(c, "cart absent, nothing coming, never departed, stroke of 1", p.stroke(c, 1), "logged no cart")
	c = p.cell(produceSpot("S", false, 0))
	p.hold(c.one(), 5, "SYN-P")
	p.row(c, "cart absent, nothing coming, a standing hold of 5, stroke of 1", p.stroke(c, 1), "dropped + logged no cart")
	c = p.cell(produceSpot("S", false, 0))
	p.coming(c.one())
	p.row(c, "cart absent, cart coming, stroke of 1", p.stroke(c, 1), "held")
	p.row(c, "cart absent, cart coming, the next stroke of 10", p.stroke(c, 10), "held")
	c = p.cell(produceSpot("S", false, 0))
	p.coming(c.one())
	p.hold(c.one(), 100, "SYN-P")
	p.row(c, "cart coming, hold at the pack (100), stroke of 1", p.stroke(c, 1), "dropped + logged no cart")
	p.row(c, "cart coming, stopped, the next stroke of 1", p.stroke(c, 1), "stop")
	c = p.cell(produceSpot("S", true, 60))
	p.lift(c.one())
	p.row(c, "cart lifted (departed), nothing coming, stroke of 1", p.stroke(c, 1), "held")
	c = p.cell(produceSpot("S", true, 60))
	p.lift(c.one())
	p.hold(c.one(), 100, "SYN-P")
	p.row(c, "departed, hold at the pack (100), stroke of 1", p.stroke(c, 1), "dropped + logged no cart")
	c = p.cell(produceSpot("S", false, 0))
	p.stop(c.one())
	p.row(c, "cart absent, stopped, stroke of 1", p.stroke(c, 1), "stop")
	c = p.cell(produceSpot("S", false, 0))
	p.coming(c.one())
	p.hold(c.one(), 5, "SYN-OLD")
	p.row(c, "cart absent, cart coming, a hold of 5 of another part, stroke of 1", p.stroke(c, 1), "-")

	p.section("produce seat, strict T0 L20 (SYN-P, pack 100): the stop and another part's hold")
	c = p.strictCell(pinSettings[1], true, 90)
	p.stop(c.one())
	p.row(c, "cart at 90, stopped, stroke of 5", p.stroke(c, 5), "charged")
	c = p.strictCell(pinSettings[1], true, 99)
	p.stop(c.one())
	p.row(c, "cart at 99, stopped, stroke of 3", p.stroke(c, 3), "charged + stop")
	c = p.strictCell(pinSettings[1], true, 99)
	p.hold(c.one(), 5, "SYN-OLD")
	p.row(c, "cart at 99, a hold of 5 of another part, stroke of 3", p.stroke(c, 3), "charged + dropped")
}

// ── margins around the pack and the hold limit ─────────────────────────

// pinSetting is a produce claim's strict settings: the two strict settings a
// plant runs (tolerance 0 and 5, both hold limit 20) and not strict.
type pinSetting struct {
	name       string
	strict     bool
	tol, limit int
}

var pinSettings = []pinSetting{
	{"not strict", false, 0, 0},
	{"strict T0 L20", true, 0, 20},
	{"strict T5 L20", true, 5, 20},
}

var pinMargins = []int{1, 5, 10, 25, 50}

// marginParts is pct of base in parts, at least one.
func marginParts(base, pct int) int { return max(1, base*pct/100) }

// marginStrokes is a stroke of 1, a stroke to the margin's edge (d) and one
// past it (d+1), each once.
func marginStrokes(d int) []int {
	if d == 1 {
		return []int{1, 2}
	}
	return []int{1, d, d + 1}
}

// strictCell is a cell of one produce spot of SYN-P, pack 100, its claim under
// the setting.
func (p *rulePin) strictCell(set pinSetting, cart bool, count int) *pinCell {
	c := p.cell(produceSpot("S", cart, count))
	p.strictClaim(c.one(), set.strict, set.tol, set.limit)
	return c
}

// departedCell is a strictCell whose cart was lifted, holding held.
func (p *rulePin) departedCell(set pinSetting, held int) *pinCell {
	c := p.strictCell(set, true, 60)
	p.lift(c.one())
	p.hold(c.one(), held, "SYN-P")
	return c
}

// marginRows walks each setting across margins of 1, 5, 10, 25 and 50 percent
// around the pack (100) and the hold limit (20): a cart below its pack
// (strokes to the pack and past it) and above it; a full cart holding, and a
// departed seat holding, below and above the limit and the pack. Today: past
// the pack a strict seat charges to the pack and holds the rest; a strict hold
// pushed past the limit is thrown away (hold_cap), its stroke is set aside
// nowhere (its draw row's Stretch) and the seat stops; a strict hold already
// past it is dropped
// (backstop) and the stroke held; a seat not strict holds to the pack whatever
// the limit, and a stroke at a bound cart charges the hold with it.
func (p *rulePin) marginRows() {
	const pack, limit = 100, 20
	for _, set := range pinSettings {
		capN := pack
		if set.strict {
			capN = limit
		}
		p.section(fmt.Sprintf("margins, produce %s (pack 100)", set.name))
		for _, pct := range pinMargins {
			d := marginParts(pack, pct)
			for _, delta := range marginStrokes(d) {
				c := p.strictCell(set, true, pack-d)
				label := "charged"
				if set.strict && delta > d {
					label = "strict at the pack"
				}
				p.row(c, fmt.Sprintf("cart %d%% below the pack (%d), stroke of %d", pct, pack-d, delta),
					p.stroke(c, int64(delta)), label)
			}
			c := p.strictCell(set, true, pack+d)
			label := "charged"
			if set.strict {
				label = "held"
			}
			p.row(c, fmt.Sprintf("cart %d%% over the pack (%d), stroke of 1", pct, pack+d), p.stroke(c, 1), label)
		}
		for _, pct := range pinMargins {
			d := marginParts(limit, pct)
			for _, delta := range marginStrokes(d) {
				c := p.strictCell(set, true, pack)
				p.hold(c.one(), limit-d, "SYN-P")
				label := "charged"
				if set.strict {
					label = "held"
					if delta > d {
						label = "dropped + logged no cart"
					}
				}
				p.row(c, fmt.Sprintf("cart at the pack, hold %d%% below the limit (%d), stroke of %d", pct, limit-d, delta),
					p.stroke(c, int64(delta)), label)
			}
			c := p.strictCell(set, true, pack)
			p.hold(c.one(), limit+d, "SYN-P")
			label := "charged"
			if set.strict {
				label = "dropped + held"
			}
			p.row(c, fmt.Sprintf("cart at the pack, hold %d%% over the limit (%d), stroke of 1", pct, limit+d),
				p.stroke(c, 1), label)
		}
		for _, edge := range []struct {
			name string
			n    int
		}{{"limit", limit}, {"pack", pack}} {
			for _, pct := range pinMargins {
				d := marginParts(edge.n, pct)
				for _, delta := range marginStrokes(d) {
					c := p.departedCell(set, edge.n-d)
					label := "held"
					if edge.n-d+delta > capN {
						label = "dropped + logged no cart"
					}
					p.row(c, fmt.Sprintf("departed, hold %d%% below the %s (%d), stroke of %d", pct, edge.name, edge.n-d, delta),
						p.stroke(c, int64(delta)), label)
				}
				c := p.departedCell(set, edge.n+d)
				label := "held"
				if edge.n+d+1 > capN {
					label = "dropped + logged no cart"
				}
				p.row(c, fmt.Sprintf("departed, hold %d%% over the %s (%d), stroke of 1", pct, edge.name, edge.n+d),
					p.stroke(c, 1), label)
			}
		}
	}
}

// ── the PLC's part ──────────────────────────────────────────────────────

// partCell is a cell of one seat of SYN-K in role (style STYLE, CATID 7001),
// with a cart at 40 when cart (its part recorded as cartPart when one is
// named), a second style OTHER of SYN-OTHER (CATID 7002) claiming the seat,
// and the monitor's read of the PLC's part at read, last good old ago, when
// read is set.
func (p *rulePin) partCell(role protocol.ClaimRole, cart bool, cartPart, read string, old time.Duration) *pinCell {
	p.g.t.Helper()
	spot := gwSpot{name: "S", part: "SYN-K", role: role, mode: protocol.SwapModeSingleRobot, capacity: 100}
	if cart {
		spot.bin, spot.count = 1, 40
	}
	c := p.cell(spot)
	testutil.MustNoErr(p.g.t, p.g.db.SetStyleExpectedCATID(c.style, "7001"), "pin STYLE")
	other, err := p.g.db.CreateStyle(c.prefix+"-OTHER", "", c.pid)
	testutil.MustNoErr(p.g.t, err, "style OTHER")
	c.styles[other] = "OTHER"
	testutil.MustNoErr(p.g.t, p.g.db.SetStyleExpectedCATID(other, "7002"), "pin OTHER")
	p.g.claim(other, gwSpot{name: c.one().core, part: "SYN-OTHER", role: role, mode: protocol.SwapModeSingleRobot, capacity: 100})
	if cart && cartPart != "" {
		testutil.MustNoErr(p.g.t, p.g.db.SetProcessNodeRuntimeLinesidePayload(c.one().nodeID, cartPart, true, "test"), "cart part")
	}
	if read != "" {
		p.cm.snapshots.Store(c.pid, &catidSnapshot{value: read, lastOK: time.Now().Add(-old), observed: set("7001")})
	}
	return c
}

func (p *rulePin) partRows() {
	p.section("the PLC's part (consume seat of SYN-K; STYLE runs 7001, OTHER runs 7002)")
	c := p.partCell(protocol.ClaimRoleConsume, true, "SYN-K", "7001", 0)
	p.row(c, "part known: a fresh read of STYLE's part", p.stroke(c, 1), "charged")
	c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-K", "7001", 6*time.Second)
	p.row(c, "part unknown: the read is 6 s old (not fresh)", p.stroke(c, 1), "charged")
	c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-K", "", 0)
	p.row(c, "part unknown: no identity read", p.stroke(c, 1), "charged")
	c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-K", "7099", 0)
	p.row(c, "part not placeable: a fresh read no style runs", p.stroke(c, 2), "held")
	c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-K", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, cart of STYLE's part", p.stroke(c, 2), "wrong part")
	c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-OTHER", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, cart of OTHER's part", p.stroke(c, 2), "wrong part")
	for _, pct := range pinMargins {
		n := marginParts(100, pct)
		c = p.partCell(protocol.ClaimRoleConsume, true, "SYN-OTHER", "7002", 0)
		p.row(c, fmt.Sprintf("part wrong: a fresh read of OTHER's part, cart of OTHER's part, stroke of %d (%d%% of the pack)", n, pct),
			p.stroke(c, int64(n)), "wrong part")
	}
	c = p.commonCell(protocol.ClaimRoleConsume)
	p.row(c, "part wrong at a position both claim for SYN-K: a fresh read of OTHER's part, cart of SYN-K", p.stroke(c, 2), "charged")
	c = p.partCell(protocol.ClaimRoleConsume, false, "", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, no cart", p.stroke(c, 2), "wrong part")
	p.section("the PLC's part (produce seat of SYN-K)")
	c = p.partCell(protocol.ClaimRoleProduce, true, "", "7001", 0)
	p.row(c, "part known: a fresh read of STYLE's part", p.stroke(c, 1), "charged")
	c = p.partCell(protocol.ClaimRoleProduce, true, "", "7001", 6*time.Second)
	p.row(c, "part unknown: the read is 6 s old (not fresh)", p.stroke(c, 1), "charged")
	c = p.partCell(protocol.ClaimRoleProduce, true, "SYN-K", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, cart of STYLE's part", p.stroke(c, 2), "wrong part")
	c = p.partCell(protocol.ClaimRoleProduce, true, "SYN-OTHER", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, cart of OTHER's part", p.stroke(c, 2), "wrong part")
	c = p.partCell(protocol.ClaimRoleProduce, false, "", "7002", 0)
	p.row(c, "part wrong: a fresh read of OTHER's part, no cart", p.stroke(c, 2), "wrong part")
}

// commonCell is partCell with a cart of SYN-K and OTHER's claim at the seat
// for SYN-K too: a position both styles claim for the same part.
func (p *rulePin) commonCell(role protocol.ClaimRole) *pinCell {
	p.g.t.Helper()
	c := p.partCell(role, true, "SYN-K", "7002", 0)
	p.g.claim(c.styleNamed("OTHER"), gwSpot{name: c.one().core, part: "SYN-K", role: role, mode: protocol.SwapModeSingleRobot,
		capacity: 100})
	return c
}

// styleNamed is the cell's style the pin names name.
func (c *pinCell) styleNamed(name string) int64 {
	for id, n := range c.styles {
		if n == name {
			return id
		}
	}
	return 0
}

// ── eight strict claims on two seats ───────────────────────────────────

// strictShapeRows models a plant's strict claims with synthetic names: two
// produce seats, one at tolerance 0 and one at tolerance 5, both hold limit
// 20, claimed by four styles (eight claims). The seats make two parts, so
// neither shares the other's step. The cutover to another style is the
// engine's (SetProcessActiveStyle), setup before the row.
func (p *rulePin) strictShapeRows() {
	p.section("two strict seats under four styles (eight claims)")
	l := gwSpot{name: "T0", part: "SYN-SF-L", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
		capacity: 100, bin: 1, count: 99}
	r := gwSpot{name: "T5", part: "SYN-SF-R", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
		capacity: 100, bin: 1, count: 99}
	c := p.cell(l, r)
	styles := []int64{c.style}
	for i := 2; i <= 4; i++ {
		s, err := p.g.db.CreateStyle(fmt.Sprintf("%s-STYLE%d", c.prefix, i), "", c.pid)
		testutil.MustNoErr(p.g.t, err, "style")
		c.styles[s] = fmt.Sprintf("STYLE%d", i)
		styles = append(styles, s)
		p.g.claim(s, gwSpot{name: c.seat("T0").core, part: "SYN-SF-L", role: protocol.ClaimRoleProduce,
			mode: protocol.SwapModeSingleRobot, capacity: 100})
		p.g.claim(s, gwSpot{name: c.seat("T5").core, part: "SYN-SF-R", role: protocol.ClaimRoleProduce,
			mode: protocol.SwapModeSingleRobot, capacity: 100})
	}
	p.exec("strict T0", `UPDATE style_node_claims SET strict_pack=1, pack_tolerance_pct=0, hold_limit=20
		WHERE core_node_name=?`, c.seat("T0").core)
	p.exec("strict T5", `UPDATE style_node_claims SET strict_pack=1, pack_tolerance_pct=5, hold_limit=20
		WHERE core_node_name=?`, c.seat("T5").core)
	p.row(c, "STYLE running, carts at 99, stroke of 3", p.stroke(c, 3), "strict at the pack", "strict at the pack")
	testutil.MustNoErr(p.g.t, p.g.eng.SetProcessActiveStyle(c.pid, &styles[2]), "cut over to STYLE3")
	p.row(c, "cut over to STYLE3 (its own claims), stroke of 1", func() { strokeAt(p.g.eng, c.pid, styles[2], 1) }, "held", "held")
}

// ── the named pins' scenarios ───────────────────────────────────────────

func (p *rulePin) namedTestRows() {
	p.section("TestHoldCap_EverySiteStopsAtTheSameNumber (pack 132; the sweep and the flip are setup)")
	for _, strict := range []bool{false, true} {
		c := p.cell(gwSpot{name: "S", part: "SYN-P", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
			capacity: 132, bin: 1, count: 70})
		p.strictClaim(c.one(), strict, 0, 0)
		p.lift(c.one())
		p.hold(c.one(), 131, "SYN-P")
		name := fmt.Sprintf("strict %t: departed", strict)
		p.row(c, name+", hold 131, stroke of 1 (to the cap)", p.stroke(c, 1), "held")
		(&strandedMonitor{eng: p.g.eng}).tick(time.Now())
		p.row(c, name+", the sweep kept the 132, stroke of 1 (past the cap)", p.stroke(c, 1), "dropped + logged no cart")
	}
	for _, strict := range []bool{false, true} {
		for _, past := range []bool{false, true} {
			a := gwSpot{name: "A", part: "SYN-FC", paired: "B", role: protocol.ClaimRoleProduce,
				mode: protocol.SwapModeSequential, capacity: 132, bin: 1, count: 132}
			b := gwSpot{name: "B", part: "SYN-FC", paired: "A", role: protocol.ClaimRoleProduce,
				mode: protocol.SwapModeSequential, capacity: 132, dark: true}
			c := p.cell(a, b)
			p.strictClaim(c.seat("A"), true, 0, 0)
			p.strictClaim(c.seat("B"), strict, 0, 0)
			p.hold(c.seat("A"), 5, "SYN-FC")
			bHeld := 132 - 5
			if past {
				bHeld++
			}
			p.hold(c.seat("B"), bHeld, "SYN-FC")
			node, err := p.g.db.GetProcessNode(c.seat("A").nodeID)
			testutil.MustNoErr(p.g.t, err, "read A")
			testutil.MustNoErr(p.g.t, p.g.eng.releaseFlipPartner(node), "the flip")
			label := "dropped + logged no cart"
			if past {
				label = "stop"
			}
			p.row(c, fmt.Sprintf("B strict %t: a flip carried A's 5 onto an unbound B holding %d, stroke of 1", strict, bHeld),
				p.stroke(c, 1), "-", label)
		}
	}

	p.section("TestHoldLimit_PastItThePileIsThrownAwayAndTheNextCartStartsClean (pack 132, limit 20)")
	c := p.cell(gwSpot{name: "S", part: "SYN-P", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
		capacity: 132, bin: 1, count: 132})
	p.strictClaim(c.one(), true, 0, 20)
	p.hold(c.one(), 19, "SYN-P")
	p.row(c, "full cart, hold 19, stroke of 1 (the 20th)", p.stroke(c, 1), "held")
	p.row(c, "full cart, hold 20, stroke of 1 (the 21st)", p.stroke(c, 1), "dropped + logged no cart")
	p.row(c, "full cart, stopped, stroke of 1", p.stroke(c, 1), "stop")
	p.land(c, c.one(), 0, "")
	p.row(c, "the next cart landed empty, stroke of 1", p.stroke(c, 1), "charged")

	p.section("TestHoldStopped_WhatLiftsTheStop (not strict, pack 132, cart c1 at 132, generation 3, stopped)")
	for _, ev := range []struct {
		name string
		act  func(c *pinCell, s *pinSeat)
	}{
		{"another cart lands, ours", func(c *pinCell, s *pinSeat) { p.land(c, s, 0, p.coming(s)) }},
		{"another cart lands, a stranger's", func(c *pinCell, s *pinSeat) { p.land(c, s, 0, "") }},
		{"a hand load", func(c *pinCell, s *pinSeat) {
			node, err := p.g.db.GetProcessNode(s.nodeID)
			testutil.MustNoErr(p.g.t, err, "read node")
			rt, err := p.g.db.GetProcessNodeRuntime(s.nodeID)
			testutil.MustNoErr(p.g.t, err, "read seat")
			claim, bin := s.claim, p.newCart(c)
			p.g.eng.seatManuallyLoadedBin(node, rt, &claim, &bin, 1, 0, "SYN-P")
		}},
		{"a person's unfenced count of 50", func(_ *pinCell, s *pinSeat) {
			p.g.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: p.boundCart(s), CoreNodeName: s.core,
				NewRemaining: 50, Epoch: 3, Actor: "ui"})
		}},
		{"a person's fenced count of 50", func(_ *pinCell, s *pinSeat) {
			p.g.eng.HandleUOPAdjustment(fenced(p.g.eng, p.boundCart(s), s.core, 50, 0, 1))
		}},
		{"a Core lifecycle new generation", func(_ *pinCell, s *pinSeat) {
			p.g.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: p.boundCart(s), CoreNodeName: s.core,
				NewRemaining: 0, Epoch: 4, Actor: protocol.ActorCoreLifecycle})
		}},
		{"a re-landing of the cart bound", func(_ *pinCell, s *pinSeat) {
			p.seq++
			p.g.eng.HandleBinLanded(protocol.BinLanded{BinID: p.boundCart(s), CoreNodeName: s.core, Epoch: 1, PlacedSeq: p.seq})
		}},
	} {
		c := p.cell(gwSpot{name: "S", part: "SYN-P", role: protocol.ClaimRoleProduce, mode: protocol.SwapModeSingleRobot,
			capacity: 132})
		s := c.one()
		p.seq++
		seq := p.seq
		_, _, err := p.g.db.BindLandingAt(s.nodeID, processes.LandingBind{BinID: p.newCart(c), Epoch: 3, Count: 132, PlacedSeq: &seq})
		testutil.MustNoErr(p.g.t, err, "cart c1 at generation 3")
		p.stop(s)
		ev.act(c, s)
		p.row(c, ev.name+", then a stroke of 1", p.stroke(c, 1), "charged")
	}

	p.section("TestConsume_DrawsPiecesPerCycleAtEveryConsumePath (SYN-R8, 8 pieces per cycle)")
	spot := func(name string, count int) gwSpot {
		return gwSpot{name: name, part: "SYN-R8", role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSingleRobot,
			capacity: 800, bin: 1, count: count}
	}
	c = p.cell(spot("S", 800))
	p.g.manifest("SYN-R8", protocol.ManifestItem{PartNumber: "SYN-R8", PartsPerCycle: 8})
	p.row(c, "cell counter, cart at 800, stroke of 1", p.stroke(c, 1), "charged")
	c = p.cell(spot("S", 5))
	p.row(c, "cell counter, cart at 5, stroke of 1 (8 against 5)", p.stroke(c, 1), "charged")
	ab := pairSpots(true, true, false)
	for i := range ab {
		ab[i].part, ab[i].capacity, ab[i].count = "SYN-R8", 800, 800
	}
	c = p.cell(ab...)
	p.row(c, "an A/B pair's fall-through side, stroke of 1", p.stroke(c, 1), "charged", "-")
	c = p.cell(spot("ST", 800), gwSpot{name: "OUT", part: "SYN-R8", role: protocol.ClaimRoleProduce,
		mode: protocol.SwapModeSingleRobot, capacity: 800, bin: 1, count: 0})
	lc, err := p.g.db.CreateLineCounter(c.pid, "load station", "plc", "SYN.Station_Counter_02", "")
	testutil.MustNoErr(p.g.t, err, "station counter")
	testutil.MustNoErr(p.g.t, p.g.db.SetNodeLineCounter(c.seat("ST").nodeID, &lc), "bind ST")
	p.row(c, "a station counter's stroke of 1", func() {
		(&plcEmitter{bus: p.g.eng.Events, eng: p.g.eng}).EmitLineCounterDelta(lc, c.pid, 1, "",
			plc.TickIdentity{StyleID: c.style, Kind: plc.TickToday})
	}, "charged", "-")
	p.row(c, "the cell counter's stroke of 1 (the produce spot adds what it counted)", p.stroke(c, 1), "-", "charged")

	p.section("TestPinR2_HeldTicksAreNotReplayedOntoADifferentPart (consume of SYN-X, then SYN-Y)")
	c = p.cell(gwSpot{name: "S", part: "SYN-X", role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSingleRobot, capacity: 200})
	y, err := p.g.db.CreateStyle(c.prefix+"-Y", "", c.pid)
	testutil.MustNoErr(p.g.t, err, "style Y")
	c.styles[y] = "Y"
	p.g.claim(y, gwSpot{name: c.one().core, part: "SYN-Y", role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSingleRobot, capacity: 200})
	p.row(c, "no cart, stroke of 1 of SYN-X", p.stroke(c, 1), "logged no cart")
	p.row(c, "no cart, the next stroke of 1 of SYN-X", p.stroke(c, 1), "logged no cart")
	testutil.MustNoErr(p.g.t, p.g.eng.SetProcessActiveStyle(c.pid, &y), "cut over to Y")
	p.land(c, c.one(), 200, "")
	testutil.MustNoErr(p.g.t, p.g.db.SetProcessNodeRuntimeLinesidePayload(c.one().nodeID, "SYN-Y", true, "delivery"), "the cart is SYN-Y")
	p.row(c, "cut over to Y, a SYN-Y cart landed at 200, stroke of 1 of SYN-Y", func() { strokeAt(p.g.eng, c.pid, y, 1) }, "charged")
}

// boundCart is the cart bound at the seat.
func (p *rulePin) boundCart(s *pinSeat) int64 {
	p.g.t.Helper()
	rt, err := p.g.db.GetProcessNodeRuntime(s.nodeID)
	testutil.MustNoErr(p.g.t, err, "seat")
	if rt.ActiveBinID == nil {
		p.g.t.Fatalf("seat %s: no cart bound", s.name)
	}
	return *rt.ActiveBinID
}

// ── RELEASE ─────────────────────────────────────────────────────────────

// releaseRows drives a station's RELEASE (the pair click) of a
// two-robot produce pair's cart (the release harness, relHarness), pack 100,
// at each margin around the pack, under each setting. The label is the
// RELEASE's outcome as today's code reaches it: declared full (the ingest
// carries the pack: DeclaresFullAt), short (the board's RELEASE SHORT before
// the click: ReleaseShort; the count ships alone), or as counted (neither).
func (p *rulePin) releaseRows() {
	for _, set := range pinSettings {
		p.section(fmt.Sprintf("RELEASE, produce %s (pack 100, the pair click)", set.name))
		counts := []int{}
		for i := len(pinMargins) - 1; i >= 0; i-- {
			counts = append(counts, 100-marginParts(100, pinMargins[i]))
		}
		counts = append(counts, 100)
		for _, pct := range pinMargins {
			counts = append(counts, 100+marginParts(100, pct))
		}
		for _, n := range counts {
			label := "as counted"
			if set.strict && n < 100 {
				label = "short"
				if set.tol > 0 && 100-n <= marginParts(100, set.tol) {
					label = "declared full"
				}
			}
			p.release(fmt.Sprintf("count %d", n), set, n, relStrokes{}, label)
		}
	}
	p.section("TestFinalize_ATickRacingTheReleaseIsCountedOnce (not strict, pack 100, the cart at 42)")
	p.release("a stroke of 3, then the RELEASE", pinSettings[0], fxCount, relStrokes{before: 3}, "as counted")
	p.release("the RELEASE, then a stroke of 3 before the lift", pinSettings[0], fxCount, relStrokes{after: 3}, "as counted")
}

// relStrokes is a RELEASE row's strokes: before the click and after it (the
// cart not yet lifted).
type relStrokes struct{ before, after int }

// release runs one RELEASE row on a fresh release harness: a two-robot
// produce pair, both legs staged, the cart at count, the claim under set. A
// stroke before or after the click is a row of its own, read from the seat.
func (p *rulePin) release(name string, set pinSetting, count int, strokes relStrokes, label string) {
	t := p.g.t
	t.Helper()
	h := newRelHarness(t)
	strictPackAt(100, set.strict, pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged,
		"supply", protocol.StatusStaged))(h)
	_, err := h.db.DB.Exec(`UPDATE style_node_claims SET pack_tolerance_pct=?, hold_limit=? WHERE core_node_name=? AND retired_at IS NULL`,
		set.tol, set.limit, fxPress)
	testutil.MustNoErr(t, err, "the claim's settings")
	testutil.MustNoErr(t, seatCount(h.db, h.nodeID, count), "count")
	styleID := activeStyleOf(t, h.eng, h.processID)
	if strokes.before > 0 {
		p.relStroke(h, name+": the stroke", styleID, strokes.before, "charged")
	}
	short := p.releaseShort(h)
	seatBefore := p.relSeat(h)
	h.mark()
	err = pairClick(dispNone)(h)
	stamp := strings.Join(pStamp(h), " ")
	h.mutator.Flush()
	got := "as counted"
	switch {
	case strings.Contains(stamp, "declared="):
		got = "declared full"
	case short:
		got = "short"
	}
	if got != label {
		t.Errorf("RELEASE row %q: labelled %q, and today's code reached %q (%s)", name, label, got, stamp)
	}
	board := ""
	if short {
		board = " (the board read RELEASE SHORT)"
	}
	fmt.Fprintf(&p.g.out, "%s | %s | %s -> %s | %s %s%s\n", name, label, seatBefore, p.relSeat(h), errClass(err), stamp, board)
	if strokes.after > 0 {
		p.relStroke(h, name+": the stroke", styleID, strokes.after, "held")
	}
}

// relStroke is one stroke on the harness's line as the PLC manager makes it
// (strokeAt), printed as a row: charged when the seat's count moved by n,
// held when its hold did.
func (p *rulePin) relStroke(h *relHarness, name string, styleID int64, n int, label string) {
	h.t.Helper()
	before, seatBefore := runtimeOf(h.t, h.eng, h.nodeID), p.relSeat(h)
	strokeAt(h.eng, h.processID, styleID, int64(n))
	h.mutator.Flush()
	after := runtimeOf(h.t, h.eng, h.nodeID)
	got := "-"
	switch {
	case after.RemainingUOPCached-before.RemainingUOPCached == n:
		got = "charged"
	case int(after.PendingUOPDelta-before.PendingUOPDelta) == n:
		got = "held"
	}
	if got != label {
		h.t.Errorf("row %q: labelled %q, and the seat reads %q", name, label, got)
	}
	fmt.Fprintf(&p.g.out, "%s | %s | %s -> %s | count %+d hold %+d\n", name, label, seatBefore, p.relSeat(h),
		after.RemainingUOPCached-before.RemainingUOPCached, after.PendingUOPDelta-before.PendingUOPDelta)
}

// releaseShort is the board's RELEASE SHORT word on the harness's node.
func (p *rulePin) releaseShort(h *relHarness) bool {
	h.t.Helper()
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(h.t, err, "BuildView")
	for _, n := range view.Nodes {
		if n.Node.ID == h.nodeID {
			return n.ReleaseShort
		}
	}
	h.t.Fatalf("the harness's node is not on its board")
	return false
}

// relSeat renders the harness's seat: its cart, count, hold, stop, the cart a
// RELEASE closed, and the last cart off as the release recorded it.
func (p *rulePin) relSeat(h *relHarness) string {
	h.t.Helper()
	rt := runtimeOf(h.t, h.eng, h.nodeID)
	cart := func(v *int64) string {
		switch {
		case v == nil:
			return "-"
		case *v == fxBin:
			return "c1"
		}
		return fmt.Sprint(*v)
	}
	s := fmt.Sprintf("cart=%s count=%d hold=%d", cart(rt.ActiveBinID), rt.RemainingUOPCached, rt.PendingUOPDelta)
	if rt.PendingUOPPayload != "" {
		s += "(" + rt.PendingUOPPayload + ")"
	}
	if rt.HoldStopped {
		s += " stopped"
	}
	if rt.ClosedBinID != nil {
		s += " closed=" + cart(rt.ClosedBinID)
	}
	return s + " " + strings.TrimPrefix(pSeat(h)[0], "seat ")
}

// ── restart ─────────────────────────────────────────────────────────────

// restart stops the engine, closes the file and reopens it with the
// production open, and builds a new engine over it: nothing in memory carries
// across.
func (p *rulePin) restart() {
	p.g.t.Helper()
	p.g.eng.Stop()
	testutil.MustNoErr(p.g.t, p.g.db.Close(), "close at restart")
	db, err := store.Open(p.path)
	testutil.MustNoErr(p.g.t, err, "reopen at restart")
	p.start(db)
}

func (p *rulePin) restartRows() {
	p.section("after a restart (the file reopened, a new engine)")
	held := p.cell(produceSpot("S", true, 60))
	p.lift(held.one())
	p.hold(held.one(), 5, "SYN-P")
	stopped := p.strictCell(pinSettings[1], true, 100)
	p.stop(stopped.one())
	unbound := p.cell(produceSpot("S", false, 0))
	strokeAt(p.g.eng, unbound.pid, unbound.style, 2)
	noCart := p.cell(consumeSpot("S", false, 0))
	strokeAt(p.g.eng, noCart.pid, noCart.style, 2)
	p.restart()
	p.row(held, "departed holding 5, stroke of 1", p.stroke(held, 1), "held")
	p.row(stopped, "strict T0 L20, cart at the pack, stopped, stroke of 1", p.stroke(stopped, 1), "stop")
	p.row(unbound, "unbound, 2 no cart took before the restart, stroke of 1", p.stroke(unbound, 1), "logged no cart")
	p.row(noCart, "consume, no cart, 2 logged before the restart, stroke of 1", p.stroke(noCart, 1), "logged no cart")
}
