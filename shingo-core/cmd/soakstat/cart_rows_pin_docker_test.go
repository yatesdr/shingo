//go:build docker

package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
	"shingocore/uop"
)

// The pin K12 waits for (CS8): the readers of a cart's rows that stay (the
// per-bin timeline and cmd/soakstat) read through one function
// (stationlog.CartRowsSQL), so each shows the same rows before K12's flip and
// after it. The flip is simulated as K12 makes it: Core writes no ledger
// stroke row (op bin_uop_delta) for the station on the log; unflipped, each
// stroke also stands as the delta the deleted delta applier wrote, as a
// plant's history holds it. A stroke's effects write their rows either way,
// through the log apply's writers (uop.InventoryDeltaService.CountedTx).

// pinCart is one scripted plant: a station on the old stream that starts its
// log, its seat node and its cart, on a scripted clock, and the effects of its
// strokes.
type pinCart struct {
	t       *testing.T
	db      *store.DB
	svc     *uop.InventoryDeltaService
	station string
	part    string
	seat    int64
	cart    int64
	base    time.Time
	step    int
	flipped bool
}

// pinStation, pinSeat, pinPart and pinOther are the script's names; nothing
// is a plant's.
const (
	pinStation = "pin-edge.line"
	pinSeat    = "PIN-SEAT"
	pinPart    = "PIN-PART"
	pinOther   = "PIN-OTHER"
)

// at is the scripted clock's next instant, a minute after the last.
func (p *pinCart) at() time.Time {
	p.step++
	return p.base.Add(time.Duration(p.step) * time.Minute)
}

// action writes one ledger action through the ledger's own writer, at the
// next instant.
func (p *pinCart) action(op string, before *int, after int) {
	p.t.Helper()
	at := p.at()
	testutil.MustNoErr(p.t, audit.AppendBinUOP(p.db.DB, p.cart, before, after, op, "pin", nil, p.part, "pin",
		audit.BinUOPContext{NodeID: &p.seat, StationUID: p.station}), "write "+op)
	p.stampLedger(at)
}

// refusal writes one observation row (before and after alike) as the
// refusing writers do (audit.AppendBinUOPOverride), at the next instant.
func (p *pinCart) refusal(op string, count int, meta string) {
	p.t.Helper()
	at := p.at()
	testutil.MustNoErr(p.t, audit.AppendBinUOPOverride(p.db.DB, p.cart, count, count, op, "pin", nil, p.part, "",
		p.station, []byte(meta)), "write "+op)
	p.stampLedger(at)
}

// stampLedger puts the newest ledger row on the scripted clock.
func (p *pinCart) stampLedger(at time.Time) {
	p.t.Helper()
	_, err := p.db.Exec(`UPDATE bin_uop_ledger SET applied_at = $1 WHERE id = (SELECT max(id) FROM bin_uop_ledger)`, at)
	testutil.MustNoErr(p.t, err, "stamp the ledger row")
}

// delta writes a stroke as the delta applier did, at the given instant: one
// consume part from Core's count before, healing healed more (a part Core
// dropped earlier, signed as the stroke: the count moves by -1+healed).
func (p *pinCart) delta(at time.Time, before, healed int) {
	p.t.Helper()
	eff := -1 + healed
	p.applied(at, protocol.ReasonConsumeTick, p.part, before, eff,
		fmt.Sprintf(`{"reason":"consume_tick","delta":%d,"wire_delta":-1,"healed":%d}`, eff, healed))
}

// applied writes an applied delta's ledger row as the deleted delta applier
// did (the row and its copy in the draws history, before_log by the station's
// stream, testdb.CopyDrawToHistory), at the given instant: parts of part,
// signed as the count moves, from Core's count before, its metadata meta.
func (p *pinCart) applied(at time.Time, reason protocol.BinUOPDeltaReason, part string, before, parts int, meta string) {
	p.t.Helper()
	var id int64
	testutil.MustNoErr(p.t, p.db.QueryRow(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, payload_code, station_uid, metadata, node_id, reason, applied_at)
		VALUES ($1, $2, $3, 'bin_uop_delta', 'service/inventory_delta_service.go', $4, $5, $6, $7, $8, $9) RETURNING id`,
		p.cart, before, before+parts, part, p.station, meta, p.seat, string(reason), at).Scan(&id), "write a delta")
	testdb.CopyDrawToHistory(p.t, p.db.DB, id)
}

// produced is a produce stroke on the log, row id: one part of part onto the
// cart from the seat's count before, at the next instant, and before the flip
// its produce_tick delta too; then its effects. Returns the count after.
func (p *pinCart) produced(id int64, part string, before int) int {
	p.t.Helper()
	at := p.at()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce}, Part: part,
		Parts: 1, CartPresent: true, CartPart: part, CartPartRecorded: true, Count: before}
	body, err := json.Marshal(map[string]any{"seat": 11, "node": pinSeat, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": p.cart, "after": map[string]any{"cart": p.cart, "count": before + 1}})
	testutil.MustNoErr(p.t, err, "a produce stroke")
	row, err := json.Marshal(protocol.LogRow{ID: id, Kind: stationlog.KindDraw, Body: body})
	testutil.MustNoErr(p.t, err, "a row")
	if !p.flipped {
		p.applied(at, protocol.ReasonProduceTick, part, before, 1, `{"reason":"produce_tick","delta":1,"wire_delta":1,"healed":0}`)
	}
	p.applyPage(protocol.LogPage{Era: 1, First: id, Rows: []json.RawMessage{row}}, at)
	p.effect(stationlog.KindDraw, id, protocol.ReasonProduceTick, part, before, before+1)
	return before + 1
}

// effect runs the effects of the stroke at row id (its kind, side and part,
// the cart's count before and after it) as the log apply does (CountedTx),
// the cart's count written first as it writes it, and
// puts the rows they write on the clock at the last step's instant.
func (p *pinCart) effect(kind string, id int64, reason protocol.BinUOPDeltaReason, part string, before, after int) {
	p.t.Helper()
	var (
		payload string
		last    int64
	)
	testutil.MustNoErr(p.t, p.db.QueryRow(`UPDATE bins SET uop_remaining = $2 WHERE id = $1 RETURNING payload_code`,
		p.cart, after).Scan(&payload), "the cart's count")
	testutil.MustNoErr(p.t, p.db.QueryRow(`SELECT COALESCE(max(id), 0) FROM bin_uop_ledger`).Scan(&last), "the ledger's head")
	tx, err := p.db.Begin()
	testutil.MustNoErr(p.t, err, "begin the effects")
	_, err = p.svc.CountedTx(tx, stationlog.Change{Station: p.station, Era: 1, ID: id, Kind: kind, Reason: reason,
		Part: part, Cart: p.cart, Payload: payload, Before: before, After: after})
	testutil.MustNoErr(p.t, err, "run the effects")
	testutil.MustNoErr(p.t, tx.Commit(), "commit the effects")
	_, err = p.db.Exec(`UPDATE bin_uop_ledger SET applied_at = $1 WHERE id > $2`,
		p.base.Add(time.Duration(p.step)*time.Minute), last)
	testutil.MustNoErr(p.t, err, "stamp the effects' rows")
}

// draw is a consume draw row's body as the Edge writes it at the seat: one
// part off the cart at count before, the seat after it.
func (p *pinCart) draw(before int) json.RawMessage {
	p.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: p.part,
		Parts: 1, CartPresent: true, CartPart: p.part, CartPartRecorded: true, Count: before}
	b, err := json.Marshal(map[string]any{"seat": 11, "node": pinSeat, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": p.cart, "after": map[string]any{"cart": p.cart, "count": before - 1}})
	testutil.MustNoErr(p.t, err, "a draw")
	return b
}

// strokes are n strokes at the station on the log from the seat's count
// before, at the next instant: the page of draws from row first and, before
// the flip, each stroke's delta too, the first healing healed (Core's count
// before it is the seat's less healed). Returns the count after.
func (p *pinCart) strokes(first int64, n, before, healed int) int {
	p.t.Helper()
	at := p.at()
	page := protocol.LogPage{Era: 1, First: first}
	for k := range n {
		row, err := json.Marshal(protocol.LogRow{ID: first + int64(k), Kind: stationlog.KindDraw, Body: p.draw(before - k)})
		testutil.MustNoErr(p.t, err, "a row")
		page.Rows = append(page.Rows, row)
		switch {
		case p.flipped:
		case k == 0:
			p.delta(at, before-healed, healed)
		default:
			p.delta(at, before-k, 0)
		}
	}
	p.applyPage(page, at)
	return before - n
}

// capture is a RELEASE's capture on the log, row id: parts off the cart from
// the seat's count before, at the next instant, its body as the Edge writes it
// (the seat and its node); before the flip its capture_reduction delta too, at
// the seat as the delta applier stamped it. Returns the count after.
func (p *pinCart) capture(id int64, before, parts int) int {
	p.t.Helper()
	at := p.at()
	body, err := json.Marshal(map[string]any{"seat": 11, "node": pinSeat, "part": p.part, "parts": parts,
		"after": map[string]any{"cart": p.cart, "count": before - parts}})
	testutil.MustNoErr(p.t, err, "a capture")
	row, err := json.Marshal(protocol.LogRow{ID: id, Kind: stationlog.KindCapture, Body: body})
	testutil.MustNoErr(p.t, err, "a row")
	if !p.flipped {
		p.applied(at, protocol.ReasonCaptureReduction, p.part, before, -parts,
			fmt.Sprintf(`{"reason":"capture_reduction","delta":%d}`, -parts))
	}
	p.applyPage(protocol.LogPage{Era: 1, First: id, Rows: []json.RawMessage{row}}, at)
	return before - parts
}

// applyPage applies a page of the station's log, its rows on the clock at at.
func (p *pinCart) applyPage(page protocol.LogPage, at time.Time) {
	p.t.Helper()
	res, err := p.db.ApplyLogPage(stationlog.DecodePage(p.station, page), nil)
	testutil.MustNoErr(p.t, err, "apply a page")
	if res.Outcome != stationlog.Stored {
		p.t.Fatalf("page from %d: %+v, want stored", page.First, res)
	}
	_, err = p.db.Exec(`UPDATE station_log SET applied_at = $1 WHERE station_uid = $2 AND era = $3 AND id >= $4`,
		at, p.station, page.Era, page.First)
	testutil.MustNoErr(p.t, err, "stamp the page")
}

// scriptCart is the plant with n strokes at the station on the log, flipped
// or not: a load of n+1; a stroke on the old stream, and one Core drops there
// on a payload mismatch; the station's log starts; n strokes, the first
// healing the dropped part at Core, the last below zero; a count; a RELEASE
// capturing two parts on the log; a stroke below zero again (a crossing);
// one of each other effect: a produce stroke recovering it, one of another
// part binding at zero, one rebinding with a part aboard, a capture of both
// clearing the cart; a lift; and Core's refusal of a stale ingest. An order
// spans the run (soakstat's plant-hours).
func scriptCart(t *testing.T, n int, flipped bool) *pinCart {
	t.Helper()
	db := testdb.Open(t)
	p := &pinCart{t: t, db: db, station: pinStation, part: pinPart, flipped: flipped,
		svc:  uop.NewInventoryDeltaService(db, service.NewBinManifestService(db, service.EpochAnnounce{})),
		base: time.Date(2026, 3, 4, 6, 0, 0, 0, time.UTC)}
	bt := testdb.SetupStandardData(t, db).BinType.ID
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, pinSeat).Scan(&p.seat), "the seat")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, node_id, label) VALUES ($1, $2, $3, 'PIN-CART')
		RETURNING id`, bt, p.part, p.seat).Scan(&p.cart), "the cart")
	o := testdb.CreateOrder(t, db)
	_, err := db.Exec(`UPDATE orders SET created_at = $1 WHERE id = $2`, p.base, o.ID)
	testutil.MustNoErr(t, err, "date the order")
	_, err = db.Exec(`UPDATE order_history SET created_at = $1 WHERE order_id = $2`, p.base, o.ID)
	testutil.MustNoErr(t, err, "date its history")
	_, err = db.Exec(`INSERT INTO order_history (order_id, status, created_at) VALUES ($1, 'confirmed', $2)`,
		o.ID, p.base.Add(2*time.Hour))
	testutil.MustNoErr(t, err, "end the run")

	count := n + 1
	p.action(audit.OpSetForProduction, nil, count)
	p.delta(p.at(), count, 0)
	count--
	p.refusal(audit.OpPayloadMismatchDropped, count, `{"delta":-1}`)
	count--
	_, err = db.AnswerLogHeartbeat(p.station, protocol.LogHead{Era: 1})
	testutil.MustNoErr(t, err, "the log's first heartbeat")
	at := p.at()
	start, err := json.Marshal(protocol.LogRow{ID: 1, Kind: protocol.LogKindStart,
		Body: json.RawMessage(`{"mark":"pin-start","at":"` + at.Format(protocol.LogTimeLayout) + `"}`)})
	testutil.MustNoErr(t, err, "the start row")
	p.applyPage(protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{start}}, at)
	count = p.strokes(2, n, count, -1)
	p.action(audit.OpCycleCount, &count, 3)
	count = p.capture(int64(n)+2, 3, 2)
	p.action(audit.OpReleasedEmpty, &count, 0)
	count = p.strokes(int64(n)+3, 1, 0, 0)
	p.effect(stationlog.KindDraw, int64(n)+3, protocol.ReasonConsumeTick, p.part, 0, count)
	count = p.produced(int64(n)+4, p.part, count)
	count = p.produced(int64(n)+5, pinOther, count)
	count = p.produced(int64(n)+6, p.part, count)
	count = p.capture(int64(n)+7, count, count)
	p.effect(stationlog.KindCapture, int64(n)+7, protocol.ReasonCaptureReduction, p.part, 2, count)
	p.action(audit.OpLifted, &count, count)
	p.refusal(audit.OpIngestStaleEpochRefused, count, `{"reason":"pin"}`)
	return p
}

// readKept is what each reader of a cart's rows that stays shows of the
// plant, by reader. The ledger's ids are storage keys (the flip writes fewer
// ledger rows, so the ids after them differ): a timeline row read from the
// ledger is shown without its id; a row read from the log keeps its id, the
// Edge's.
func readKept(t *testing.T, p *pinCart) map[string]string {
	t.Helper()
	out := map[string]string{}
	timeline, err := audit.ListBinUOPByBin(p.db.DB, p.cart, 500, 0)
	testutil.MustNoErr(t, err, "the per-bin timeline")
	for i := range timeline {
		if timeline[i].Source != stationlog.LogSource {
			timeline[i].ID = 0
		}
	}
	b, err := json.Marshal(timeline)
	testutil.MustNoErr(t, err, "show the timeline")
	out["the per-bin timeline"] = string(b)

	rel, err := releasesChanged(p.db.DB)
	testutil.MustNoErr(t, err, "soakstat's releases")
	after, err := ticksAfterReleases(p.db.DB)
	testutil.MustNoErr(t, err, "soakstat's ticks after a release")
	pulls, hours, err := stationPulls(p.db.DB)
	testutil.MustNoErr(t, err, "soakstat's station pulls")
	bal, err := fixtureBalance(p.db.DB)
	testutil.MustNoErr(t, err, "soakstat's balance")
	out["cmd/soakstat"] = fmt.Sprintf("releases %+v; after a release %+v; pulls %+v over %.2f h; balance %+v",
		rel, after, pulls, hours, bal)
	return out
}

// atTheSeat fails for each stroke row of the cart's timeline that is not at
// the seat's node, where the script draws and captures every stroke.
func atTheSeat(t *testing.T, n int, p *pinCart) {
	t.Helper()
	timeline, err := audit.ListBinUOPByBin(p.db.DB, p.cart, 500, 0)
	testutil.MustNoErr(t, err, "the per-bin timeline")
	captures := 0
	for _, r := range timeline {
		if r.Op != stationlog.StrokeOp {
			continue
		}
		var meta struct{ Kind string }
		if r.Source == stationlog.LogSource && r.Metadata != nil {
			testutil.MustNoErr(t, json.Unmarshal([]byte(*r.Metadata), &meta), "a log row's metadata")
		}
		if meta.Kind == stationlog.KindCapture {
			captures++
		}
		if r.NodeID == nil || *r.NodeID != p.seat {
			t.Errorf("%d strokes, flipped %t: the stroke row %s %d (%q) is at node %v, want the seat's, %d: a log "+
				"row is at its verdict's node (stationlog.CartRowsSQL)", n, p.flipped, r.Source, r.ID,
				meta.Kind, r.NodeID, p.seat)
		}
	}
	if captures != 2 {
		t.Fatalf("%d strokes, flipped %t: the timeline holds %d captures from the log, want 2 (an input this pin "+
			"needs)", n, p.flipped, captures)
	}
}

// TestCartRows_TheSameRowsBeforeAndAfterTheFlip: the scripted cart (a load, a
// stroke on the old stream, a refused delta there, then its station's log:
// strokes, a count, a RELEASE and its capture, a stroke after it, one of each
// stroke's effect (a crossing and its recovery, a bind, a rebind, a capture's
// clear), a lift and a refused ingest) reads the same through the per-bin
// timeline and cmd/soakstat before K12's flip and after it, row for row and in
// order; soakstat, which sums, at 1, 5, 10, 25 and 50 strokes on the log. Each
// stroke row is at the seat's node either way, as the old stream stamped it.
func TestCartRows_TheSameRowsBeforeAndAfterTheFlip(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 5, 10, 25, 50} {
		unflipped, flipped := scriptCart(t, n, false), scriptCart(t, n, true)
		atTheSeat(t, n, unflipped)
		atTheSeat(t, n, flipped)
		before, after := readKept(t, unflipped), readKept(t, flipped)
		for _, reader := range []string{"the per-bin timeline", "cmd/soakstat"} {
			if before[reader] != after[reader] {
				t.Errorf("%d strokes on the log: %s changes at the flip; it should read each stroke from one "+
					"source (stationlog.CartRowsSQL).\nbefore: %s\nafter:  %s", n, reader, before[reader], after[reader])
			}
		}
	}
}
