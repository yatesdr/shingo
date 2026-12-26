//go:build docker

package uop_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"shingo/protocol"

	"shingo/protocol/testutil"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/stationlog"
	"shingocore/uop"
)

// testStation is the envelope source every apply is attributed to. It is an
// argument, not a payload field: the applier takes the station the transport
// carried, not one the sender asserts.
const testStation = "ALN_001"

// makeBucketLevel is one pile row's level as the Edge sends it, its flush
// window closing now.
func makeBucketLevel(coreNodeName, payloadCode string, state protocol.LinesideBucketState, qty, drained int, seq int64) *protocol.LinesideBucketLevel {
	return &protocol.LinesideBucketLevel{
		CoreNodeName: coreNodeName,
		PayloadCode:  payloadCode,
		State:        state,
		Qty:          qty,
		Drained:      drained,
		SequenceID:   seq,
		WindowEnd:    time.Now().UTC(),
	}
}

// effectStroke is one stroke of a cart counted from the log (effectsArm): its
// side, its part, and its parts, signed as the count moves.
type effectStroke struct {
	reason protocol.BinUOPDeltaReason
	part   string
	parts  int
}

// effectsArm is a cart at a node, its strokes counted from testStation's log
// with the effects of the count (stationlog.Page.Effects): the station on era
// 1, the cart landed at the node at its own stamp, one page of one row per
// stroke at the station's next row.
type effectsArm struct {
	t     *testing.T
	db    *store.DB
	svc   *uop.InventoryDeltaService
	seat  string
	cart  int64
	stamp int64
}

// effectsSeat is the seat node newEffectsArm makes, and effectsStamp the stamp
// a cart's landing takes, plus its id.
const (
	effectsSeat  = "EFFECTS-SEAT"
	effectsStamp = int64(700)
)

// newEffectsArm is a cart of payload counted count at a seat of its own, in a
// database of its own.
func newEffectsArm(t *testing.T, payload string, count int) *effectsArm {
	t.Helper()
	db := testDB(t)
	svc := uop.NewInventoryDeltaService(db, service.NewBinManifestService(db, service.EpochAnnounce{}))
	var node int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, effectsSeat).Scan(&node), "the seat")
	cart := createTestBin(t, db, node, "BIN-EFFECTS", payload, count).ID
	_, err := db.Exec(`UPDATE bins SET uop_remaining = $2 WHERE id = $1`, cart, count)
	testutil.MustNoErr(t, err, "the cart's count")
	return countedAt(t, db, svc, cart, node, effectsSeat)
}

// countedAt counts cart's strokes at the node seat (its id node) from
// testStation's log: the station born on the log at era 1 unless it is, and
// the cart's landing there at its stamp.
func countedAt(t *testing.T, db *store.DB, svc *uop.InventoryDeltaService, cart, node int64, seat string) *effectsArm {
	t.Helper()
	a := &effectsArm{t: t, db: db, svc: svc, seat: seat, cart: cart, stamp: effectsStamp + cart}
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)
		ON CONFLICT DO NOTHING`, testStation)
	testutil.MustNoErr(t, err, "the station at era 1")
	_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'arrival', $3, $4, 1, 0)`, a.stamp, cart, node, testStation)
	testutil.MustNoErr(t, err, "the cart's landing")
	return a
}

// stroke counts s from a page of one row at the station's next row, a draw at
// seat 11 or a capture, and returns the changes the page counted.
func (a *effectsArm) stroke(s effectStroke) []stationlog.Counted {
	a.t.Helper()
	kind := "draw"
	var body map[string]any
	switch s.reason {
	case protocol.ReasonCaptureReduction:
		kind, body = "capture", map[string]any{"seat": 11, "part": s.part, "parts": -s.parts,
			"after": map[string]any{"cart": a.cart, "told": a.stamp}}
	default:
		role, n := protocol.ClaimRoleProduce, s.parts
		if s.reason == protocol.ReasonConsumeTick {
			role, n = protocol.ClaimRoleConsume, -s.parts
		}
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: role}, Part: s.part, Parts: n,
			CartPresent: true, CartPart: s.part, CartPartRecorded: true}
		body = map[string]any{"seat": 11, "node": a.seat, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": a.cart, "told": a.stamp}
	}
	return a.row(kind, body)
}

// row counts one row of kind with body from a page of its own at the station's
// next row, and returns the changes the page counted.
func (a *effectsArm) row(kind string, body map[string]any) []stationlog.Counted {
	a.t.Helper()
	var next int64
	testutil.MustNoErr(a.t, a.db.QueryRow(`SELECT applied_id + 1 FROM station_log_applied
		WHERE station_uid = $1 AND era = 1`, testStation).Scan(&next), "the station's next row")
	b, err := json.Marshal(body)
	testutil.MustNoErr(a.t, err, "a row body")
	row, err := json.Marshal(protocol.LogRow{ID: next, Kind: kind, Body: b})
	testutil.MustNoErr(a.t, err, "a row")
	page := stationlog.DecodePage(testStation, protocol.LogPage{Era: 1, First: next, Rows: []json.RawMessage{row}})
	page.Effects = a.svc
	res, err := a.db.ApplyLogPage(page, nil)
	testutil.MustNoErr(a.t, err, "apply the page, counting")
	if res.Outcome != stationlog.Stored {
		a.t.Fatalf("row %d: %+v, want stored", next, res)
	}
	return res.Counted
}

// seen is what the effects left of the cart: its action rows on the ledger
// (every op but the stroke's), its exceptions, and its row, each a line.
func (a *effectsArm) seen() []string {
	a.t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'ledger ' || l.op || '|' || l.source || '|' || COALESCE(l.before_uop::text, '-') || '|' || l.after_uop ||
			'|' || COALESCE(l.payload_code, '') || '|' || COALESCE(l.actor, '') || '|' || COALESCE(l.station_uid, '') ||
			'|' || COALESCE(n.name, '-') || '|' || COALESCE(l.metadata::text, '-') || '|' ||
			COALESCE(l.detail::text, '-') ||
			'|' || COALESCE(l.reason, '')
		   FROM bin_uop_ledger l LEFT JOIN nodes n ON n.id = l.node_id
		  WHERE l.bin_id = $1 AND l.op <> 'bin_uop_delta' ORDER BY l.id`,
		`SELECT 'exception ' || e.kind || '|' || COALESCE(e.payload_code, '') || '|' || COALESCE(e.station_uid, '') ||
			'|' || COALESCE(e.before_uop::text, '-') || '|' || COALESCE(e.after_uop::text, '-') || '|' ||
			COALESCE(e.op, '') || '|' || (e.recovered_at IS NOT NULL) || '|' || COALESCE(e.deepest_uop::text, '-')
		   FROM bin_uop_exception e WHERE e.bin_id = $1 ORDER BY e.id`,
		`SELECT 'bin ' || COALESCE(payload_code, '') || '|' || uop_remaining || '|' || (anomaly_at IS NOT NULL) || '|' ||
			COALESCE(manifest::text, '-') || '|' || manifest_confirmed || '|' || delta_epoch
		   FROM bins WHERE id = $1`,
	} {
		rows, err := a.db.Query(q, a.cart)
		testutil.MustNoErr(a.t, err, "read what the effects left")
		for rows.Next() {
			var line string
			testutil.MustNoErr(a.t, rows.Scan(&line), "a line")
			out = append(out, line)
		}
		testutil.MustNoErr(a.t, rows.Err(), "the lines")
		rows.Close()
	}
	return out
}

// TestCountFromLog_EachEffectWritesTheApplierRows: strokes counted from the
// log leave the rows the delta applier left beside the same strokes, each want
// read from the applier before it was deleted: a produce stroke binds a blank
// cart or a stale label at zero, rebinds one with parts aboard (flagged), binds
// nothing for its own part; a crossing opens, its continuation writes nothing,
// its recovery folds the depth; a capture to zero or below clears
// (released_overpack below), after a consume stroke too; a consume stroke to
// zero does not; one onto a blank cart crosses and binds nothing. Read: the
// cart's ledger rows but the strokes', its exceptions but their detail, its
// row; a clear is Cleared.
func TestCountFromLog_EachEffectWritesTheApplierRows(t *testing.T) {
	t.Parallel()
	const stocked = `{"items": [{"qty": 100, "catid": "PART"}]}`
	for _, c := range []struct {
		name    string
		payload string
		count   int
		strokes []effectStroke
		cleared bool
		want    []string
	}{
		{"a bind at zero onto a blank cart", "", 0, []effectStroke{{protocol.ReasonProduceTick, "PART-A", 3}}, false, []string{
			`ledger payload_bound_first_delta|service/inventory_delta_service.go:firstDeltaBind|0|0|PART-A||ALN_001|-|{"old_payload": ""}|-|`,
			`bin PART-A|3|false|{"items": []}|false|1`}},
		{"a bind at zero over a stale label", "PART-OLD", 0, []effectStroke{{protocol.ReasonProduceTick, "PART-A", 2}}, false, []string{
			`ledger payload_bound_first_delta|service/inventory_delta_service.go:firstDeltaBind|0|0|PART-A||ALN_001|-|{"old_payload": "PART-OLD"}|-|`,
			`bin PART-A|2|false|{"items": []}|true|1`}},
		{"a rebind with parts aboard", "PART-OLD", 480, []effectStroke{{protocol.ReasonProduceTick, "PART-A", 3}}, false, []string{
			`ledger payload_rebound_with_inventory|service/inventory_delta_service.go:reboundWithInventory|480|480|PART-A||ALN_001|-|` +
				`{"delta": 3, "old_payload": "PART-OLD", "inventory_at_rebind": 480}|-|`,
			`bin PART-A|483|true|{"items": []}|true|1`}},
		{"its own part", "PART-A", 5, []effectStroke{{protocol.ReasonProduceTick, "PART-A", 2}}, false, []string{
			`bin PART-A|7|false|` + stocked + `|true|1`}},
		{"a crossing, its continuation and its recovery", "PART-A", 1, []effectStroke{
			{protocol.ReasonConsumeTick, "PART-A", -3}, {protocol.ReasonConsumeTick, "PART-A", -2},
			{protocol.ReasonProduceTick, "PART-A", 10}}, false, []string{
			`exception negative_crossing|PART-A|ALN_001|1|-2|bin_uop_delta|true|-4`,
			`bin PART-A|6|false|` + stocked + `|true|1`}},
		{"a capture to zero", "PART-A", 4, []effectStroke{{protocol.ReasonCaptureReduction, "PART-A", -4}}, true, []string{
			`ledger released_capture_empty|service/inventory_delta_service.go:ApplyBinUOPDelta|0|0||||EFFECTS-SEAT|-|-|`,
			`exception boundary|||0|0|released_capture_empty|false|-`,
			`bin |0|false|-|false|2`}},
		{"a capture below zero", "PART-A", 2, []effectStroke{{protocol.ReasonCaptureReduction, "PART-A", -5}}, true, []string{
			`ledger released_overpack|service/inventory_delta_service.go:ApplyBinUOPDelta|-3|0||||EFFECTS-SEAT|-|{"declared": -3, "overpack": 3}|`,
			`exception negative_crossing|PART-A|ALN_001|2|-3|bin_uop_delta|false|-`,
			`exception boundary|||-3|0|released_overpack|false|-`,
			`bin |0|false|-|false|2`}},
		{"a consume stroke to zero", "PART-A", 3, []effectStroke{{protocol.ReasonConsumeTick, "PART-A", -3}}, false, []string{
			`bin PART-A|0|false|` + stocked + `|true|1`}},
		{"a consume, then a capture to zero", "PART-A", 6, []effectStroke{{protocol.ReasonConsumeTick, "PART-A", -2},
			{protocol.ReasonCaptureReduction, "PART-A", -4}}, true, []string{
			`ledger released_capture_empty|service/inventory_delta_service.go:ApplyBinUOPDelta|0|0||||EFFECTS-SEAT|-|-|`,
			`exception boundary|||0|0|released_capture_empty|false|-`,
			`bin |0|false|-|false|2`}},
		{"a consume stroke onto a blank cart", "", 0, []effectStroke{{protocol.ReasonConsumeTick, "PART-A", -1}}, false, []string{
			`exception negative_crossing|PART-A|ALN_001|0|-1|bin_uop_delta|false|-`,
			`bin |-1|false|-|false|1`}},
	} {
		logged := newEffectsArm(t, c.payload, c.count)
		cleared := false
		for _, s := range c.strokes {
			counted := logged.stroke(s)
			if len(counted) != 1 {
				t.Fatalf("%s: the page counted %+v, want its one stroke", c.name, counted)
			}
			cleared = cleared || counted[0].Cleared
		}
		if got := logged.seen(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: counted from the log the cart shows\n  %s\nwant what the applier left\n  %s",
				c.name, strings.Join(got, "\n  "), strings.Join(c.want, "\n  "))
		}
		if cleared != c.cleared {
			t.Errorf("%s: a change marked Cleared: %t, want %t", c.name, cleared, c.cleared)
		}
	}
}

// TestCountFromLog_ACaptureTakesItsPartsOffTheBinItNames: a RELEASE's capture
// row names the bin it worked out (its cart), and the parts come off that bin
// where the seat held none, or another. A row that names none, as an older
// station's, takes them off the seat's bin after it, and off no bin where the
// seat held none. The bin's count and its fold agree on every row: the bin was
// counted at no station before it was set down here, and a seat that has not
// heard it land, told less than that count's stamp or nothing, still has its
// capture after the count.
func TestCountFromLog_ACaptureTakesItsPartsOffTheBinItNames(t *testing.T) {
	t.Parallel()
	// The seat's told stamp, off the bin's landing: at it, below the count
	// before it, or none.
	const heard, unheard, untold = 0, -20, 1
	for _, c := range []struct {
		name         string
		names, holds bool // the row names the bin; the seat holds it
		another      bool // the seat holds another
		told         int64
		left         int
	}{
		{"named, the seat holds it", true, true, false, heard, 35},
		{"named, the seat holds none", true, false, false, unheard, 35},
		{"named, the seat holds none and was told nothing", true, false, false, untold, 35},
		{"named, the seat holds another", true, false, true, unheard, 35},
		{"named, the seat holds another and was told nothing", true, false, true, untold, 35},
		{"named, the seat told of the landing holds none", true, false, false, heard, 35},
		{"not named, the seat holds it", false, true, false, heard, 35},
		{"not named, the seat holds none", false, false, false, unheard, 40},
	} {
		a := newEffectsArm(t, "PART-A", 40)
		_, err := a.db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 40, 'cycle_count', $2)`, a.cart, a.stamp-10)
		testutil.MustNoErr(t, err, "the bin counted before it was set down here")
		after := map[string]any{"count": 0}
		if c.told != untold {
			after["told"] = a.stamp + c.told
		}
		if c.holds {
			after["cart"] = a.cart
		} else if c.another {
			after["cart"] = a.cart + 1
		}
		body := map[string]any{"seat": 11, "node": a.seat, "part": "PART-A", "parts": 5, "after": after}
		if c.names {
			body["cart"] = a.cart
		}
		a.row("capture", body)
		var left int
		testutil.MustNoErr(t, a.db.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, a.cart).Scan(&left), "the bin's count")
		folded, err := stationlog.Fold(a.db, a.cart)
		testutil.MustNoErr(t, err, "the bin's fold")
		if left != c.left || folded.Count != c.left {
			t.Errorf("%s: a capture of 5 leaves the bin of 40 at %d, its fold at %d; want both %d", c.name, left, folded.Count, c.left)
		}
	}
}

// TestCountFromLog_TheCarryWritesOneRowPerScopeThatMovedACount: a station's
// cutover row carries five scopes: one Core holds no row of (its net added),
// one Core applied part of (the rest added), one Core applied all of (nothing
// added), one whose cart moved to a later generation (listed, flagged, nothing
// added), and one that takes its cart below zero. Counted from the log with
// the effects of the count (CountedTx), the carry writes one cutover_carry row
// per scope that moved a count, at the cart's node, and the crossing below zero; none for the
// others. The page again, and the cutover row re-sent in the next era after
// Core closed the first there (a row then: the first stays the cutover), add
// nothing and write no row.
func TestCountFromLog_TheCarryWritesOneRowPerScopeThatMovedACount(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := levelService(db)
	const station = "edge-carry-rows.line"
	var node int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ('CARRY-SEAT') RETURNING id`).Scan(&node), "the seat")
	cart := func(label string, count int, epoch int64) int64 {
		id := createTestBin(t, db, node, label, "PART-A", count).ID
		_, err := db.Exec(`UPDATE bins SET uop_remaining = $2, delta_epoch = $3 WHERE id = $1`, id, count, epoch)
		testutil.MustNoErr(t, err, "the cart's count and generation")
		return id
	}
	added, rest, applied, listed, below := cart("BIN-CARRY-ADDED", 40, 1), cart("BIN-CARRY-REST", 30, 1),
		cart("BIN-CARRY-APPLIED", 20, 1), cart("BIN-CARRY-LISTED", 50, 2), cart("BIN-CARRY-BELOW", 2, 1)
	for _, s := range []struct{ cart, seq, net int64 }{{rest, 4, 3}, {applied, 12, 8}, {listed, 7, 0}} {
		_, err := db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net)
			VALUES ($1, 'bin', $2::bigint::text, 1, $3, $4)`, station, s.cart, s.seq, s.net)
		testutil.MustNoErr(t, err, "an old-stream scope")
	}
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 1")
	body, err := json.Marshal(map[string]any{"carried": []stationlog.Carry{{Bin: added, Epoch: 1, Seq: 2, Net: 5},
		{Bin: rest, Epoch: 1, Seq: 6, Net: 8}, {Bin: applied, Epoch: 1, Seq: 12, Net: 8},
		{Bin: listed, Epoch: 1, Seq: 9, Net: 4}, {Bin: below, Epoch: 1, Seq: 3, Net: -5}}})
	testutil.MustNoErr(t, err, "the cutover row")
	apply := func(era, first int64, kinds ...string) stationlog.Result {
		t.Helper()
		p := protocol.LogPage{Era: era, First: first}
		for i, kind := range kinds {
			b := json.RawMessage(`{"delta":1}`)
			if kind == stationlog.KindCutover {
				b = body
			}
			row, err := json.Marshal(protocol.LogRow{ID: first + int64(i), Kind: kind, Body: b})
			testutil.MustNoErr(t, err, "a row")
			p.Rows = append(p.Rows, row)
		}
		page := stationlog.DecodePage(station, p)
		page.Effects = svc
		res, err := db.ApplyLogPage(page, nil)
		testutil.MustNoErr(t, err, "apply the page, counting")
		return res
	}
	carries := func() []string {
		t.Helper()
		var out []string
		rows, err := db.Query(`SELECT b.label || '|' || l.before_uop || '|' || l.after_uop || '|' || l.station_uid || '|' ||
			COALESCE(n.name, '-') || '|' || l.payload_code || '|' || COALESCE(l.detail::text, '-')
			FROM bin_uop_ledger l JOIN bins b ON b.id = l.bin_id LEFT JOIN nodes n ON n.id = l.node_id
			WHERE l.op = 'cutover_carry' ORDER BY l.id`)
		testutil.MustNoErr(t, err, "the carry's rows")
		defer rows.Close()
		for rows.Next() {
			var line string
			testutil.MustNoErr(t, rows.Scan(&line), "a row")
			out = append(out, line)
		}
		testutil.MustNoErr(t, rows.Err(), "the rows")
		return out
	}
	want := []string{
		`BIN-CARRY-ADDED|40|45|` + station + `|CARRY-SEAT|PART-A|{"id": 2, "era": 1}`,
		`BIN-CARRY-REST|30|35|` + station + `|CARRY-SEAT|PART-A|{"id": 2, "era": 1}`,
		`BIN-CARRY-BELOW|2|-3|` + station + `|CARRY-SEAT|PART-A|{"id": 2, "era": 1}`,
	}
	if res := apply(1, 1, "reading", stationlog.KindCutover); res.Outcome != stationlog.Stored || res.Cutover == nil {
		t.Fatalf("the cutover page: %+v, want stored with its cutover taken", res)
	}
	if got := carries(); !reflect.DeepEqual(got, want) {
		t.Errorf("the carry wrote\n  %s\nwant one row per scope that moved a count\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	var flagged, crossing bool
	testutil.MustNoErr(t, db.QueryRow(`SELECT anomaly_at IS NOT NULL FROM bins WHERE id = $1`, listed).Scan(&flagged), "the listed cart")
	testutil.MustNoErr(t, db.QueryRow(`SELECT EXISTS (SELECT 1 FROM bin_uop_exception WHERE bin_id = $1
		AND kind = 'negative_crossing' AND recovered_at IS NULL AND before_uop = 2 AND after_uop = -3)`, below).Scan(&crossing),
		"the crossing")
	if !flagged || !crossing {
		t.Errorf("the listed cart flagged %t, the cart below zero crossing %t; want both", flagged, crossing)
	}
	if res := apply(1, 1, "reading", stationlog.KindCutover); res.Outcome != stationlog.Repeat {
		t.Errorf("the page again: %+v, want a repeat", res)
	}
	ans, err := db.AnswerLogHeartbeat(station, protocol.LogHead{Era: 1, Head: 1})
	testutil.MustNoErr(t, err, "the heartbeat of a log that went back")
	if !ans.Closed || ans.Era != 2 {
		t.Fatalf("the heartbeat: %+v, want era 1 closed and era 2 named", ans)
	}
	if res := apply(2, 1, stationlog.KindCutover); res.Cutover != nil || len(res.Counted) != 0 {
		t.Errorf("the cutover row again in era 2: %+v, want it a row, no cutover taken, nothing counted", res)
	}
	if got := carries(); !reflect.DeepEqual(got, want) {
		t.Errorf("after the page again and the cutover re-sent the carry wrote\n  %s\nwant still\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
