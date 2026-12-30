//go:build docker

package stationlog_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/internal/helpers"
	"shingocore/store/plantclaims"
	"shingocore/store/sourceability"
	"shingocore/store/stationlog"
)

// The page apply (stationlog.ApplyPage): Core's copy of a station's log,
// stored above its applied row one page and one transaction at a time.

// wirePage is a page as an Edge sends it: rows first, first+1, ..., each a
// reading row whose body names its id.
func wirePage(t *testing.T, era, first int64, n int) protocol.LogPage {
	t.Helper()
	p := protocol.LogPage{Era: era, First: first}
	for i := range n {
		id := first + int64(i)
		p.Rows = append(p.Rows, rowJSON(t, protocol.LogRow{ID: id, Kind: "reading",
			Body: json.RawMessage(fmt.Sprintf(`{"delta":1,"n":%d}`, id))}))
	}
	return p
}

// rowJSON is one row's wire bytes.
func rowJSON(t *testing.T, r protocol.LogRow) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(r)
	testutil.MustNoErr(t, err, "marshal a row")
	return b
}

// apply decodes and applies a wire page for station.
func apply(t *testing.T, db *store.DB, station string, p protocol.LogPage) stationlog.Result {
	t.Helper()
	res, err := db.ApplyLogPage(stationlog.DecodePage(station, p), nil)
	testutil.MustNoErr(t, err, "apply the page")
	return res
}

// logged is station's rows in Core's copy, "era|id|kind|body", in key order.
func logged(t *testing.T, db *store.DB, station string) []string {
	t.Helper()
	return rows(t, db, `SELECT era || '|' || id || '|' || kind || '|' || body::text FROM station_log
		WHERE station_uid = $1 ORDER BY era, id`, station)
}

// setAside is station's set-aside rows, "era|id|kind|reason|raw", in key order.
func setAside(t *testing.T, db *store.DB, station string) []string {
	t.Helper()
	return rows(t, db, `SELECT era || '|' || id || '|' || kind || '|' || reason || '|' || convert_from(raw, 'UTF8')
		FROM station_log_exceptions WHERE station_uid = $1 ORDER BY era, id`, station)
}

// appliedRow is station's "era|applied", or "none" when it has no row.
func appliedRow(t *testing.T, db *store.DB, station string) string {
	t.Helper()
	got := rows(t, db, `SELECT era || '|' || applied_id FROM station_log_applied WHERE station_uid = $1`, station)
	if len(got) == 0 {
		return "none"
	}
	return got[0]
}

func rows(t *testing.T, db *store.DB, q string, args ...any) []string {
	t.Helper()
	r, err := db.Query(q, args...)
	testutil.MustNoErr(t, err, q)
	defer r.Close()
	out := []string{}
	for r.Next() {
		var s string
		testutil.MustNoErr(t, r.Scan(&s), "scan")
		out = append(out, s)
	}
	testutil.MustNoErr(t, r.Err(), q)
	return out
}

// TestApplyPage_ARepeatedPageIsANoOp: a station's first page (rows 1-3, era 4,
// so the era is the page's and not a default) is stored and moves the applied
// row to 3; the same page again, and its first two rows alone, are repeats:
// nothing written, the applied row still 3.
func TestApplyPage_ARepeatedPageIsANoOp(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-replay.line"
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 4, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 4")
	if res := apply(t, db, station, wirePage(t, 4, 1, 3)); res.Outcome != stationlog.Stored || res.Applied != 3 {
		t.Fatalf("the first page: %+v, want stored to row 3", res)
	}
	want := []string{`4|1|reading|{"n": 1, "delta": 1}`, `4|2|reading|{"n": 2, "delta": 1}`, `4|3|reading|{"n": 3, "delta": 1}`}
	if got := logged(t, db, station); !reflect.DeepEqual(got, want) {
		t.Fatalf("the rows stored = %q, want %q", got, want)
	}
	for _, p := range []protocol.LogPage{wirePage(t, 4, 1, 3), wirePage(t, 4, 1, 2)} {
		if res := apply(t, db, station, p); res.Outcome != stationlog.Repeat || res.Applied != 3 {
			t.Errorf("page %d-%d again: %+v, want a repeat at applied row 3", p.First, p.First+int64(len(p.Rows))-1, res)
		}
	}
	if got := logged(t, db, station); !reflect.DeepEqual(got, want) {
		t.Errorf("after the repeats the rows are %q, want %q", got, want)
	}
	if got := appliedRow(t, db, station); got != "4|3" {
		t.Errorf("after the repeats the applied row is %s, want 4|3", got)
	}
}

// TestApplyPage_APageNotAtAppliedPlusOneIsRefusedAndWritesNothing: with the
// station applied to row 3 of era 2, a page that leaves a gap (5-6) and one in
// another era (era 1 and era 3, rows 4-5) are each refused: no row stored or
// set aside, the applied row still 2|3. A station Core has no row for is
// refused a page not at row 1 without one being made for it. A page that
// overlaps the applied row is stored from its new rows
// (TestApplyPage_APageOverlappingTheAppliedRowAppliesFromItsNewRows).
func TestApplyPage_APageNotAtAppliedPlusOneIsRefusedAndWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-gap.line"
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 2, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 2")
	apply(t, db, station, wirePage(t, 2, 1, 3))
	before := logged(t, db, station)
	for _, p := range []protocol.LogPage{wirePage(t, 2, 5, 2), wirePage(t, 1, 4, 2), wirePage(t, 3, 4, 2)} {
		p.Rows = append(p.Rows, json.RawMessage(`{"id":"bad"}`))
		res := apply(t, db, station, p)
		if res.Outcome != stationlog.Refused || res.Era != 2 || res.Applied != 3 {
			t.Errorf("era %d rows %d-%d: %+v, want refused at era 2 row 3", p.Era, p.First, p.First+int64(len(p.Rows))-1, res)
		}
	}
	if got := logged(t, db, station); !reflect.DeepEqual(got, before) {
		t.Errorf("after the refusals the rows are %q, want %q", got, before)
	}
	if got := setAside(t, db, station); len(got) != 0 {
		t.Errorf("a refused page set rows aside: %q", got)
	}
	if got := appliedRow(t, db, station); got != "2|3" {
		t.Errorf("after the refusals the applied row is %s, want 2|3", got)
	}
	const stranger = "edge-gap-new.line"
	if res := apply(t, db, stranger, wirePage(t, 0, 7, 1)); res.Outcome != stationlog.Refused {
		t.Errorf("a new station's page at row 7: %+v, want refused", res)
	}
	if got := appliedRow(t, db, stranger); got != "none" {
		t.Errorf("a refused page made the new station's applied row %s, want none", got)
	}
}

// TestApplyPage_RowsTheStationNoLongerHoldsAreOneLostRange: a page that says how
// many rows just below its first are gone is taken where the row Core wants next is
// one of them, in the station's era and in one Core holds open: its rows are stored,
// and the rows Core never had are one row set aside that says how many. The page
// again stores nothing. One whose rows gone begin above the row Core wants, as when
// the page before it failed, is refused whole. A page that reaches down to rows
// Core holds has lost none.
func TestApplyPage_RowsTheStationNoLongerHoldsAreOneLostRange(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-lost.line"
	for _, q := range []string{
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 2, 3)`,
		`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, NULL, 5)`,
	} {
		_, err := db.Exec(q, station)
		testutil.MustNoErr(t, err, q)
	}
	stored := map[int64]int{}
	for _, c := range []struct {
		what             string
		era, first, gone int64
		n                int
		out              stationlog.Outcome
		applied          int64
	}{
		{"rows gone from above the row Core wants", 2, 9, 4, 2, stationlog.Refused, 3},
		{"rows 4-8 gone", 2, 9, 5, 2, stationlog.Stored, 10},
		{"the page again", 2, 9, 5, 2, stationlog.Repeat, 10},
		{"a page that counts none gone", 2, 13, 0, 1, stationlog.Refused, 10},
		{"a second hole, counted from a row Core holds", 2, 13, 6, 1, stationlog.Stored, 13},
		{"a page down to a row Core holds", 2, 12, 3, 4, stationlog.Stored, 15},
		{"an era Core holds open, one row gone", 1, 7, 1, 2, stationlog.Stored, 8},
		{"the row after it", 2, 16, 0, 1, stationlog.Stored, 16},
	} {
		p := wirePage(t, c.era, c.first, c.n)
		p.Gone = c.gone
		res := apply(t, db, station, p)
		if res.Outcome != c.out || res.Era != c.era || res.Applied != c.applied {
			t.Errorf("%s: %+v, want %s at era %d row %d", c.what, res, c.out, c.era, c.applied)
		}
		stored[c.era] += len(res.Stored)
	}
	lost := []string{"1|6|1", "2|4|5", "2|11|2"}
	if got := rows(t, db, `SELECT era || '|' || id || '|' || rows FROM station_log_exceptions WHERE station_uid = $1
		ORDER BY era, id`, station); !slices.Equal(got, lost) {
		t.Errorf("the rows set aside are %q, want each lost range once, with its rows: %q", got, lost)
	}
	if got := rows(t, db, `SELECT era || '|' || count(*) FROM station_log WHERE station_uid = $1 GROUP BY era ORDER BY era`,
		station); fmt.Sprint(got) != "[1|2 2|6]" || stored[1] != 2 || stored[2] != 6 {
		t.Errorf("Core holds rows %q and says it stored %v, want era 1's 7-8 and era 2's 9-10 and 13-16", got, stored)
	}

	// The page before the hole fails, so what follows it is counted from rows Core
	// does not have.
	before := wirePage(t, 2, 17, 2)
	if _, err := db.ApplyLogPage(stationlog.DecodePage(station, before), func(*sql.Tx) error {
		return errors.New("the database went away")
	}); err == nil {
		t.Fatal("fixture: the page before the hole did not fail")
	}
	after := wirePage(t, 2, 25, 1)
	after.Gone = 6
	if res := apply(t, db, station, after); res.Outcome != stationlog.Refused || res.Applied != 16 {
		t.Errorf("the page after one that failed: %+v, want it refused at row 16", res)
	}
}

// TestApplyPage_AFailedPageWritesNothing: a page whose transaction fails after
// its rows are written (the fault runs last, before the commit; it reads its
// own rows, so the inserts did run) stores no row, sets none aside and moves
// no applied row; sent again without the fault, it is stored whole.
func TestApplyPage_AFailedPageWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-fail.line"
	p := wirePage(t, 0, 1, 3)
	p.Rows = append(p.Rows, json.RawMessage(`{"id":4,"kind":"","body":{}}`))
	seen := -1
	fault := func(tx *sql.Tx) error {
		testutil.MustNoErr(t, tx.QueryRow(`SELECT (SELECT count(*) FROM station_log WHERE station_uid = $1) +
			(SELECT count(*) FROM station_log_exceptions WHERE station_uid = $1)`, station).Scan(&seen), "count")
		return errors.New("the database went away")
	}
	_, err := db.ApplyLogPage(stationlog.DecodePage(station, p), fault)
	if err == nil || !strings.Contains(err.Error(), "the database went away") {
		t.Fatalf("the failed page returned %v, want the fault", err)
	}
	if seen != 4 {
		t.Fatalf("inside the failed page the rows written were %d, want 4: the fault did not run after the writes", seen)
	}
	if got, aside, a := logged(t, db, station), setAside(t, db, station), appliedRow(t, db, station); len(got) != 0 ||
		len(aside) != 0 || a != "none" {
		t.Errorf("after the failed page: rows %q, set aside %q, applied row %s; want none of each", got, aside, a)
	}
	if res := apply(t, db, station, p); res.Outcome != stationlog.Stored || res.Applied != 4 {
		t.Errorf("the page sent again: %+v, want stored to row 4", res)
	}
}

// TestApplyPage_ABadRowIsSetAsideAndTheRestApplies: a page of seven rows (era
// 0, 1-7) with five bad ones: a row that is not a log row (2), one naming the
// wrong id (3), a start row with no mark (4), a body that is not an object
// (5), and a body Postgres refuses as jsonb (a NUL escape, 6, the row-by-row
// path). Rows 1 and 7 are stored, the five are set aside with the bytes
// received and their reason, and the applied row is 7.
func TestApplyPage_ABadRowIsSetAsideAndTheRestApplies(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-bad.line"
	p := protocol.LogPage{Era: 0, First: 1, Rows: []json.RawMessage{
		rowJSON(t, protocol.LogRow{ID: 1, Kind: "reading", Body: json.RawMessage(`{"delta":1}`)}),
		json.RawMessage(`{"id":"two","kind":"reading","body":{}}`),
		rowJSON(t, protocol.LogRow{ID: 9, Kind: "reading", Body: json.RawMessage(`{"delta":1}`)}),
		rowJSON(t, protocol.LogRow{ID: 4, Kind: protocol.LogKindStart, Body: json.RawMessage(`{"mark":""}`)}),
		rowJSON(t, protocol.LogRow{ID: 5, Kind: "draw", Body: json.RawMessage(`[1,2]`)}),
		rowJSON(t, protocol.LogRow{ID: 6, Kind: "draw", Body: json.RawMessage(`{"part":"A\u0000"}`)}),
		rowJSON(t, protocol.LogRow{ID: 7, Kind: protocol.LogKindStart, Body: json.RawMessage(`{"mark":"m-7"}`)}),
	}}
	if res := apply(t, db, station, p); res.Outcome != stationlog.Stored || res.Applied != 7 || len(res.Aside) != 5 {
		t.Fatalf("the page: %+v, want stored to row 7 with five set aside", res)
	}
	if got, want := logged(t, db, station), []string{`0|1|reading|{"delta": 1}`, `0|7|start|{"mark": "m-7"}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("the rows stored = %q, want %q", got, want)
	}
	got := setAside(t, db, station)
	want := []string{
		`0|2||the row is not a log row: json: cannot unmarshal string into Go struct field LogRow.id of type int64|{"id":"two","kind":"reading","body":{}}`,
		`0|3|reading|its id is 9, its place in the page is 3|{"id":9,"kind":"reading","body":{"delta":1}}`,
		`0|4|start|a start row with no mark|{"id":4,"kind":"start","body":{"mark":""}}`,
		`0|5|draw|the body is not a JSON object|{"id":5,"kind":"draw","body":[1,2]}`,
	}
	if len(got) != 5 || !reflect.DeepEqual(got[:4], want) || !strings.HasPrefix(got[4], `0|6|draw|Postgres refused the body: `) ||
		!strings.Contains(got[4], `{"id":6,"kind":"draw","body":{"part":"A\u0000"}}`) {
		t.Errorf("the rows set aside =\n%s\nwant\n%s\nand row 6 refused by Postgres", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if res := apply(t, db, station, p); res.Outcome != stationlog.Repeat {
		t.Errorf("the page again: %+v, want a repeat", res)
	}
	if again := setAside(t, db, station); !reflect.DeepEqual(again, got) {
		t.Errorf("the page again changed the rows set aside to %q", again)
	}
}

// TestApplyPage_AHistoryPageIsAppliedByKey: a station at era 1 with rows 1-5
// applied takes pages in the two history eras (protocol.LogEraReadingsHistory,
// LogEraDrawsHistory) by key. Readings 3-5 carry the numbers of live rows
// already held, and draws 3-4 the numbers of those readings: each is its own
// row, none moves the applied row. The same page again is a no-op, and pages
// far above and below the applied row (100-101, 1) are stored, since
// applied-plus-one does not apply. A row the page cannot read is set aside in
// its history era. A page in era -3, no history era, is refused, and the next
// live page (6-7) applies at applied plus one as before.
func TestApplyPage_AHistoryPageIsAppliedByKey(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-history.line"
	readings, draws := protocol.LogEraReadingsHistory, protocol.LogEraDrawsHistory
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 1")
	apply(t, db, station, wirePage(t, 1, 1, 5))
	bad := wirePage(t, readings, 100, 2)
	bad.Rows = append(bad.Rows, json.RawMessage(`{"id":102,"kind":"","body":{}}`))
	for _, p := range []protocol.LogPage{wirePage(t, readings, 3, 3), wirePage(t, draws, 3, 2), wirePage(t, readings, 3, 3),
		bad, wirePage(t, readings, 1, 1)} {
		res := apply(t, db, station, p)
		if res.Outcome != stationlog.History || res.Era != 1 || res.Applied != 5 {
			t.Errorf("era %d rows %d-%d: %+v, want applied by key with the station at era 1 row 5", p.Era, p.First,
				p.First+int64(len(p.Rows))-1, res)
		}
	}
	want := []string{
		`-2|3|reading|{"n": 3, "delta": 1}`, `-2|4|reading|{"n": 4, "delta": 1}`,
		`-1|1|reading|{"n": 1, "delta": 1}`, `-1|3|reading|{"n": 3, "delta": 1}`, `-1|4|reading|{"n": 4, "delta": 1}`,
		`-1|5|reading|{"n": 5, "delta": 1}`, `-1|100|reading|{"n": 100, "delta": 1}`, `-1|101|reading|{"n": 101, "delta": 1}`,
	}
	for id := int64(1); id <= 5; id++ {
		want = append(want, fmt.Sprintf(`1|%d|reading|{"n": %d, "delta": 1}`, id, id))
	}
	if got := logged(t, db, station); !reflect.DeepEqual(got, want) {
		t.Errorf("the rows held =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := setAside(t, db, station); len(got) != 1 || !strings.HasPrefix(got[0], "-1|102||the row names no kind") {
		t.Errorf("the rows set aside = %q, want row 102 in era -1", got)
	}
	if res := apply(t, db, station, wirePage(t, -3, 1, 1)); res.Outcome != stationlog.Refused {
		t.Errorf("a page in era -3: %+v, want refused", res)
	}
	if res := apply(t, db, station, wirePage(t, 1, 6, 2)); res.Outcome != stationlog.Stored || res.Applied != 7 {
		t.Errorf("the next live page: %+v, want stored to row 7", res)
	}
	if got := appliedRow(t, db, station); got != "1|7" {
		t.Errorf("the applied row is %s, want 1|7", got)
	}
}

// TestStationLog_PurgeKeepsTheLastDays: rows stored and set aside 91 days ago,
// and acts whose row came then or, never come, were listed then, go in a 90-day
// purge; those from 89 days ago stay.
func TestStationLog_PurgeKeepsTheLastDays(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-purge.line"
	p := wirePage(t, 0, 1, 3)
	p.Rows = append(p.Rows, json.RawMessage(`{"id":4,"kind":"","body":{}}`), json.RawMessage(`{"id":5,"kind":"","body":{}}`))
	apply(t, db, station, p)
	now := time.Now().UTC()
	for id, days := range map[int64]int{1: 91, 2: 89, 4: 91, 5: 89} {
		_, err := db.Exec(`UPDATE station_log SET applied_at = $3 WHERE station_uid = $1 AND id = $2`, station, id, now.AddDate(0, 0, -days))
		testutil.MustNoErr(t, err, "age a row")
		_, err = db.Exec(`UPDATE station_log_exceptions SET set_aside_at = $3 WHERE station_uid = $1 AND id = $2`, station, id,
			now.AddDate(0, 0, -days))
		testutil.MustNoErr(t, err, "age a set-aside row")
	}
	_, err := db.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, listed_at, stored_at) VALUES
		($1, 'a-1', 'bin.load', 0, 1, $2, $3), ($1, 'a-2', 'bin.load', 0, 2, $3, $2), ($1, 'a-6', 'bin.load', 0, 6, $3, NULL)`,
		station, now.AddDate(0, 0, -89), now.AddDate(0, 0, -91))
	testutil.MustNoErr(t, err, "the acts")
	purged, err := db.PurgeOldStationLog(90, now)
	testutil.MustNoErr(t, err, "the purge")
	ids := rows(t, db, `SELECT id::text FROM station_log WHERE station_uid = $1
		UNION ALL SELECT 'x' || id FROM station_log_exceptions WHERE station_uid = $1
		UNION ALL SELECT act FROM station_acts WHERE station_uid = $1 ORDER BY 1`, station)
	if want := []string{"2", "3", "a-2", "x5"}; purged != 4 || !reflect.DeepEqual(ids, want) {
		t.Errorf("the purge removed %d and left %q, want 4 removed and %q left", purged, ids, want)
	}
}

// TestStationLog_VerdictPurgeKeepsTheLastDays: the 90-day purge of Core's
// verdicts and corrections. A verdict decided 91 days ago goes (row 1); one
// from 89 days ago stays (row 2). A correction made 91 days ago goes; one from
// 89 days ago stays.
func TestStationLog_VerdictPurgeKeepsTheLastDays(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-purge-verdicts.line"
	now := time.Now().UTC()
	for id, days := range map[int64]int{1: 91, 2: 89} {
		_, err := db.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, verdict, decided_at)
			VALUES ($1, 1, $2, 'draw', 'stands', $3)`, station, id, now.AddDate(0, 0, -days))
		testutil.MustNoErr(t, err, "a verdict")
	}
	for i, days := range []int{91, 89} {
		_, err := db.Exec(`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, as_of_era, as_of, cause,
			state, made_at) VALUES ($1, 1, 'SYN-SEAT', 'seat', 9, 1, $2, 'a test', 'held', $3)`, station, i+1, now.AddDate(0, 0, -days))
		testutil.MustNoErr(t, err, "a correction")
	}
	purged, err := db.PurgeOldLogVerdicts(90, now)
	testutil.MustNoErr(t, err, "the verdicts' purge")
	got := rows(t, db, `SELECT 'v' || id FROM station_log_verdicts WHERE station_uid = $1
		UNION ALL SELECT 'c' || as_of FROM station_log_corrections WHERE station_uid = $1 ORDER BY 1`, station)
	if want := []string{"c2", "v2"}; purged != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("the purge removed %d and left %q, want 2 removed (verdict 1, correction 1) and %q left", purged, got, want)
	}
}

// TestApplyPage_AnEraCoreHoldsOpenTakesPagesAtItsAppliedRow: a station at era
// 3 (row 2) that Core holds era 1 open for (row 5; station_log_eras, closed
// before none) and era 2 closed (before 4, row 6): era 1's rows 6-8 are stored
// there and move its applied row to 8, not the station's; the same page again
// is a repeat, and a page past row 9 is refused. Era 2's next row is refused
// (closed: its rows from 4 on go in the next era), its rows 5-6 again a
// repeat; an era Core holds no record of (4) is refused at the station's era
// and row. The station's own era takes its next page as before.
func TestApplyPage_AnEraCoreHoldsOpenTakesPagesAtItsAppliedRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "edge-open.line"
	for _, q := range []string{
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 3, 2)`,
		`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, NULL, 5), ($1, 2, 4, 6)`,
	} {
		_, err := db.Exec(q, station)
		testutil.MustNoErr(t, err, q)
	}
	held := func() string {
		return strings.Join(rows(t, db, `SELECT era || '|' || COALESCE(closed_before::text, 'open') || '|' || applied_id
			FROM station_log_eras WHERE station_uid = $1 ORDER BY era`, station), " ")
	}
	for _, c := range []struct {
		page          protocol.LogPage
		out           stationlog.Outcome
		era, applied  int64
		eras, station string
	}{
		{wirePage(t, 1, 6, 3), stationlog.Stored, 1, 8, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 1, 6, 3), stationlog.Repeat, 1, 8, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 1, 10, 1), stationlog.Refused, 1, 8, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 2, 7, 1), stationlog.Refused, 2, 6, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 2, 5, 2), stationlog.Repeat, 2, 6, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 4, 1, 1), stationlog.Refused, 3, 2, "1|open|8 2|4|6", "3|2"},
		{wirePage(t, 3, 3, 2), stationlog.Stored, 3, 4, "1|open|8 2|4|6", "3|4"},
	} {
		what := fmt.Sprintf("era %d rows %d-%d", c.page.Era, c.page.First, c.page.First+int64(len(c.page.Rows))-1)
		res := apply(t, db, station, c.page)
		if res.Outcome != c.out || res.Era != c.era || res.Applied != c.applied {
			t.Errorf("%s: %+v, want %s at era %d row %d", what, res, c.out, c.era, c.applied)
		}
		if got := held(); got != c.eras {
			t.Errorf("after %s the eras Core left are %q, want %q", what, got, c.eras)
		}
		if got := appliedRow(t, db, station); got != c.station {
			t.Errorf("after %s the station is at %s, want %s", what, got, c.station)
		}
	}
	if got := rows(t, db, `SELECT era || '|' || id FROM station_log WHERE station_uid = $1 ORDER BY era, id`, station); !reflect.DeepEqual(got,
		[]string{"1|6", "1|7", "1|8", "3|3", "3|4"}) {
		t.Errorf("the rows stored are %q, want era 1's 6-8 and era 3's 3-4", got)
	}
}

// TestStationLog_AClosedErasRowsCountAndAFirstCountSinceTheCloseDoesNot: of
// a station's rows in Core's copy, stored and set aside, a reader through
// stationlog.CountsSQL reads every row of its own era (3), of an era Core
// holds open (2), of a history era, and of an era Core closed (1, before 4),
// on both sides of the close, but a row marked a first count since a close
// (era 2's row 2). A reader through stationlog.BelowCloseSQL reads the closed
// era below its close only, and the marked row; another station's close (era
// 1, before 2) moves nothing here.
func TestStationLog_AClosedErasRowsCountAndAFirstCountSinceTheCloseDoesNot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station, other = "edge-counts.line", "edge-counts-other.line"
	for _, q := range []struct {
		sql     string
		station string
	}{
		{`INSERT INTO station_log (station_uid, era, id, kind, body)
			SELECT $1, e.era, e.id, 'reading', '{}' FROM (VALUES (-1, 1), (-1, 5), (1, 1), (1, 2), (1, 3), (1, 4), (1, 6),
				(2, 1), (2, 2), (3, 1)) AS e(era, id)`, station},
		{`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason)
			SELECT $1, e.era, e.id, '', '\x00', 'bad' FROM (VALUES (1, 3), (1, 5), (2, 3)) AS e(era, id)`, station},
		{`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, 4, 6), ($1, 2, NULL, 3)`, station},
		{`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 3, 1)`, station},
		{`INSERT INTO station_log_first_since_close (station_uid, era, id) VALUES ($1, 2, 2)`, station},
		{`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, 1, 1, 'reading', '{}'), ($1, 1, 3, 'reading', '{}')`, other},
		{`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, 2, 3)`, other},
	} {
		_, err := db.Exec(q.sql, q.station)
		testutil.MustNoErr(t, err, q.sql)
	}
	read := func(table, predicate string) []string {
		return rows(t, db, `SELECT l.station_uid || '|' || l.era || '|' || l.id FROM `+table+` l
			WHERE `+predicate+` ORDER BY l.station_uid COLLATE "C" DESC, l.era, l.id`)
	}
	if got, want := read("station_log", stationlog.CountsSQL("l")), []string{
		"edge-counts.line|-1|1", "edge-counts.line|-1|5", "edge-counts.line|1|1", "edge-counts.line|1|2",
		"edge-counts.line|1|3", "edge-counts.line|1|4", "edge-counts.line|1|6", "edge-counts.line|2|1",
		"edge-counts.line|3|1", "edge-counts-other.line|1|1", "edge-counts-other.line|1|3",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("the stored rows that count are %q, want %q: every row but the first count since the close", got, want)
	}
	if got, want := read("station_log_exceptions", stationlog.CountsSQL("l")), []string{"edge-counts.line|1|3",
		"edge-counts.line|1|5", "edge-counts.line|2|3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the set-aside rows that count are %q, want %q: every one", got, want)
	}
	if got, want := read("station_log", stationlog.BelowCloseSQL("l")), []string{
		"edge-counts.line|-1|1", "edge-counts.line|-1|5", "edge-counts.line|1|1", "edge-counts.line|1|2",
		"edge-counts.line|1|3", "edge-counts.line|2|1", "edge-counts.line|2|2", "edge-counts.line|3|1",
		"edge-counts-other.line|1|1",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("the stored rows below a close are %q, want %q: below each era's close", got, want)
	}
	if got, want := read("station_log_exceptions", stationlog.BelowCloseSQL("l")), []string{"edge-counts.line|1|3",
		"edge-counts.line|2|3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the set-aside rows below a close are %q, want %q: below each era's close", got, want)
	}
}

// TestStationLog_AReadingsHistoryRowCountsOnlyBeforeTheLogStart (D16): a
// readings-history row (era -1) counts through stationlog.CountsSQL only when
// its at is before its station's log start, the at of the first start row of
// the lowest live era Core holds (era 1's first, T0; not its restart, nor era
// 2's), one at T0 not; a row with no at counts, as a set-aside row does. A
// station whose start row Core does not hold counts every one, and a draws-
// history row counts whatever its at.
func TestStationLog_AReadingsHistoryRowCountsOnlyBeforeTheLogStart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station, other = "edge-start.line", "edge-start-other.line"
	t0 := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return t0.Add(d).Format(protocol.LogTimeLayout) }
	put := func(st string, era, id int64, kind, body string) {
		_, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			st, era, id, kind, body)
		testutil.MustNoErr(t, err, "a row")
	}
	put(station, 2, 1, protocol.LogKindStart, `{"mark":"e2","at":"`+at(time.Hour)+`"}`)
	put(station, 1, 1, protocol.LogKindStart, `{"mark":"e1","at":"`+at(0)+`"}`)
	put(station, 1, 5, protocol.LogKindStart, `{"mark":"e1b","at":"`+at(30*time.Minute)+`"}`)
	for id, d := range []time.Duration{-time.Second, 0, time.Nanosecond, 10 * time.Minute} {
		for _, st := range []string{station, other} {
			put(st, protocol.LogEraReadingsHistory, int64(id+1), protocol.LogKindReading, `{"delta":1,"at":"`+at(d)+`"}`)
		}
	}
	put(station, protocol.LogEraReadingsHistory, 9, protocol.LogKindReading, `{"delta":1}`)
	put(station, protocol.LogEraDrawsHistory, 1, protocol.LogKindDraw, `{"at":"`+at(time.Minute)+`"}`)
	_, err := db.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason) VALUES ($1, -1, 10, '', '\x00', 'bad')`,
		station)
	testutil.MustNoErr(t, err, "a set-aside history row")
	counted := func(table string) []string {
		return rows(t, db, `SELECT l.station_uid || '|' || l.era || '|' || l.id FROM `+table+` l
			WHERE l.era < 0 AND `+stationlog.CountsSQL("l")+` ORDER BY l.station_uid COLLATE "C" DESC, l.era, l.id`)
	}
	if got, want := counted("station_log"), []string{
		"edge-start.line|-2|1", "edge-start.line|-1|1", "edge-start.line|-1|9",
		"edge-start-other.line|-1|1", "edge-start-other.line|-1|2", "edge-start-other.line|-1|3", "edge-start-other.line|-1|4",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("the history rows that count are %q, want %q: era -1 before the log start, and all with no start held", got, want)
	}
	if got, want := counted("station_log_exceptions"), []string{"edge-start.line|-1|10"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the set-aside history rows that count are %q, want %q", got, want)
	}
}

// judgedWorld is a station's seat node with carts of one part, and the
// placements at the node a test writes (place), for the page apply to judge
// the draws of its pages against.
type judgedWorld struct {
	t       *testing.T
	db      *store.DB
	station string
	node    string
	nodeID  int64
}

// newJudgedWorld is station's seat node, named node, at era 1 applied to row 0.
func newJudgedWorld(t *testing.T, db *store.DB, station, node string) *judgedWorld {
	t.Helper()
	w := &judgedWorld{t: t, db: db, station: station, node: node}
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node).Scan(&w.nodeID), "the node")
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 1")
	return w
}

// cart is a new cart of part.
func (w *judgedWorld) cart(part string) int64 {
	w.t.Helper()
	bt := testdb.SetupStandardData(w.t, w.db).BinType.ID
	var id int64
	testutil.MustNoErr(w.t, w.db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code) VALUES ($1, $2) RETURNING id`,
		bt, part).Scan(&id), "a cart")
	return id
}

// arrive and lift write a placement at the node, stamped seq, its side naming
// the station with era 1 and Core's applied row as the move read it.
func (w *judgedWorld) arrive(seq, cart, applied int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'arrival', $3, $4, 1, $5)`, seq, cart, w.nodeID, w.station, applied)
	testutil.MustNoErr(w.t, err, "an arrival")
}

func (w *judgedWorld) lift(seq, cart, applied int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era, from_applied)
		VALUES ($1, $2, 'lift', $3, $4, 1, $5)`, seq, cart, w.nodeID, w.station, applied)
	testutil.MustNoErr(w.t, err, "a lift")
}

// consumeDraw is a draw row's body at seat 11 of the node: one part of
// PART-A as the rule decides it for the seat's cart (0 for none), told stamp
// told.
func (w *judgedWorld) consumeDraw(cart, told int64) json.RawMessage {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: cart != 0, CartPart: "PART-A", CartPartRecorded: cart != 0, Count: 10}
	b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told})
	testutil.MustNoErr(w.t, err, "a draw")
	return b
}

// told is a cart word's row body at the node.
func (w *judgedWorld) told(word string, stamp, cart int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"word":%q,"node":%q,"stamp":%d,"cart":%d}`, word, w.node, stamp, cart))
}

// page is a wire page of era 1 from row first, one row per kind and body.
func (w *judgedWorld) page(first int64, rows ...any) protocol.LogPage {
	w.t.Helper()
	p := protocol.LogPage{Era: 1, First: first}
	for i := 0; i < len(rows); i += 2 {
		p.Rows = append(p.Rows, rowJSON(w.t, protocol.LogRow{ID: first + int64(i/2), Kind: rows[i].(string),
			Body: rows[i+1].(json.RawMessage)}))
	}
	return p
}

// verdicts is the station's verdicts, "id|kind|row|verdict|cart|parts|rule
// agrees|reason", in key order; a NULL is "-".
func (w *judgedWorld) verdicts() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT id || '|' || kind || '|' || COALESCE(m6_row::text, '-') || '|' || verdict || '|' ||
		COALESCE(cart::text, '-') || '|' || parts || '|' || COALESCE(rule_agrees::text, '-') || '|' || reason
		FROM station_log_verdicts WHERE station_uid = $1 ORDER BY era, id`, w.station)
}

// TestApplyPage_EachDrawIsJudgedOnceAcrossReplays: cart A lands at stamp 101
// and is lifted at 102 with Core applied to row 2; cart B lands at 103 with
// Core applied to row 4. Page 1-3: a told row, then two draws charging A at
// told 101: row 2 stands (the lift is after it), row 3 waits on A's lift.
// Page 4-5: A's pickup word, which settles row 3 standing on A, then a "no
// cart" draw at told 102 that B's unordered arrival takes (row 5), with the
// count rule run again agreeing. Every page sent again, in any order, is a
// repeat: the same verdicts, each row once.
func TestApplyPage_EachDrawIsJudgedOnceAcrossReplays(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-judged.line", "JUDGED-SEAT")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	w.arrive(101, a, 0)
	w.lift(102, a, 2)
	w.arrive(103, b, 4)
	first := w.page(1, "told", w.told("landing", 101, a), "draw", w.consumeDraw(a, 101), "draw", w.consumeDraw(a, 101))
	second := w.page(4, "told", w.told("pickup", 102, a), "draw", w.consumeDraw(0, 102))
	if res := apply(t, db, w.station, first); res.Outcome != stationlog.Stored {
		t.Fatalf("page 1-3: %+v, want stored", res)
	}
	wantWaiting := []string{fmt.Sprintf("2|draw|3|stands|%d|-1|-|", a), fmt.Sprintf("3|draw|7|waits|%d|-1|true|", a)}
	if got := w.verdicts(); !reflect.DeepEqual(got, wantWaiting) {
		t.Fatalf("after page 1-3 the verdicts are %q, want %q", got, wantWaiting)
	}
	if res := apply(t, db, w.station, second); res.Outcome != stationlog.Stored {
		t.Fatalf("page 4-5: %+v, want stored", res)
	}
	want := []string{fmt.Sprintf("2|draw|3|stands|%d|-1|-|", a),
		fmt.Sprintf("3|draw|7|stands|%d|-1|true|its cart's own lift word followed", a),
		fmt.Sprintf("5|draw|5|charged_to|%d|-1|true|", b)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after page 4-5 the verdicts are %q, want %q", got, want)
	}
	for _, p := range []protocol.LogPage{second, first, w.page(1, "told", w.told("landing", 101, a))} {
		if res := apply(t, db, w.station, p); res.Outcome != stationlog.Repeat {
			t.Errorf("page %d again: %+v, want a repeat", p.First, res)
		}
	}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Errorf("after the repeats the verdicts are %q, want %q", got, want)
	}
}

// TestApplyPage_APageReadsItsOwnRowsNotItsStations: a page, the ticks read for
// it, a heartbeat's starts and /inventory's read of the seats that disagree
// should cost the same however long a station has run. Each here has a past of
// 3000 judged strokes, 3000 placements at its seat, 3000 elsewhere since and
// 3000 counts, and a read should take under a tenth of that from any table, and
// under 30 pages of any index of its log or verdicts, as Postgres counts them:
// its rows leave out the index entries a scan passes over. Asked of plans made
// for the page's values and for any, with no statistics, with statistics the
// station is not in, and with fresh ones: a plant's session picks among them.
// One station's cutover row is its latest row, the others' their first.
func TestApplyPage_APageReadsItsOwnRowsNotItsStations(t *testing.T) {
	t.Parallel()
	const past = 3000
	db := testdb.Open(t)
	db.SetMaxOpenConns(1) // the plan mode is the session's
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		testutil.MustNoErr(t, err, q)
	}
	for _, table := range []string{"station_log", "station_log_verdicts", "bin_placements", "bin_declarations"} {
		exec(`ALTER TABLE ` + table + ` SET (autovacuum_enabled = off)`)
	}
	stamp := int64(0)
	for _, c := range []struct {
		stats, name string
		cutover     int64
	}{{"no statistics", "NONE", 2*past + 3}, {"statistics without the station", "UNKNOWN", 1}, {"fresh statistics", "FRESH", 1}} {
		w := newJudgedWorld(t, db, "edge-past-"+c.name+".line", "PAST-"+c.name)
		// quiet is a node whose one arrival, at stamp+2, lies below the past, and
		// whose name sorts before the past's.
		quiet := &judgedWorld{t: t, db: db, station: w.station, node: "AT-REST-" + c.name}
		var elsewhere int64
		for name, id := range map[string]*int64{quiet.node: &quiet.nodeID, "ELSEWHERE-" + c.name: &elsewhere} {
			testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, name).Scan(id), name)
		}
		quietTold, q, old := stamp+1, w.cart("PART-A"), w.cart("PART-A")
		quiet.arrive(quietTold+1, q, 0)
		quiet.declare(q, 50, audit.OpSetForProduction, 0)
		exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, 1, $2, 'cutover', '{"carried":[]}'),
			($1, 1, 2, 'start', '{"mark":"m-1","at":"2026-12-01T06:00:00.000000000Z"}')`, w.station, c.cutover)
		exec(`INSERT INTO station_log (station_uid, era, id, kind, body)
			SELECT $1, 1, 2 * k + d, CASE d WHEN 1 THEN 'reading' ELSE 'draw' END, CASE d
			       WHEN 1 THEN jsonb_build_object('point', k % 10, 'delta', 1, 'at', '2026-12-01T07:00:00.000000000Z')
			       ELSE jsonb_build_object('seat', 1, 'node', 'ELSEWHERE', 'cart', 0) END
			  FROM generate_series(1, $2::int) k, generate_series(1, 2) d`, w.station, past)
		exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict)
			SELECT $1, 1, 2 * k + 2, 'draw', 1, 'ELSEWHERE', 3, 'stands' FROM generate_series(1, $2::int) k`, w.station, past)
		exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
			SELECT $1::bigint + k, $2, 'arrival', CASE WHEN k <= $4::int THEN $5::bigint ELSE $6::bigint END, $3, 1, 0
			  FROM generate_series(1, 2 * $4::int) k`, stamp+10, old, w.station, past, w.nodeID, elsewhere)
		exec(`INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, stamp)
			SELECT $2, 50, 'cycle_count', $1, 1, k, 0 FROM generate_series(1, $3::int) k`, w.station, old, past)
		exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id, next_era) VALUES ($1, 0, 1, 0, 1)`, w.station)
		exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ($1, 0)`, w.station)
		next := int64(2*past + 4)
		exec(`UPDATE station_log_applied SET applied_id = $2 WHERE station_uid = $1`, w.station, next-1)
		if c.name == "FRESH" {
			exec(`ANALYZE`)
		}
		stamp += 2*past + 100

		var mode string
		// counted is every row and index page Postgres has read of the log's
		// tables, by what it is of.
		counted := func() map[string]int {
			t.Helper()
			exec(`SELECT pg_stat_force_next_flush()`)
			rs, err := db.Query(`SELECT 'rows of ' || relname, COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)
				  FROM pg_stat_user_tables
				 WHERE relname IN ('station_log_verdicts', 'station_log', 'bin_placements', 'bin_declarations')
				UNION ALL SELECT 'pages of ' || indexrelid::regclass, pg_stat_get_blocks_fetched(indexrelid)
				  FROM pg_index WHERE indrelid IN ('station_log_verdicts'::regclass, 'station_log'::regclass)`)
			testutil.MustNoErr(t, err, "the reads counted")
			defer rs.Close()
			out := map[string]int{}
			for rs.Next() {
				var of string
				var n int
				testutil.MustNoErr(t, rs.Scan(&of, &n), "the reads counted")
				out[of] = n
			}
			testutil.MustNoErr(t, rs.Err(), "the reads counted")
			return out
		}
		weigh := func(what string, read func()) {
			t.Helper()
			before := counted()
			read()
			for of, n := range counted() {
				limit := past / 10
				if strings.HasPrefix(of, "pages") {
					limit = past / 100
				}
				if n -= before[of]; n >= limit {
					t.Errorf("%s, %s: %s read %d %s; read them by the page's keys", c.stats, mode, what, n, of)
				}
			}
		}
		send := func(what string, rows ...any) {
			t.Helper()
			page := stationlog.DecodePage(w.station, w.page(next, rows...))
			next += int64(len(rows) / 2)
			weigh(what, func() {
				res, err := db.ApplyLogPage(page, nil)
				testutil.MustNoErr(t, err, what)
				if res.Outcome != stationlog.Stored {
					t.Fatalf("%s: %+v, want stored", what, res)
				}
			})
		}
		now := func() string { return time.Now().UTC().Format(protocol.LogTimeLayout) }
		readingOf := func(point int, more string) json.RawMessage {
			return json.RawMessage(fmt.Sprintf(`{"point":%d,"process":1,"style":1,"value":1,"delta":1,"at":%q%s}`, point, now(), more))
		}
		reading := func(more string) json.RawMessage { return readingOf(3, more) }
		a := w.cart("PART-A")
		w.declare(a, 500, audit.OpSetForProduction, 0)
		arrive := func() {
			stamp++
			w.arrive(stamp, a, next-1)
			send("a landing", "told", w.told("landing", stamp, a))
		}
		modes := []string{"force_custom_plan", "force_generic_plan"}
		for i := range modes {
			mode = modes[i]
			exec(`SET plan_cache_mode = ` + mode)
			send("a new counter's first reading", "reading", readingOf(90+i, `,"catch_up":"start"`))
		}
		for _, mode = range modes {
			exec(`SET plan_cache_mode = ` + mode)
			arrive()
			send("a draw", "reading", reading(""), "draw", w.consumeDraw(a, stamp))
			weigh("the ticks a page stored", func() {
				if ticks, err := db.StoredLogTicks(w.station, 1, []int64{next - 2, next - 1}); err != nil || len(ticks) != 1 {
					t.Errorf("the ticks of a page of one reading are %v (%v), want one", ticks, err)
				}
			})
			weigh("a heartbeat's starts", func() {
				ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: next - 1,
					Starts: []protocol.LogStart{{ID: 2, Mark: "m-1"}}})
				if err != nil || ans.Closed || ans.Applied != next-1 {
					t.Errorf("the heartbeat is answered %+v (%v), want its era open at row %d", ans, err, next-1)
				}
			})
			send("a draw at a node quiet for long", "reading", reading(""), "draw", quiet.consumeDraw(0, quietTold))
			send("a catch-up", "reading", reading(""),
				"draw", w.splitDraw(protocol.ClaimRoleConsume, a, stamp, 1, 500, stamp, a, 500))
			send("a first reading after a start", "start", json.RawMessage(fmt.Sprintf(`{"mark":"m-2","at":%q}`, now())),
				"reading", reading(`,"catch_up":"start"`))
			send("the end of an unheard stretch", "core_heard",
				json.RawMessage(fmt.Sprintf(`{"at":%[1]q,"last_ack":%[1]q}`, now())))
			exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_claimed_by_several)
				VALUES ($1, $2, 'lift', $3, true)`, stamp+1, a, w.nodeID)
			send("a draw that waits on a lift naming no station", "reading", reading(""), "draw", w.consumeDraw(a, stamp))
			stamp++
			send("a pickup", "told", w.told("pickup", stamp, a))
			exec(`DELETE FROM station_log_corrections WHERE node = $1`, quiet.node)
			exec(`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, seat_cart, as_of_era, as_of, cause, state)
				VALUES ($1, 11, $2, 'seat', $3, $4, 1, 3, '', 'held')`, w.station, quiet.node, q, old)
			weigh("the read of the seats that disagree", func() {
				if open, err := stationlog.OpenSeatDisagreements(db.DB); err != nil || len(open) == 0 {
					t.Errorf("the seats that disagree are %v (%v), want the quiet seat among them", open, err)
				}
			})
			send("a draw at a seat that disagreed long ago", "reading", reading(""), "draw", quiet.consumeDraw(old, quietTold+1))
			if got, want := quiet.seatRows(), []string{fmt.Sprintf("%d>%d@1|%d", old, q, next-1)}; !reflect.DeepEqual(got, want) {
				t.Errorf("a draw at a seat that disagreed long ago: its corrections are %q, want the one there was, moved to it: %q", got, want)
			}
		}
	}
}

// TestCount_AWaitSettledInThePageThatStoredItCountsOnce: cart A lands at 101
// and is lifted at 102 with Core applied to row 0, so both draws told 101 wait
// on A's lift; A's pickup word comes in the same page and settles them
// standing. A wait the page both stored and settled is named twice to the
// count (the rows stored, the waits stood), and each draw still takes its one
// part off A once.
func TestCount_AWaitSettledInThePageThatStoredItCountsOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-samepage.line", "SAMEPAGE-SEAT")
	a := w.cart("PART-A")
	w.arrive(101, a, 0)
	w.lift(102, a, 0)
	res := apply(t, db, w.station, w.page(1, "told", w.told("landing", 101, a), "draw", w.consumeDraw(a, 101),
		"draw", w.consumeDraw(a, 101), "told", w.told("pickup", 102, a)))
	if res.Outcome != stationlog.Stored {
		t.Fatalf("page 1-4: %+v, want stored", res)
	}
	stood := []string{fmt.Sprintf("2|draw|7|stands|%d|-1|true|its cart's own lift word followed", a),
		fmt.Sprintf("3|draw|7|stands|%d|-1|true|its cart's own lift word followed", a)}
	if got := w.verdicts(); !reflect.DeepEqual(got, stood) {
		t.Fatalf("the verdicts are %q, want %q: both draws should wait on A's lift and stand on its pickup word", got, stood)
	}
	if got := w.count(a); got != -2 {
		t.Errorf("A's count is %d after two one-part draws from 0, want -2: countDraws must read each verdict once, "+
			"however many of its keys name it", got)
	}
	if got, want := w.coreCounts(), []string{"2|-1", "3|-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Core's counts on the verdicts are %q, want %q", got, want)
	}
	if len(res.Counted) != 2 {
		t.Errorf("the page counted %d changes, want 2 (one per draw): %+v", len(res.Counted), res.Counted)
	}
}

// TestLogHeartbeat_AWaitEndsFlaggedAtTheThirdAck: a draw waiting on its
// cart's lift with no cart word after it waits through two heartbeat answers
// and ends flagged, "no cart word followed", at the third; the draw that
// stands is not touched.
func TestLogHeartbeat_AWaitEndsFlaggedAtTheThirdAck(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acks.line", "ACKS-SEAT")
	a := w.cart("PART-A")
	w.arrive(201, a, 0)
	w.lift(202, a, 1)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, 201), "draw", w.consumeDraw(a, 201)))
	answer := func() {
		t.Helper()
		_, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 2})
		testutil.MustNoErr(t, err, "answer the heartbeat")
	}
	waiting := []string{fmt.Sprintf("1|draw|3|stands|%d|-1|-|", a), fmt.Sprintf("2|draw|7|waits|%d|-1|true|", a)}
	for ack := 1; ack <= 2; ack++ {
		answer()
		if got := w.verdicts(); !reflect.DeepEqual(got, waiting) {
			t.Fatalf("after ack %d the verdicts are %q, want %q", ack, got, waiting)
		}
	}
	answer()
	want := []string{fmt.Sprintf("1|draw|3|stands|%d|-1|-|", a),
		fmt.Sprintf("2|draw|7|flagged|%d|-1|true|no cart word followed", a)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Errorf("after ack 3 the verdicts are %q, want %q", got, want)
	}
}

// drawOf is a draw row's body at seat 11 of the node: in as the rule decides
// it, for the seat's cart (0 for none) at told stamp told.
func (w *judgedWorld) drawOf(in protocol.StrokeInput, cart, told int64) json.RawMessage {
	w.t.Helper()
	b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told})
	testutil.MustNoErr(w.t, err, "a draw")
	return b
}

// declare records count for cart as a declaration op does (audit.AppendBinUOP),
// anchored at row id of the world's station's log in era 1 (0 for a count
// made at Core, here at no log station's node).
func (w *judgedWorld) declare(cart int64, count int, op string, id int64) {
	w.t.Helper()
	ctx := audit.BinUOPContext{}
	if id != 0 {
		ctx.Log = &audit.LogAnchor{Station: w.station, Era: 1, ID: id}
	}
	testutil.MustNoErr(w.t, audit.AppendBinUOP(w.db.DB, cart, nil, count, op, "test", nil, "PART-A", "test", ctx),
		"declare the count")
}

// fold is cart's folded count.
func (w *judgedWorld) fold(cart int64) stationlog.Folded {
	w.t.Helper()
	return foldBoth(w.t, w.db, cart)[cart]
}

// TestFold_AReleaseBehindOrAheadOfItsLogCountsEachStrokeOnce: a RELEASE of
// cart A declares 30 at row 2 of its station's log, between four strokes
// charging A. Core takes the release before the pages that carry rows 1-4
// (its log behind the message) at one station, and after them (ahead) at
// another: each folds 30 less the two strokes after row 2, 28.
func TestFold_AReleaseBehindOrAheadOfItsLogCountsEachStrokeOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, c := range []struct {
		name, station string
		behind        bool
	}{{"behind", "edge-behind.line", true}, {"ahead", "edge-ahead.line", false}} {
		w := newJudgedWorld(t, db, c.station, "SEAT-"+strings.ToUpper(c.name))
		a := w.cart("PART-A")
		w.arrive(int64(600+len(c.name)), a, 0)
		told := int64(600 + len(c.name))
		page := w.page(1, "draw", w.consumeDraw(a, told), "draw", w.consumeDraw(a, told),
			"draw", w.consumeDraw(a, told), "draw", w.consumeDraw(a, told))
		if c.behind {
			w.declare(a, 30, audit.OpReleasedPartial, 2)
			apply(t, db, w.station, page)
		} else {
			apply(t, db, w.station, page)
			w.declare(a, 30, audit.OpReleasedPartial, 2)
		}
		if f := w.fold(a); f.Count != 28 || f.Rows != 2 || !f.Declared || f.From.Anchor != 2 || !f.From.Edge {
			t.Errorf("%s: cart A folds to %+v, want 28 from the release at row 2 and two strokes after it", c.name, f)
		}
	}
}

// TestFold_AClosedErasRowsFoldAsCoreCountedThem: three strokes charge cart A
// at rows 1-3 of era 1; the Edge's log goes back to row 1, so Core closes era
// 1 before row 2. The Edge's file no longer holds rows 2-3 and never sends
// them again (shingo-edge stationlog's Rekey moves only the rows it holds);
// its next two strokes are rows 1-2 of era 2. Core holds five draw verdicts
// and folds all five, -5: what era 1's rows at or above the close counted
// stays counted.
func TestFold_AClosedErasRowsFoldAsCoreCountedThem(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-reclosed.line", "RECLOSED-SEAT")
	a := w.cart("PART-A")
	w.arrive(701, a, 0)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, 701), "draw", w.consumeDraw(a, 701),
		"draw", w.consumeDraw(a, 701)))
	ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 1})
	testutil.MustNoErr(t, err, "the heartbeat of a log that went back")
	if !ans.Closed || ans.Rekey == nil || ans.Rekey.From != 2 || ans.Era != 2 {
		t.Fatalf("the heartbeat: %+v, want era 1 closed before row 2 and era 2 named", ans)
	}
	next := w.page(1, "draw", w.consumeDraw(a, 701), "draw", w.consumeDraw(a, 701))
	next.Era = 2
	if res := apply(t, db, w.station, next); res.Outcome != stationlog.Stored {
		t.Fatalf("two strokes as era 2: %+v, want stored", res)
	}
	if n := len(rows(t, db, `SELECT id::text FROM station_log_verdicts WHERE station_uid = $1`, w.station)); n != 5 {
		t.Fatalf("Core holds %d verdicts, want 5 (three in era 1, two in era 2)", n)
	}
	if f := w.fold(a); f.Count != -5 || f.Rows != 5 || f.Declared {
		t.Errorf("cart A folds to %+v, want -5 from five strokes, none declared", f)
	}
}

// TestFold_TheHoldCarriedAcrossAReplacementKeepsItsParts: produce cart B,
// declared empty, is placed at the seat (stamp 801); the seat's hold is
// carried onto it, 4 parts charged (a hold_carried row with a count). B
// folds to 4.
func TestFold_TheHoldCarriedAcrossAReplacementKeepsItsParts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-carried.line", "CARRIED-SEAT")
	b := w.cart("PART-A")
	w.declare(b, 0, audit.OpSetForProduction, 0)
	w.arrive(801, b, 0)
	carried := json.RawMessage(fmt.Sprintf(`{"seat":11,"node":%q,"part":"PART-A","parts":6,"count":4,`+
		`"reason":"flip from the partner","after":{"cart":%d,"count":4,"told":801}}`, w.node, b))
	apply(t, db, w.station, w.page(1, "hold_carried", carried))
	want := []string{fmt.Sprintf("1|hold_carried|3|stands|%d|4|-|", b)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the verdicts are %q, want %q", got, want)
	}
	if f := w.fold(b); f.Count != 4 || f.Rows != 1 {
		t.Errorf("cart B folds to %+v, want 4: the declared 0 and the hold carried onto it", f)
	}
}

// TestFold_StrictAfterAReplacementCapsTheCharge: a strict produce seat (pack
// 10) whose cart X left at stamp 902 logs a 3-part stroke against no cart;
// cart B, declared at 9, arrived at 903 unordered with it, so row 5 charges B.
// The rule run again with B on the seat at 9 charges what fits, 1: B folds to
// 10, not 12.
func TestFold_StrictAfterAReplacementCapsTheCharge(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-strict.line", "STRICT-SEAT")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 9, audit.OpSetForProduction, 0)
	w.arrive(901, x, 0)
	w.lift(902, x, 0)
	w.arrive(903, b, 0)
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce, Pack: 10,
		Strict: true}, Part: "PART-A", Parts: 3}
	apply(t, db, w.station, w.page(1, "draw", w.drawOf(in, 0, 902)))
	want := []string{fmt.Sprintf("1|draw|5|charged_to|%d|1|true|", b)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the verdicts are %q, want %q", got, want)
	}
	if f := w.fold(b); f.Count != 10 || f.Rows != 1 {
		t.Errorf("cart B folds to %+v, want 10: 9 declared and the 1 a strict pack of 10 takes", f)
	}
}

// corrections is the station's corrections, "kind|seat|cart|count|era|as of|
// state", in the order Core kept them; a NULL is "-".
func (w *judgedWorld) corrections() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT kind || '|' || COALESCE(seat::text, '-') || '|' || cart || '|' ||
		COALESCE(count::text, '-') || '|' || as_of_era || '|' || as_of || '|' || state
		FROM station_log_corrections WHERE station_uid = $1 ORDER BY id`, w.station)
}

// TestCorrection_ACountIsAddressedOnlyToTheCartAtTheSeat: a "no cart" stroke
// that row 5 charges to cart B, declared 30, which still stands at the seat,
// keeps a count correction for B, 29 as of the stroke's row. The same stroke
// where cart C has since replaced B at the seat (C's arrival after the
// stroke's row) keeps none: B is gone, and C took no part. A seat that holds
// cart A which Core took off (row 4) keeps a seat correction to no cart.
func TestCorrection_ACountIsAddressedOnlyToTheCartAtTheSeat(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	noCart := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume},
		Part: "PART-A", Parts: 1}
	for _, c := range []struct {
		name     string
		replaced bool
		stamp    int64
	}{{"there", false, 1000}, {"gone", true, 1010}} {
		w := newJudgedWorld(t, db, "edge-addressed-"+c.name+".line", "ADDRESSED-"+strings.ToUpper(c.name))
		x, b := w.cart("PART-A"), w.cart("PART-A")
		w.declare(b, 30, audit.OpSetForProduction, 0)
		w.arrive(c.stamp+1, x, 0)
		w.lift(c.stamp+2, x, 0)
		w.arrive(c.stamp+3, b, 0)
		if c.replaced {
			w.arrive(c.stamp+4, w.cart("PART-A"), 5)
		}
		apply(t, db, w.station, w.page(1, "draw", w.drawOf(noCart, 0, c.stamp+2)))
		if got := w.verdicts(); len(got) != 1 || !strings.HasPrefix(got[0], fmt.Sprintf("1|draw|5|charged_to|%d|-1|", b)) {
			t.Fatalf("%s: the verdicts are %q, want row 5 charging B (%d)", c.name, got, b)
		}
		var want []string
		if !c.replaced {
			want = []string{fmt.Sprintf("count|-|%d|29|1|1|held", b)}
		}
		if got := w.corrections(); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("%s: the corrections are %q, want %q", c.name, got, want)
		}
	}
	w := newJudgedWorld(t, db, "edge-addressed-seat.line", "ADDRESSED-SEAT")
	a := w.cart("PART-A")
	w.arrive(1101, a, 0)
	w.lift(1102, a, 0)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, 1102)))
	if got, want := w.corrections(), []string{"seat|11|0|-|1|1|held"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the seat that holds a cart Core took off: corrections %q, want %q", got, want)
	}
}

// TestCorrection_ACorrectionRacingNewStrokesIsAsOfItsRow: row 5 charges cart
// B, declared 30, at row 1, and Core keeps B's count, 29, as of row 1; two
// strokes then charge B at rows 2-3. The correction still says 29 as of row 1,
// and no second one is kept: the Edge adds its strokes after row 1 to it, and
// that sum is B's fold, 27.
func TestCorrection_ACorrectionRacingNewStrokesIsAsOfItsRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-racing.line", "RACING-SEAT")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 30, audit.OpSetForProduction, 0)
	w.arrive(1201, x, 0)
	w.lift(1202, x, 0)
	w.arrive(1203, b, 0)
	noCart := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume},
		Part: "PART-A", Parts: 1}
	apply(t, db, w.station, w.page(1, "draw", w.drawOf(noCart, 0, 1202)))
	apply(t, db, w.station, w.page(2, "draw", w.consumeDraw(b, 1203), "draw", w.consumeDraw(b, 1203)))
	want := []string{fmt.Sprintf("count|-|%d|29|1|1|held", b)}
	if got := w.corrections(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the corrections are %q, want %q", got, want)
	}
	if f := w.fold(b); f.Count != 27 {
		t.Errorf("cart B folds to %+v, want 27: the correction's 29 and the two strokes after its row", f)
	}
}

// seatRows is the station's seat corrections, "the seat's cart>Core's
// cart@era|last row", in the order Core kept them.
func (w *judgedWorld) seatRows() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT seat_cart || '>' || cart || '@' || as_of_era || '|' || as_of
		FROM station_log_corrections WHERE station_uid = $1 AND kind = 'seat' ORDER BY id`, w.station)
}

// draws is n of consumeDraw's rows for cart at told stamp told, as page
// rows.
func (w *judgedWorld) draws(n int, cart, told int64) []any {
	var rs []any
	for range n {
		rs = append(rs, "draw", w.consumeDraw(cart, told))
	}
	return rs
}

// due is the station's corrections due to send (store.DB.DueLogCorrections),
// "kind|cart|count@era|as of" (a nil count is "-"), and their ids.
func (w *judgedWorld) due() ([]string, []int64) {
	w.t.Helper()
	cs, err := w.db.DueLogCorrections(w.station)
	testutil.MustNoErr(w.t, err, "the corrections due")
	got, ids := []string{}, []int64{}
	for _, c := range cs {
		count := "-"
		if c.Count != nil {
			count = fmt.Sprint(*c.Count)
		}
		got = append(got, fmt.Sprintf("%s|%d|%s@%d|%d", c.Kind, c.Cart, count, c.AsOfEra, c.AsOf))
		ids = append(ids, c.ID)
	}
	return got, ids
}

// dueOnly is w.due without the ids.
func dueOnly(w *judgedWorld) []string {
	got, _ := w.due()
	return got
}

// catchUpDraw is consumeDraw's row for cart at told stamp told as the first
// reading after a start, the seat's told stamp having been toldBefore before
// the stop.
func (w *judgedWorld) catchUpDraw(cart, told, toldBefore int64) json.RawMessage {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: cart != 0, CartPart: "PART-A", CartPartRecorded: cart != 0, Count: 10}
	b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told, "catch_up": "start", "told_before": toldBefore})
	testutil.MustNoErr(w.t, err, "a catch-up draw")
	return b
}

// toEra2 moves the station to era 2 as the Edge's heartbeat of era 2 does:
// Core takes it at row 0 and holds era 1 open at its applied row
// (stationlog.AnswerHeartbeat), so a later page of era 1 is still judged.
func (w *judgedWorld) toEra2() {
	w.t.Helper()
	ans, err := w.db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 2})
	testutil.MustNoErr(w.t, err, "the heartbeat of era 2")
	if !ans.Adopted || ans.Era != 2 || ans.Applied != 0 {
		w.t.Fatalf("the heartbeat of era 2: %+v, want era 2 taken at row 0", ans)
	}
}

// page2 is page's rows as a page of era 2.
func (w *judgedWorld) page2(first int64, rows ...any) protocol.LogPage {
	p := w.page(first, rows...)
	p.Era = 2
	return p
}

// markSent marks ids sent, each as a due read now reads it, as the sender
// does once it has sent them (store.DB.MarkLogCorrectionsSent).
func (w *judgedWorld) markSent(ids []int64) {
	w.t.Helper()
	due, err := w.db.DueLogCorrections(w.station)
	testutil.MustNoErr(w.t, err, "the corrections due, to mark")
	var sent []stationlog.DueCorrection
	for _, c := range due {
		if slices.Contains(ids, c.ID) {
			sent = append(sent, c)
		}
	}
	testutil.MustNoErr(w.t, w.db.MarkLogCorrectionsSent(w.station, sent), "mark the corrections sent")
}

// TestCorrection_ADisagreementKeepsOneSeatCorrection: a seat holding cart A,
// which Core lifted off it (row 4: Core holds none there), flags N draws sent
// in several pages and keeps one seat correction for the disagreement, its
// last row the Nth draw's; each draw keeps its own flagged verdict. A draw
// that then stands at the seat (none there, as Core holds: row 3) closes it,
// and the seat holding A again is a second. N and its pages are banded: 3 as
// 1+2, 4 as 2+2, 5 as 1+1+3, 8 as 3+3+2, 12 as 5+1+6. In era 2 (toEra2), a
// flagged draw at row 1 moves the correction there and a later draw of era 1
// writes nothing; a draw standing at row 1 of era 2, below the correction's
// row 3 of era 1, closes it.
func TestCorrection_ADisagreementKeepsOneSeatCorrection(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, split := range [][]int{{1, 2}, {2, 2}, {1, 1, 3}, {3, 3, 2}, {5, 1, 6}} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-one-row-%d.line", i), fmt.Sprintf("ONE-ROW-%d", i))
		a := w.cart("PART-A")
		told := int64(1500 + 10*i)
		w.arrive(told-1, a, 0)
		w.lift(told, a, 0)
		next := int64(1)
		for _, k := range split {
			apply(t, db, w.station, w.page(next, w.draws(k, a, told)...))
			next += int64(k)
		}
		n := next - 1
		one := fmt.Sprintf("%d>0@1|%d", a, n)
		if got := w.seatRows(); !reflect.DeepEqual(got, []string{one}) {
			t.Errorf("N=%d in pages %v: the seat corrections are %q, want one, its last row the Nth draw's: %q",
				n, split, got, one)
			continue
		}
		apply(t, db, w.station, w.page(next, "draw", w.consumeDraw(0, told), "draw", w.consumeDraw(a, told)))
		want := []string{one, fmt.Sprintf("%d>0@1|%d", a, n+2)}
		if got := w.seatRows(); !reflect.DeepEqual(got, want) {
			t.Errorf("N=%d: after a draw stood at the seat and the seat held A again the seat corrections are %q, "+
				"want %q: the stand closed the first", n, got, want)
		}
		if got := rows(t, db, `SELECT id::text FROM station_log_verdicts WHERE station_uid = $1 AND m6_row = 4
			AND verdict = 'flagged'`, w.station); int64(len(got)) != n+1 {
			t.Errorf("N=%d: %d row-4 draws flagged, want %d: each draw keeps its verdict", n, len(got), n+1)
		}
	}

	w := newJudgedWorld(t, db, "edge-one-row-era.line", "ONE-ROW-ERA")
	a := w.cart("PART-A")
	w.arrive(1599, a, 0)
	w.lift(1600, a, 0)
	apply(t, db, w.station, w.page(1, w.draws(3, a, 1600)...))
	w.toEra2()
	apply(t, db, w.station, w.page2(1, w.draws(1, a, 1600)...))
	moved := []string{fmt.Sprintf("%d>0@2|1", a)}
	if got := w.seatRows(); !reflect.DeepEqual(got, moved) {
		t.Errorf("a flagged draw at row 1 of era 2 after three in era 1: the seat corrections are %q, want %q: "+
			"the one moved across the eras", got, moved)
	}
	apply(t, db, w.station, w.page(4, w.draws(1, a, 1600)...))
	if got := w.seatRows(); !reflect.DeepEqual(got, moved) {
		t.Errorf("a flagged draw at row 4 of era 1, below the correction's row 1 of era 2: the seat corrections are "+
			"%q, want %q: it writes nothing", got, moved)
	}

	s := newJudgedWorld(t, db, "edge-one-row-era-stand.line", "ONE-ROW-ERA-STAND")
	b := s.cart("PART-A")
	s.arrive(1609, b, 0)
	s.lift(1610, b, 0)
	apply(t, db, s.station, s.page(1, s.draws(3, b, 1610)...))
	s.toEra2()
	apply(t, db, s.station, s.page2(1, "draw", s.consumeDraw(0, 1610), "draw", s.consumeDraw(b, 1610)))
	if got, want := s.seatRows(), []string{fmt.Sprintf("%d>0@1|3", b), fmt.Sprintf("%d>0@2|2", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a draw stood at row 1 of era 2, below the correction's row 3 of era 1, and the seat held A again: "+
			"the seat corrections are %q, want %q: the stand closed the first", got, want)
	}
}

// countRow is a count row at seat of the node a person or Core gave cart A
// (by; "core" is Core's lifecycle), of kind and reason as the Edge writes them.
func (w *judgedWorld) countRow(seat, cart int64, reason, by string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"seat":%d,"cart":%d,"count":7,"reason":%q,"by":%q,"after":{"cart":%d,"count":7}}`,
		seat, cart, reason, by, cart))
}

// TestCorrection_APersonsCountAtTheSeatClosesADisagreement: at a seat holding
// cart A, which Core lifted off it, two flagged draws, a seat row, and two
// more keep one seat correction unless the seat row is a person's count at
// the seat (a count, or a bind by count, by a person): then the two after it
// are a second. Core's lifecycle count ("core", or unattributed), a landing,
// and a person's count at the station's other seat (12) settle nothing here.
// A person's count at row 1 of the station's next era, below the correction's
// row 2 of era 1, closes it too; Core's there does not. One a page brings
// after its flagged draw leaves that draw in the disagreement before it.
func TestCorrection_APersonsCountAtTheSeatClosesADisagreement(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, c := range []struct {
		kind, reason, by string
		seat             int64
		closes           bool
	}{
		{"count", "fenced", "SYN-PERSON", 11, true},
		{"count", "core", "SYN-PERSON", 11, true},
		{"bind", "count", "SYN-PERSON", 11, true},
		{"count", "core", "core", 11, false},
		{"count", "core", "", 11, false},
		{"bind", "landing", "SYN-PERSON", 11, false},
		{"count", "fenced", "SYN-PERSON", 12, false},
	} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-settled-%d.line", i), fmt.Sprintf("SETTLED-%d", i))
		a := w.cart("PART-A")
		told := int64(1600 + 10*i)
		w.arrive(told-1, a, 0)
		w.lift(told, a, 0)
		apply(t, db, w.station, w.page(1, w.draws(2, a, told)...))
		apply(t, db, w.station, w.page(3, c.kind, w.countRow(c.seat, a, c.reason, c.by)))
		apply(t, db, w.station, w.page(4, w.draws(2, a, told)...))
		want := []string{fmt.Sprintf("%d>0@1|5", a)}
		if c.closes {
			want = []string{fmt.Sprintf("%d>0@1|2", a), fmt.Sprintf("%d>0@1|5", a)}
		}
		if got := w.seatRows(); !reflect.DeepEqual(got, want) {
			t.Errorf("a %s row (%s) by %q at seat %d between the flags: the seat corrections are %q, want %q",
				c.kind, c.reason, c.by, c.seat, got, want)
		}
	}

	for i, c := range []struct {
		by     string
		closes bool
	}{{"SYN-PERSON", true}, {"core", false}} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-settled-era-%d.line", i), fmt.Sprintf("SETTLED-ERA-%d", i))
		a := w.cart("PART-A")
		told := int64(1690 + 10*i)
		w.arrive(told-1, a, 0)
		w.lift(told, a, 0)
		apply(t, db, w.station, w.page(1, w.draws(2, a, told)...))
		w.toEra2()
		apply(t, db, w.station, w.page2(1, append([]any{"count", w.countRow(11, a, "fenced", c.by)},
			w.draws(1, a, told)...)...))
		want := []string{fmt.Sprintf("%d>0@2|2", a)}
		if c.closes {
			want = []string{fmt.Sprintf("%d>0@1|2", a), fmt.Sprintf("%d>0@2|2", a)}
		}
		if got := w.seatRows(); !reflect.DeepEqual(got, want) {
			t.Errorf("a count by %q at row 1 of era 2, below the correction's row 2 of era 1, then a flag: the seat "+
				"corrections are %q, want %q", c.by, got, want)
		}
	}

	w := newJudgedWorld(t, db, "edge-settled-after.line", "SETTLED-AFTER")
	a := w.cart("PART-A")
	w.arrive(1719, a, 0)
	w.lift(1720, a, 0)
	apply(t, db, w.station, w.page(1, w.draws(2, a, 1720)...))
	apply(t, db, w.station, w.page(3, append(w.draws(1, a, 1720), "count", w.countRow(11, a, "fenced", "SYN-PERSON"))...))
	if got, want := w.seatRows(), []string{fmt.Sprintf("%d>0@1|3", a)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a flag, then a person's count in its page: the seat corrections are %q, want the one moved to the flag: %q", got, want)
	}
}

// TestCorrection_ACorrectionIsDueOnce: the corrections due to send hold a
// disagreement's seat correction once. Marked sent, it is not due again: not
// as later flagged draws move its last row, nor after the 90-day purge while
// they go on; the next disagreement at the seat is due. A count correction
// (row 5 charges cart B, declared 30, at row 1: 29) is due once and not again
// as draws stand on B; a re-placement of B after it was sent (a catch-up
// charged to B, the one cart that arrived in its stretch, so 27 as of row 3)
// is a count correction of its own, due: the station adds its rows after row
// 1 to the 29 it was sent, so one once sent is not moved in place. A flagged
// catch-up (28) until the final-fixes brief's step 4.
func TestCorrection_ACorrectionIsDueOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-due-seat.line", "DUE-SEAT")
	a := w.cart("PART-A")
	w.arrive(1700, a, 0)
	w.lift(1701, a, 0)
	apply(t, db, w.station, w.page(1, w.draws(2, a, 1701)...))
	first := []string{"seat|0|-@1|2"}
	for read := 1; read <= 2; read++ {
		if got, _ := w.due(); !reflect.DeepEqual(got, first) {
			t.Fatalf("read %d after two flagged draws: due %q, want the disagreement's one correction %q", read, got, first)
		}
	}
	_, ids := w.due()
	w.markSent(ids)
	if got, _ := w.due(); len(got) != 0 {
		t.Fatalf("after the sender marked it sent: due %q, want none", got)
	}
	_, err := db.Exec(`UPDATE station_log_corrections SET made_at = now() - interval '91 days' WHERE station_uid = $1`,
		w.station)
	testutil.MustNoErr(t, err, "age the correction")
	apply(t, db, w.station, w.page(3, w.draws(2, a, 1701)...))
	_, err = db.PurgeOldLogVerdicts(90, time.Now())
	testutil.MustNoErr(t, err, "the purge")
	if got, want := w.seatRows(), []string{fmt.Sprintf("%d>0@1|4", a)}; !reflect.DeepEqual(got, want) {
		t.Errorf("after two more flagged draws and the purge: the seat corrections are %q, want %q", got, want)
	}
	if got, _ := w.due(); len(got) != 0 {
		t.Fatalf("after two more flagged draws on the disagreement sent and the purge: due %q, want none", got)
	}
	apply(t, db, w.station, w.page(5, "draw", w.consumeDraw(0, 1701), "draw", w.consumeDraw(a, 1701)))
	if got, _ := w.due(); !reflect.DeepEqual(got, []string{"seat|0|-@1|6"}) {
		t.Errorf("after a draw stood and the seat held A again: due %q, want the new disagreement's %q", got,
			[]string{"seat|0|-@1|6"})
	}

	v := newJudgedWorld(t, db, "edge-due-count.line", "DUE-COUNT")
	x, b := v.cart("PART-A"), v.cart("PART-A")
	v.declare(b, 30, audit.OpSetForProduction, 0)
	v.arrive(1801, x, 0)
	v.lift(1802, x, 0)
	v.arrive(1803, b, 0)
	noCart := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume},
		Part: "PART-A", Parts: 1}
	apply(t, db, v.station, v.page(1, "draw", v.drawOf(noCart, 0, 1802)))
	if got, want := dueOnly(v), []string{fmt.Sprintf("count|%d|29@1|1", b)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after row 5 charged B: due %q, want B's count %q", got, want)
	}
	_, ids = v.due()
	v.markSent(ids)
	apply(t, db, v.station, v.page(2, v.draws(1, b, 1803)...))
	if got, _ := v.due(); len(got) != 0 {
		t.Fatalf("after B's count was sent and a draw stood on B: due %q, want none", got)
	}
	apply(t, db, v.station, v.page(3, "draw", v.catchUpDraw(b, 1803, 1802)))
	if got, want := dueOnly(v), []string{fmt.Sprintf("count|%d|27@1|3", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("after a catch-up charged to B re-placed B's charge: due %q, want B's count as of it %q", got, want)
	}
}

// TestCorrection_TheDueReadSkipsListedSentAndClosedEraRows: of a station's
// corrections, the due read returns the held ones not marked sent whose row
// is below a close: Core closed its era 1 before row 4, so a correction as
// of row 3 there is due and ones as of rows 4 and 5 are not (the Edge's file
// no longer holds those rows); a listed one and one marked sent are not; another
// station's is not this station's.
func TestCorrection_TheDueReadSkipsListedSentAndClosedEraRows(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station, other = "edge-due-read.line", "edge-due-read-other.line"
	for _, q := range []string{
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 2, 1)`,
		`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, 4, 6)`,
		`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, count, as_of_era, as_of, cause, state,
			sent_at) VALUES
			($1, 11, 'SYN-DUE', 'seat', 1, NULL, 1, 3, 'below the close', 'held', NULL),
			($1, 11, 'SYN-DUE', 'seat', 2, NULL, 1, 4, 'at the close', 'held', NULL),
			($1, NULL, 'SYN-DUE', 'count', 3, 9, 1, 5, 'above the close', 'held', NULL),
			($1, 11, 'SYN-DUE', 'seat', 4, NULL, 2, 1, 'listed', 'listed', NULL),
			($1, NULL, 'SYN-DUE', 'count', 5, 9, 2, 1, 'sent', 'held', now()),
			($1, NULL, 'SYN-DUE', 'count', 6, 8, 2, 1, 'due', 'held', NULL),
			('` + other + `', NULL, 'SYN-DUE', 'count', 7, 8, 2, 1, 'another station''s', 'held', NULL)`,
	} {
		_, err := db.Exec(q, station)
		testutil.MustNoErr(t, err, q)
	}
	w := &judgedWorld{t: t, db: db, station: station}
	if got, want := dueOnly(w), []string{"seat|1|-@1|3", "count|6|8@2|1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("due %q, want %q: held, not sent, and below its era's close", got, want)
	}
}

// TestFold_AWrongPartDrawMovesNothing: a stroke of a part no style makes goes
// to the ledger, and its draw moves no cart's count. At a seat holding cart B,
// declared 30, a charged stroke and a wrong part's both stand, the wrong
// part's on no cart, and B folds to 29; at an empty seat where B arrived after the stroke was told, the wrong
// part's draw stands on no cart (row 6), where a stroke with no cart would be
// charged to B (row 5), and B folds to its declared 9.
func TestFold_AWrongPartDrawMovesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	wrong := func(cart int64) protocol.StrokeInput {
		return protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
			Parts: 5, PLCPart: protocol.PLCPartUnplaced, CartPresent: cart != 0, CartPart: "PART-A",
			CartPartRecorded: cart != 0, Count: 10}
	}

	w := newJudgedWorld(t, db, "edge-wrong-on.line", "WRONG-ON")
	b := w.cart("PART-A")
	w.declare(b, 30, audit.OpSetForProduction, 0)
	w.arrive(1201, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(b, 1201), "draw", w.drawOf(wrong(b), b, 1201)))
	want := []string{fmt.Sprintf("1|draw|3|stands|%d|-1|-|", b), "2|draw|3|stands|-|0|-|"}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("on a cart: the verdicts are %q, want %q", got, want)
	}
	if f := w.fold(b); f.Count != 29 {
		t.Errorf("on a cart: cart B folds to %+v, want 29: 30 declared and the one charged stroke", f)
	}

	w = newJudgedWorld(t, db, "edge-wrong-empty.line", "WRONG-EMPTY")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 9, audit.OpSetForProduction, 0)
	w.arrive(1301, x, 0)
	w.lift(1302, x, 0)
	w.arrive(1303, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.drawOf(wrong(0), 0, 1302)))
	want = []string{"1|draw|6|stands|-|0|-|"}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("at an empty seat: the verdicts are %q, want %q", got, want)
	}
	if f := w.fold(b); f.Count != 9 {
		t.Errorf("at an empty seat: cart B folds to %+v, want its declared 9", f)
	}
}

// TestFold_ACartFoldsTheSameAfterThePurge: Core's daily pass purges the log,
// then the verdicts and corrections, then the declarations, at 90 days, and no
// cart folds differently after it. Each cart, declared 30 at 1, 5, 10, 25 and
// 50 days past the cutoff, has a stroke before its declaration and older, and
// three after it: between the declaration and the cutoff, an hour past the
// cutoff, and a day old. One cart per band is declared at its station's row 1
// (the fold's row test), one at Core between two of its stays (the stay test)
// and before the first. Each folds to 27 before and after, and only the stroke
// before its latest declaration goes. A cart never declared keeps its strokes.
func TestFold_ACartFoldsTheSameAfterThePurge(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const day = 24 * time.Hour
	now := time.Now().UTC()
	cutoff := 90 * day
	age := func(w *judgedWorld, id int64, old time.Duration) {
		t.Helper()
		_, err := db.Exec(`UPDATE station_log SET applied_at = $3 WHERE station_uid = $1 AND id = $2`,
			w.station, id, now.Add(-old))
		testutil.MustNoErr(t, err, "age a row")
		_, err = db.Exec(`UPDATE station_log_verdicts SET decided_at = $3 WHERE station_uid = $1 AND id = $2`,
			w.station, id, now.Add(-old))
		testutil.MustNoErr(t, err, "age its verdict")
	}
	type held struct {
		w    *judgedWorld
		cart int64
		left []string
	}
	var carts []held
	for _, past := range []int{1, 5, 10, 25, 50} {
		declared := cutoff + time.Duration(past)*day
		olds := []time.Duration{declared + day, cutoff + time.Duration(past)*12*time.Hour, cutoff + time.Hour, day}

		w := newJudgedWorld(t, db, fmt.Sprintf("edge-purge-row-%d.line", past), fmt.Sprintf("PURGE-ROW-%d", past))
		a := w.cart("PART-A")
		s := int64(3000 + 10*past)
		w.arrive(s, a, 0)
		apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, s), "draw", w.consumeDraw(a, s),
			"draw", w.consumeDraw(a, s), "draw", w.consumeDraw(a, s)))
		w.declare(a, 30, audit.OpReleasedPartial, 1)
		carts = append(carts, held{w, a, []string{"2", "3", "4"}})

		v := newJudgedWorld(t, db, fmt.Sprintf("edge-purge-stay-%d.line", past), fmt.Sprintf("PURGE-STAY-%d", past))
		b := v.cart("PART-A")
		s = int64(4000 + 10*past)
		v.declare(b, 40, audit.OpSetForProduction, 0)
		v.arrive(s, b, 0)
		v.lift(s+1, b, 1)
		v.declare(b, 30, audit.OpSetForProduction, 0)
		v.arrive(s+2, b, 1)
		apply(t, db, v.station, v.page(1, "draw", v.consumeDraw(b, s), "draw", v.consumeDraw(b, s+2),
			"draw", v.consumeDraw(b, s+2), "draw", v.consumeDraw(b, s+2)))
		carts = append(carts, held{v, b, []string{"2", "3", "4"}})

		for _, c := range carts[len(carts)-2:] {
			for i, old := range olds {
				age(c.w, int64(i+1), old)
			}
			_, err := db.Exec(`UPDATE bin_declarations SET declared_at = $2 WHERE bin_id = $1`, c.cart, now.Add(-declared))
			testutil.MustNoErr(t, err, "age the declaration")
		}
	}
	n := newJudgedWorld(t, db, "edge-purge-none.line", "PURGE-NONE")
	c := n.cart("PART-A")
	n.arrive(5000, c, 0)
	apply(t, db, n.station, n.page(1, "draw", n.consumeDraw(c, 5000), "draw", n.consumeDraw(c, 5000)))
	age(n, 1, cutoff+day)
	age(n, 2, day)
	carts = append(carts, held{n, c, []string{"1", "2"}})

	before := map[string]stationlog.Folded{}
	for _, h := range carts {
		f := h.w.fold(h.cart)
		if want := 27; h.w == n {
			want = -2
			if f.Count != want || f.Declared || f.Rows != 2 {
				t.Fatalf("%s: the cart folds to %+v before the purge, want %d from no declaration", h.w.station, f, want)
			}
		} else if f.Count != want || !f.Declared || f.Rows != 3 {
			t.Fatalf("%s: the cart folds to %+v before the purge, want %d: 30 and three strokes", h.w.station, f, want)
		}
		before[h.w.station] = f
	}
	_, err := db.PurgeOldStationLog(90, now)
	testutil.MustNoErr(t, err, "the log's purge")
	purged, err := db.PurgeOldLogVerdicts(90, now)
	testutil.MustNoErr(t, err, "the verdicts' purge")
	_, err = db.PurgeOldDeclarations(90, now)
	testutil.MustNoErr(t, err, "the declarations' purge")
	for _, h := range carts {
		if f := h.w.fold(h.cart); f != before[h.w.station] {
			t.Errorf("%s: the cart folds to %+v after the purge, %+v before: the purge took a verdict its fold counts",
				h.w.station, f, before[h.w.station])
		}
		if got := rows(t, db, `SELECT id::text FROM station_log_verdicts WHERE station_uid = $1 ORDER BY id`,
			h.w.station); !reflect.DeepEqual(got, h.left) {
			t.Errorf("%s: the purge left verdicts %q, want %q", h.w.station, got, h.left)
		}
	}
	if purged != 10 {
		t.Errorf("the verdicts' purge removed %d rows, want 10: each declared cart's stroke before its declaration", purged)
	}
}

// TestCartRows_EachStrokeIsReadFromOneSource (CS8): CartRowsSQL reads a
// cart's actions from the ledger, and each stroke once: from the log once
// Core holds the station's log, from the ledger before. Cart A's ledger: a
// load; a stroke at an old-stream station (copy before_log true) and one with
// no station (no copy), both read; a stroke at the log station applied after
// Core held its era (copy before_log false), not read. The log, as in
// TestApplyPage_EachDrawIsJudgedOnceAcrossReplays: rows 2 and 3 stand on A
// (each body naming the seat's count after it), row 5 is charged to B, which
// arrived unordered (no count: the seat held no cart). A told row is none.
func TestCartRows_EachStrokeIsReadFromOneSource(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-cartrows.line", "CARTROWS-SEAT")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	testutil.MustNoErr(t, audit.AppendBinUOP(db.DB, a, nil, 12, audit.OpSetForProduction, "test", nil, "PART-A", "test",
		audit.BinUOPContext{}), "load A")
	for _, station := range []string{"edge-cartrows-old.line", "", w.station} {
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_uop_ledger
			(bin_id, before_uop, after_uop, op, source, payload_code, station_uid, reason)
			VALUES ($1, 12, 11, 'bin_uop_delta', 'test', 'PART-A', $2, 'consume_tick') RETURNING id`, a, station).Scan(&id),
			"a delta")
		testdb.CopyDrawToHistory(t, db.DB, id)
	}
	after := func(body json.RawMessage, cart int64, count int) json.RawMessage {
		t.Helper()
		var m map[string]any
		testutil.MustNoErr(t, json.Unmarshal(body, &m), "a body")
		m["after"] = map[string]any{"cart": cart, "count": count}
		out, err := json.Marshal(m)
		testutil.MustNoErr(t, err, "a body")
		return out
	}
	w.arrive(101, a, 0)
	w.lift(102, a, 2)
	w.arrive(103, b, 4)
	apply(t, db, w.station, w.page(1, "told", w.told("landing", 101, a),
		"draw", after(w.consumeDraw(a, 101), a, 10), "draw", after(w.consumeDraw(a, 101), a, 9)))
	apply(t, db, w.station, w.page(4, "told", w.told("pickup", 102, a), "draw", after(w.consumeDraw(0, 102), 0, 0)))
	got := rows(t, db, `SELECT bin_id || '|' || station_uid || '|' || era || '|' || op || '|' || source || '|' ||
		COALESCE(before_uop::text, '-') || '|' || COALESCE(after_uop::text, '-') || '|' || COALESCE(parts::text, '-') ||
		'|' || reason || '|' || (node_id IS NOT NULL)
		FROM (`+stationlog.CartRowsSQL()+`) r WHERE bin_id IN ($1, $2) ORDER BY applied_at, era, id`, a, b)
	want := []string{
		fmt.Sprintf("%d||0|set_for_production|test|-|12|-||false", a),
		fmt.Sprintf("%d|edge-cartrows-old.line|0|bin_uop_delta|test|12|11|-1|consume_tick|false", a),
		fmt.Sprintf("%d||0|bin_uop_delta|test|12|11|-1|consume_tick|false", a),
		fmt.Sprintf("%d|%s|1|bin_uop_delta|station_log|11|10|-1|consume_tick|true", a, w.station),
		fmt.Sprintf("%d|%s|1|bin_uop_delta|station_log|10|9|-1|consume_tick|true", a, w.station),
		fmt.Sprintf("%d|%s|1|bin_uop_delta|station_log|-|-|-1|consume_tick|true", b, w.station),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cart rows:\n got %q\nwant %q", got, want)
	}
}

// noCartDraw is a consume draw row's body at seat 11 of the node with no cart
// on the seat: parts of PART-A the rule logs against the position, told stamp
// told (nil for a seat no cart word reached).
func (w *judgedWorld) noCartDraw(parts int, told *int64) json.RawMessage {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: parts}
	body := map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in)}
	if told != nil {
		body["told"] = *told
	}
	b, err := json.Marshal(body)
	testutil.MustNoErr(w.t, err, "a draw with no cart")
	return b
}

// noCart is the parts logged with no cart at each world's node since its last
// cart word (stationlog.NoCartSince).
func noCart(t *testing.T, db *store.DB, ws ...*judgedWorld) map[string]int {
	t.Helper()
	var seats []stationlog.Seat
	for _, w := range ws {
		seats = append(seats, stationlog.Seat{Station: w.station, Node: w.node})
	}
	got, err := stationlog.NoCartSince(db.DB, seats)
	testutil.MustNoErr(t, err, "the parts logged with no cart")
	return got
}

// TestNoCart_TheDrawsSinceTheLastCartWord: cart A lands at stamp 301 and is
// drawn on; nothing reads while the last word set a cart down. Core lifts A at
// 302 (applied to row 3); a draw still on A at told 301 reads nothing; after
// the pickup word, draws with no cart at told 302 read their parts at every
// point, banded 1, 5, 10, 25 and 50 parts (no floor). Cart B landing at 303
// reads nothing again. A seat Core holds no placement at (told 90 from before
// the log) reads every draw with no cart and a told stamp, none without one.
// Every time Core's copy carries moved back 400 days, the same parts: the
// read takes no clock.
func TestNoCart_TheDrawsSinceTheLastCartWord(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-nocart.line", "NOCART-SEAT")
	never := newJudgedWorld(t, db, "edge-nocart-never.line", "NOCART-NEVER")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	w.arrive(301, a, 0)
	apply(t, db, w.station, w.page(1, "told", w.told("landing", 301, a), "draw", w.consumeDraw(a, 301),
		"draw", w.consumeDraw(a, 301)))
	if got := noCart(t, db, w); len(got) != 0 {
		t.Fatalf("cart A set down at the seat: %v logged with no cart, want none", got)
	}
	w.lift(302, a, 3)
	apply(t, db, w.station, w.page(4, "draw", w.consumeDraw(a, 301)))
	if got := noCart(t, db, w); len(got) != 0 {
		t.Fatalf("a draw on A before the station heard the lift: %v, want none", got)
	}
	apply(t, db, w.station, w.page(5, "told", w.told("pickup", 302, 0)))
	next, total, told := int64(6), 0, int64(302)
	for _, parts := range []int{1, 4, 5, 15, 25} {
		apply(t, db, w.station, w.page(next, "draw", w.noCartDraw(parts, &told)))
		next++
		total += parts
		if got := noCart(t, db, w); got[w.node] != total || len(got) != 1 {
			t.Fatalf("after %d parts with no cart since the lift: %v, want %s %d", total, got, w.node, total)
		}
	}
	w.arrive(303, b, next-1)
	if got := noCart(t, db, w); len(got) != 0 {
		t.Fatalf("cart B set down at the seat: %v, want none", got)
	}

	old := int64(90)
	apply(t, db, never.station, never.page(1, "draw", never.noCartDraw(7, &old), "draw", never.noCartDraw(3, nil),
		"draw", never.noCartDraw(5, &old)))
	want := map[string]int{never.node: 12}
	if got := noCart(t, db, w, never); !reflect.DeepEqual(got, want) {
		t.Fatalf("a seat Core holds no placement at: %v, want %v (the told draws, not the one with no told stamp)", got, want)
	}
	for _, q := range []string{`UPDATE station_log SET applied_at = applied_at - interval '400 days'`,
		`UPDATE station_log_verdicts SET decided_at = decided_at - interval '400 days'`,
		`UPDATE bin_placements SET placed_at = placed_at - interval '400 days'`} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	if got := noCart(t, db, w, never); !reflect.DeepEqual(got, want) {
		t.Errorf("every time moved back 400 days: %v, want %v", got, want)
	}
}

// disagreements is the open seat disagreements at the worlds' nodes
// (stationlog.OpenSeatDisagreements), "node|seat|station's cart>Core's
// cart|retired|label>Core's label".
func disagreements(t *testing.T, db *store.DB, ws ...*judgedWorld) []string {
	t.Helper()
	all, err := stationlog.OpenSeatDisagreements(db.DB)
	testutil.MustNoErr(t, err, "the open seat disagreements")
	got := []string{}
	for _, d := range all {
		for _, w := range ws {
			if d.Station == w.station && d.Node == w.node {
				got = append(got, fmt.Sprintf("%s|%d|%d>%d|%v|%s>%s", d.Node, d.Seat, d.SeatCart, d.Cart, d.Retired,
					d.Label, d.CartLabel))
			}
		}
	}
	return got
}

// TestSeatDisagreements_OpenUntilADrawStandsOrAPersonCounts: a seat holding
// cart A, which Core lifted off it, is one open disagreement (A against
// none) however many draws flag it, and reads A retired once Core retires
// it; a draw standing at the seat with no cart closes it. A seat holding A
// where Core set B down is A against B; Core's own count at the seat leaves
// it open and a person's count closes it. Either closes it from the station's
// next era too, at a row below the correction's.
func TestSeatDisagreements_OpenUntilADrawStandsOrAPersonCounts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-disagree.line", "DISAGREE-NONE")
	a := w.cart("PART-A")
	_, err := db.Exec(`UPDATE bins SET label = 'CART-A' WHERE id = $1`, a)
	testutil.MustNoErr(t, err, "label A")
	w.arrive(1700, a, 0)
	w.lift(1701, a, 0)
	apply(t, db, w.station, w.page(1, w.draws(3, a, 1701)...))
	open := fmt.Sprintf("DISAGREE-NONE|11|%d>0|false|CART-A>", a)
	if got := disagreements(t, db, w); !reflect.DeepEqual(got, []string{open}) {
		t.Fatalf("three draws on A where Core holds none: %q, want %q", got, open)
	}
	_, err = db.Exec(`UPDATE bins SET status = 'retired' WHERE id = $1`, a)
	testutil.MustNoErr(t, err, "retire A")
	retired := fmt.Sprintf("DISAGREE-NONE|11|%d>0|true|CART-A>", a)
	if got := disagreements(t, db, w); !reflect.DeepEqual(got, []string{retired}) {
		t.Fatalf("A retired: %q, want %q", got, retired)
	}
	apply(t, db, w.station, w.page(4, "draw", w.consumeDraw(0, 1701)))
	if got := disagreements(t, db, w); len(got) != 0 {
		t.Fatalf("a draw stood at the seat with no cart: %q, want none open", got)
	}

	v := newJudgedWorld(t, db, "edge-disagree-other.line", "DISAGREE-OTHER")
	c, b := v.cart("PART-A"), v.cart("PART-A")
	_, err = db.Exec(`UPDATE bins SET label = 'CART-B' WHERE id = $1`, b)
	testutil.MustNoErr(t, err, "label B")
	v.arrive(1710, c, 0)
	v.lift(1711, c, 0)
	v.arrive(1712, b, 0)
	apply(t, db, v.station, v.page(1, v.draws(2, c, 1712)...))
	other := fmt.Sprintf("DISAGREE-OTHER|11|%d>%d|false|>CART-B", c, b)
	if got := disagreements(t, db, v); !reflect.DeepEqual(got, []string{other}) {
		t.Fatalf("two draws on C where Core holds B: %q, want %q", got, other)
	}
	apply(t, db, v.station, v.page(3, "count", v.countRow(11, c, "core", "core")))
	if got := disagreements(t, db, v); !reflect.DeepEqual(got, []string{other}) {
		t.Fatalf("Core's own count at the seat: %q, want it still open: %q", got, other)
	}
	apply(t, db, v.station, v.page(4, "count", v.countRow(11, c, "fenced", "SYN-PERSON")))
	if got := disagreements(t, db, v); len(got) != 0 {
		t.Errorf("a person's count at the seat: %q, want none open", got)
	}

	for i, close := range []string{
		`INSERT INTO station_log (station_uid, era, id, kind, body) SELECT $1, 2, 1, 'count', $2 WHERE $3::text <> ''`,
		`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict)
			SELECT $1, 2, 1, 'draw', 11, $3, 3, 'stands' WHERE $2::jsonb IS NOT NULL`,
		`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict)
			SELECT $1, 2, 1, 'hold_carried', 11, $3, 3, 'stands' WHERE $2::jsonb IS NOT NULL`,
	} {
		n := newJudgedWorld(t, db, fmt.Sprintf("edge-disagree-era-%d.line", i), fmt.Sprintf("DISAGREE-ERA-%d", i))
		e := n.cart("PART-A")
		told := int64(1720 + 10*i)
		n.arrive(told-1, e, 0)
		n.lift(told, e, 0)
		apply(t, db, n.station, n.page(1, n.draws(3, e, told)...))
		if got := disagreements(t, db, n); len(got) != 1 {
			t.Fatalf("three draws on a cart Core lifted, world %d: %q, want one open", i, got)
		}
		_, err := db.Exec(close, n.station, n.countRow(11, e, "fenced", "SYN-PERSON"), n.node)
		testutil.MustNoErr(t, err, "the next era's row")
		if got := disagreements(t, db, n); len(got) != 0 {
			t.Errorf("row 1 of the station's next era (%s): %q, want none open", strings.Fields(close)[2], got)
		}
	}
}

// TestFold_ManyCartsFoldEachAsOne: FoldCarts folds each cart as Fold folds it
// alone, the carts read together, one named twice counted once: a declared cart
// drawn on, an undeclared one, one with a declaration and no verdict, and one
// Core holds nothing for.
func TestFold_ManyCartsFoldEachAsOne(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-many.line", "MANY-SEAT")
	declared, undeclared, idle := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	w.declare(declared, 40, audit.OpSetForProduction, 0)
	w.declare(idle, 12, audit.OpSetForProduction, 0)
	w.arrive(1800, declared, 0)
	apply(t, db, w.station, w.page(1, w.draws(3, declared, 1800)...))
	w.lift(1801, declared, 3)
	w.arrive(1802, undeclared, 3)
	apply(t, db, w.station, w.page(4, w.draws(2, undeclared, 1802)...))
	carts := []int64{declared, undeclared, idle, 999999}
	many, err := stationlog.FoldCarts(db.DB, append(carts, declared))
	testutil.MustNoErr(t, err, "fold the carts together")
	for _, c := range carts {
		if one := w.fold(c); many[c] != one {
			t.Errorf("cart %d folds to %+v with the others, %+v alone", c, many[c], one)
		}
	}
	if many[declared].Count != 37 || many[undeclared].Count != -2 || many[idle].Count != 12 || many[999999].Declared {
		t.Errorf("the folds are %+v, want 37 (40 less three), -2 (no declaration), 12 and nothing", many)
	}
}

// TestFoldBins_NamesABinWhoseTwoCountsDiffer: every bin Core holds is folded,
// and one whose stored count is not its fold is named with both, above its fold
// or below, wherever it stands and whether or not it has a part. A page's draws
// name nothing. A bin with no declared count is folded and not compared, and a
// retired one is neither.
func TestFoldBins_NamesABinWhoseTwoCountsDiffer(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-apart.line", "APART-SEAT")
	drawn, stored, empty, undeclared, retired := w.cart("PART-A"), w.cart("PART-A"), w.cart(""), w.cart("PART-A"), w.cart("PART-A")
	for cart, n := range map[int64]int{drawn: 40, stored: 12, empty: 0, retired: 9} {
		w.declare(cart, n, audit.OpSetForProduction, 0)
		w.setCount(cart, n)
	}
	w.setCount(undeclared, 7)
	_, err := db.Exec(`UPDATE bins SET node_id = $2, label = 'APART-1' WHERE id = $1`, drawn, w.nodeID)
	testutil.MustNoErr(t, err, "the drawn bin at the seat")
	w.arrive(1850, drawn, 0)
	apply(t, db, w.station, w.page(1, w.draws(3, drawn, 1850)...))
	read := func(when string, want ...stationlog.CountApart) map[int64]stationlog.Folded {
		t.Helper()
		folds, apart, err := stationlog.FoldBins(db.DB)
		testutil.MustNoErr(t, err, "fold the bins")
		if !slices.Equal(apart, want) {
			t.Errorf("%s: the bins whose two counts differ are %+v, want %+v", when, apart, want)
		}
		return folds
	}
	folds := read("after a page of three draws")
	if folds[drawn].Count != 37 || w.count(drawn) != 37 || folds[stored].Count != 12 || folds[undeclared].Declared {
		t.Errorf("the folds are %+v, want the drawn bin at 37, as stored, 12, and no count for the undeclared one", folds)
	}
	w.setCount(drawn, 50)
	w.setCount(stored, 10)
	w.setCount(empty, -4)
	w.setCount(retired, 3)
	_, err = db.Exec(`UPDATE bins SET status = 'retired' WHERE id = $1`, retired)
	testutil.MustNoErr(t, err, "retire a bin")
	folds = read("three stored counts forced apart",
		stationlog.CountApart{ID: drawn, Label: "APART-1", Node: w.node, PayloadCode: "PART-A", Stored: 50, Folded: 37},
		stationlog.CountApart{ID: stored, PayloadCode: "PART-A", Stored: 10, Folded: 12},
		stationlog.CountApart{ID: empty, Stored: -4})
	if _, ok := folds[retired]; ok || len(folds) != 4 {
		t.Errorf("%d bins folded, the retired one among them: %v; want the other four", len(folds), ok)
	}
	if w.count(drawn) != 50 || w.fold(drawn).Count != 37 {
		t.Errorf("the read left the drawn bin stored at %d and folded at %d, want 50 and 37: it corrects neither",
			w.count(drawn), w.fold(drawn).Count)
	}
}

// TestCorrection_ACountMovesInPlaceUntilItIsSent: cart B, declared 30, is at
// the seat; each of two pages charges B a catch-up (B the one cart that
// arrived in its stretch) and a draw stands on B, so Core holds 28 as of row
// 2, then 26 as of row 4. Unsent between the pages, B's count correction moves
// in place: one row, 26 as of row 4, due once. Sent between them, 26 as of row
// 4 is a row of its own, due. Flagged catch-ups (29, then 28) until the
// final-fixes brief's step 4. That an Edge taking each, in order, ends on
// Core's count is
// TestScenario_StationLog_AnEdgeTakingEachCorrectionEndsOnCoresCount's.
func TestCorrection_ACountMovesInPlaceUntilItIsSent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, c := range []struct {
		name  string
		sent  bool
		stamp int64
		rows  func(b int64) []string
	}{
		{"unsent", false, 2100, func(b int64) []string { return []string{fmt.Sprintf("count|-|%d|26|1|4|held", b)} }},
		{"sent", true, 2200, func(b int64) []string {
			return []string{fmt.Sprintf("count|-|%d|28|1|2|held", b), fmt.Sprintf("count|-|%d|26|1|4|held", b)}
		}},
	} {
		w := newJudgedWorld(t, db, "edge-moves-"+c.name+".line", "MOVES-"+strings.ToUpper(c.name))
		x, b := w.cart("PART-A"), w.cart("PART-A")
		w.declare(b, 30, audit.OpSetForProduction, 0)
		w.arrive(c.stamp+1, x, 0)
		w.lift(c.stamp+2, x, 0)
		w.arrive(c.stamp+3, b, 0)
		send := func() {
			t.Helper()
			_, ids := w.due()
			w.markSent(ids)
		}
		apply(t, db, w.station, w.page(1, "draw", w.catchUpDraw(b, c.stamp+3, c.stamp+2), "draw",
			w.consumeDraw(b, c.stamp+3)))
		if c.sent {
			send()
		}
		apply(t, db, w.station, w.page(3, "draw", w.catchUpDraw(b, c.stamp+3, c.stamp+2), "draw",
			w.consumeDraw(b, c.stamp+3)))
		if got, want := w.corrections(), c.rows(b); !reflect.DeepEqual(got, want) {
			t.Errorf("%s between the pages: the corrections are %q, want %q", c.name, got, want)
		}
		if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|26@1|4", b)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s between the pages: due %q, want B's 26 as of row 4 %q", c.name, got, want)
		}
		send()
		if got := dueOnly(w); len(got) != 0 {
			t.Errorf("%s between the pages, then sent: due %q, want none", c.name, got)
		}
	}
}

// TestCorrection_APageAtANodeWithTwoSeatsListsItsCorrections: a page's
// corrections at a node take the station's seats there. Where one of the
// station's processes claims the node, a count correction (a catch-up
// charged to cart B, declared 30, and a draw on it: 28 as of row 2; 29 before
// the final-fixes brief's step 4 charged the catch-up) and a seat correction
// (row 4: B lifted, row 3) are held and due; where two do (two seats), both are
// listed and none is due: Core cannot say which seat they are about.
func TestCorrection_APageAtANodeWithTwoSeatsListsItsCorrections(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, c := range []struct {
		name  string
		seats int
		stamp int64
		state string
	}{{"one", 1, 2300, "held"}, {"two", 2, 2400, "listed"}} {
		w := newJudgedWorld(t, db, "edge-seats-"+c.name+".line", "SEATS-"+strings.ToUpper(c.name))
		for i := range c.seats {
			process := fmt.Sprintf("PROC-SEATS-%s-%d", strings.ToUpper(c.name), i)
			_, err := db.ReplacePlantClaimsFromStation(process, w.station,
				[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}},
				[]plantclaims.ClaimRow{{ProcessID: process, StyleID: process + "-RUN", CoreNodeName: w.node,
					Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A",
					UOPCapacity: 100}}, nil, 0)
			testutil.MustNoErr(t, err, "a process of the station claims the node")
		}
		x, b := w.cart("PART-A"), w.cart("PART-A")
		w.declare(b, 30, audit.OpSetForProduction, 0)
		w.arrive(c.stamp+1, x, 0)
		w.lift(c.stamp+2, x, 0)
		w.arrive(c.stamp+3, b, 0)
		apply(t, db, w.station, w.page(1, "draw", w.catchUpDraw(b, c.stamp+3, c.stamp+2), "draw",
			w.consumeDraw(b, c.stamp+3)))
		w.lift(c.stamp+4, b, 2)
		apply(t, db, w.station, w.page(3, "draw", w.consumeDraw(b, c.stamp+4)))
		want := []string{fmt.Sprintf("count|-|%d|28|1|2|%s", b, c.state), fmt.Sprintf("seat|11|0|-|1|3|%s", c.state)}
		if got := w.corrections(); !reflect.DeepEqual(got, want) {
			t.Errorf("%d seat(s) at the node: the corrections are %q, want %q", c.seats, got, want)
		}
		wantDue := []string{}
		if c.seats == 1 {
			wantDue = []string{fmt.Sprintf("count|%d|28@1|2", b), "seat|0|-@1|3"}
		}
		if got := dueOnly(w); !reflect.DeepEqual(got, wantDue) {
			t.Errorf("%d seat(s) at the node: due %q, want %q", c.seats, got, wantDue)
		}
	}
}

// TestCartRows_ATimelinePageIsASliceOfTheWholeTimeline: cart A's rows, ledger
// actions between pages of draws standing on A, read a page at a time
// (audit.ListBinUOPByBin) at limits 1, 2, 3, 5 and 8 from every offset, are
// each that slice of A's whole timeline (CartRowsSQL, newest first). Each
// verdict's decided_at is its row's applied_at: a page's log rows are read in
// decided_at order (stationlog.CartPageSQL).
func TestCartRows_ATimelinePageIsASliceOfTheWholeTimeline(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-page.line", "PAGE-SEAT")
	a := w.cart("PART-A")
	count := 40
	act := func(op string, to int) {
		t.Helper()
		before := count
		testutil.MustNoErr(t, audit.AppendBinUOP(db.DB, a, &before, to, op, "test", nil, "PART-A", "test",
			audit.BinUOPContext{}), op)
		count = to
	}
	act(audit.OpSetForProduction, 40)
	w.arrive(2501, a, 0)
	apply(t, db, w.station, w.page(1, w.draws(3, a, 2501)...))
	act(audit.OpCycleCount, 30)
	apply(t, db, w.station, w.page(4, w.draws(2, a, 2501)...))
	act(audit.OpCycleCount, 25)
	apply(t, db, w.station, w.page(6, w.draws(4, a, 2501)...))
	act(audit.OpCycleCount, 20)
	whole := rows(t, db, `SELECT source || '|' || id FROM (`+stationlog.CartRowsSQL()+`) r WHERE bin_id = $1
		ORDER BY applied_at DESC, era DESC, id DESC`, a)
	if len(whole) != 13 {
		t.Fatalf("A's timeline is %q, want 13 rows: 4 ledger actions and 9 draws", whole)
	}
	for _, limit := range []int{1, 2, 3, 5, 8} {
		for offset := 0; offset <= len(whole); offset++ {
			page, err := audit.ListBinUOPByBin(db.DB, a, limit, offset)
			testutil.MustNoErr(t, err, "a page of the timeline")
			got := []string{}
			for _, r := range page {
				got = append(got, fmt.Sprintf("%s|%d", r.Source, r.ID))
			}
			if want := whole[offset:min(offset+limit, len(whole))]; !reflect.DeepEqual(got, want) {
				t.Errorf("limit %d from %d: the page is %q, want %q", limit, offset, got, want)
			}
		}
	}
	if got := rows(t, db, `SELECT count(*) FILTER (WHERE v.decided_at = s.applied_at) || ' of ' || count(*)
		FROM station_log_verdicts v JOIN station_log s ON s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id
		WHERE v.station_uid = $1`, w.station); !reflect.DeepEqual(got, []string{"9 of 9"}) {
		t.Errorf("verdicts decided at their row's applied_at: %q, want 9 of 9", got)
	}
}

// drawsPlant is one scripted station for the readers of strokes over a window
// (stationlog.DrawsSQL): a seat consuming drawsIn and one producing drawsOut,
// each holding its cart, on a clock a minute a step from its base. Flipped,
// the station sends no delta once its log starts.
type drawsPlant struct {
	t       *testing.T
	db      *store.DB
	node    map[string]string
	seat    map[string]int64
	cart    map[string]int64
	count   map[string]int
	clock   time.Time
	next    int64
	start   time.Time
	flipped bool
}

// The plant's names; nothing is a plant's.
const (
	drawsStation = "edge-draws.line"
	drawsIn      = "DRAWS-IN"
	drawsOut     = "DRAWS-OUT"
)

// tick is the plant's next instant.
func (p *drawsPlant) tick() time.Time {
	p.clock = p.clock.Add(time.Minute)
	return p.clock
}

// delta writes a delta of part as the deleted delta applier did (the ledger
// row and its copy in the draws history, testdb.CopyDrawToHistory), moving the
// cart's count by moved, of which healed is a part Core dropped earlier.
func (p *drawsPlant) delta(part, reason string, moved, healed int, at time.Time) {
	p.t.Helper()
	before := p.count[part]
	meta := fmt.Sprintf(`{"reason":%q,"delta":%d,"healed":%d}`, reason, moved, healed)
	var id int64
	testutil.MustNoErr(p.t, p.db.QueryRow(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, payload_code, station_uid, metadata, node_id, reason, applied_at)
		VALUES ($1, $2, $3, 'bin_uop_delta', 'test', $4, $5, $6, $7, $8, $9) RETURNING id`,
		p.cart[part], before, before+moved, part, drawsStation, meta, p.seat[part], reason, at).Scan(&id), "a delta")
	testdb.CopyDrawToHistory(p.t, p.db.DB, id)
	p.count[part] = before + moved
}

// draw is a draw row of one part at part's seat, charging its cart as the
// rule decides it from the seat's count.
func (p *drawsPlant) draw(part string, seat int, role protocol.ClaimRole) protocol.LogRow {
	p.t.Helper()
	c := p.count[part]
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: role}, Part: part, Parts: 1,
		CartPresent: true, CartPart: part, CartPartRecorded: true, Count: c}
	after := c + 1
	if role == protocol.ClaimRoleConsume {
		after = c - 1
	}
	b, err := json.Marshal(map[string]any{"seat": seat, "node": p.node[part], "rule": protocol.CountRuleVersion,
		"in": in, "out": protocol.Stroke(in), "cart": p.cart[part], "after": map[string]any{"cart": p.cart[part],
			"count": after}})
	testutil.MustNoErr(p.t, err, "a draw")
	return protocol.LogRow{Kind: stationlog.KindDraw, Body: b}
}

// page applies rows as the station's next page, its rows on the clock at at.
func (p *drawsPlant) page(at time.Time, rs ...protocol.LogRow) {
	p.t.Helper()
	page := protocol.LogPage{Era: 1, First: p.next}
	for i, r := range rs {
		r.ID = p.next + int64(i)
		page.Rows = append(page.Rows, rowJSON(p.t, r))
	}
	if res := apply(p.t, p.db, drawsStation, page); res.Outcome != stationlog.Stored {
		p.t.Fatalf("page from %d: %+v, want stored", p.next, res)
	}
	_, err := p.db.Exec(`UPDATE station_log SET applied_at = $1 WHERE station_uid = $2 AND era = 1 AND id >= $3`,
		at, drawsStation, p.next)
	testutil.MustNoErr(p.t, err, "stamp the page")
	p.next += int64(len(rs))
}

// capture is a RELEASE's capture of parts at the consuming seat on the log,
// at the plant's next instant, its row as the Edge writes it (lineside's
// capture: the seat and its node) and, unflipped, its delta.
func (p *drawsPlant) capture(parts int) {
	p.t.Helper()
	at := p.tick()
	b, err := json.Marshal(map[string]any{"seat": 11, "node": p.node[drawsIn], "part": drawsIn, "parts": parts,
		"after": map[string]any{"cart": p.cart[drawsIn], "count": p.count[drawsIn] - parts}})
	testutil.MustNoErr(p.t, err, "a capture")
	p.page(at, protocol.LogRow{Kind: stationlog.KindCapture, Body: b})
	if p.flipped {
		p.count[drawsIn] -= parts
		return
	}
	p.delta(drawsIn, "capture_reduction", -parts, 0, at)
}

// scriptDraws is the plant with n strokes on the log, flipped or not. On the
// old stream: three consume ticks, two produce ticks, an A/B fallthrough, a
// capture, and a delta Core drops on a payload mismatch that the next consume
// tick heals. Then its log starts; a RELEASE captures a part at the consuming
// seat before the log draws there; n strokes each draw one part at both
// seats; and a RELEASE captures three more. Unflipped, each stroke and capture
// on the log also reaches Core as a delta.
func scriptDraws(t *testing.T, n int, flipped bool, base time.Time) *drawsPlant {
	t.Helper()
	db := testdb.Open(t)
	p := &drawsPlant{t: t, db: db, node: map[string]string{}, seat: map[string]int64{}, cart: map[string]int64{},
		count: map[string]int{drawsIn: 200, drawsOut: 0}, next: 1, flipped: flipped, clock: base}
	bt := testdb.SetupStandardData(t, db).BinType.ID
	for _, part := range []string{drawsIn, drawsOut} {
		var seat, cart int64
		p.node[part] = part + "-SEAT"
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, p.node[part]).
			Scan(&seat), "a seat")
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, node_id, label) VALUES ($1, $2, $3, $4)
			RETURNING id`, bt, part, seat, part+"-CART").Scan(&cart), "a cart")
		p.seat[part], p.cart[part] = seat, cart
	}
	for range 3 {
		p.delta(drawsIn, "consume_tick", -1, 0, p.tick())
	}
	for range 2 {
		p.delta(drawsOut, "produce_tick", 1, 0, p.tick())
	}
	p.delta(drawsIn, "ab_fallthrough", -2, 0, p.tick())
	p.delta(drawsIn, "capture_reduction", -5, 0, p.tick())
	testutil.MustNoErr(t, audit.AppendBinUOPOverride(db.DB, p.cart[drawsIn], p.count[drawsIn], p.count[drawsIn],
		audit.OpPayloadMismatchDropped, "test", nil, drawsIn, "", drawsStation, []byte(`{"delta":-1}`)), "a drop")
	_, err := db.Exec(`UPDATE bin_uop_ledger SET applied_at = $1 WHERE id = (SELECT max(id) FROM bin_uop_ledger)`, p.tick())
	testutil.MustNoErr(t, err, "stamp the drop")
	p.delta(drawsIn, "consume_tick", -2, -1, p.tick())

	_, err = db.AnswerLogHeartbeat(drawsStation, protocol.LogHead{Era: 1})
	testutil.MustNoErr(t, err, "the log's first heartbeat")
	p.start = p.tick()
	p.page(p.start, protocol.LogRow{Kind: protocol.LogKindStart,
		Body: json.RawMessage(`{"mark":"draws-start","at":"` + p.start.Format(protocol.LogTimeLayout) + `"}`)})
	p.capture(1)
	for range n {
		at := p.tick()
		p.page(at, p.draw(drawsIn, 11, protocol.ClaimRoleConsume), p.draw(drawsOut, 12, protocol.ClaimRoleProduce))
		if flipped {
			p.count[drawsIn]--
			p.count[drawsOut]++
			continue
		}
		p.delta(drawsIn, "consume_tick", -1, 0, at)
		p.delta(drawsOut, "produce_tick", 1, 0, at)
	}
	p.capture(3)
	return p
}

// readDraws is what each reader of strokes over a window reads of the plant,
// by reader, over a window holding the whole script.
func readDraws(t *testing.T, p *drawsPlant) map[string]string {
	t.Helper()
	const window = 4 * time.Hour
	since := p.clock.Add(-4 * time.Hour)
	out := map[string]string{}
	in, err := sourceability.BuildInputs(p.db.DB, window)
	testutil.MustNoErr(t, err, "sourcing's inputs")
	out["sourcing"] = fmt.Sprintf("consume %v by node %v; produce %v by node %v", in.RatePerSec, in.RatePerNode,
		in.ProduceRatePerSec, in.ProduceRatePerNode)
	nr, err := sourceability.ReadNodeRates(p.db.DB, window)
	testutil.MustNoErr(t, err, "/inventory's rates")
	out["/inventory's rates"] = fmt.Sprintf("consume %v produce %v; consume %v produce %v",
		nr.Consume(p.node[drawsIn], drawsIn), nr.Produce(p.node[drawsIn], drawsIn),
		nr.Consume(p.node[drawsOut], drawsOut), nr.Produce(p.node[drawsOut], drawsOut))
	events, truncated, err := audit.ListCycleEvents(p.db.DB, since, 0)
	testutil.MustNoErr(t, err, "cycle time's events")
	for i := range events {
		events[i].At = events[i].At.UTC()
	}
	sort.SliceStable(events, func(i, j int) bool {
		if !events[i].At.Equal(events[j].At) {
			return events[i].At.Before(events[j].At)
		}
		return fmt.Sprint(events[i].CycleKey) < fmt.Sprint(events[j].CycleKey)
	})
	series, unattributable := domain.BuildCycleSeries(events)
	out["cycle time"] = fmt.Sprintf("%d events (truncated %t, unattributable %d); series %v", len(events),
		truncated, unattributable, series)
	byNode := rows(t, p.db, `SELECT COALESCE(n.name, 'no node') || '|' || d.reason || '|' || sum(d.parts)
		FROM (`+stationlog.DrawsSQL()+`) d LEFT JOIN nodes n ON n.id = d.node_id
		WHERE d.applied_at >= $1 GROUP BY n.name, d.reason`, since)
	sort.Strings(byNode)
	out["strokes by node"] = strings.Join(byNode, "; ")
	return out
}

// TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip: the scripted station
// (deltas on the old stream, among them a fallthrough, a capture and a healed
// drop; then its log: a capture before the seat's first draw, each stroke a
// consume draw and a produce draw, a capture after) reads the same through
// sourcing, /inventory's rates, cycle time and the strokes by node whether or
// not each stroke on the log also reached Core as a delta, at 1, 5, 10, 25 and
// 50 strokes. Flipped, no draws-history row is written from the log's start
// on; either way the readers count every stroke on the log once, at its seat's
// node.
func TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip(t *testing.T) {
	t.Parallel()
	base := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	for _, n := range []int{1, 5, 10, 25, 50} {
		plants := map[bool]*drawsPlant{false: scriptDraws(t, n, false, base), true: scriptDraws(t, n, true, base)}
		read := map[bool]map[string]string{}
		for flipped, p := range plants {
			var copied int
			testutil.MustNoErr(t, p.db.QueryRow(`SELECT count(*) FROM station_log WHERE era = $1 AND applied_at >= $2`,
				protocol.LogEraDrawsHistory, p.start).Scan(&copied), "the draws history from the log's start")
			if want := map[bool]int{false: 2*n + 2, true: 0}[flipped]; copied != want {
				t.Fatalf("%d strokes, flipped %t: %d draws-history rows from the log's start, want %d", n, flipped,
					copied, want)
			}
			read[flipped] = readDraws(t, p)
			atSeats := strings.Join([]string{p.node[drawsIn] + "|ab_fallthrough|-2",
				p.node[drawsIn] + "|capture_reduction|-9", fmt.Sprintf("%s|consume_tick|%d", p.node[drawsIn], -(5 + n)),
				fmt.Sprintf("%s|produce_tick|%d", p.node[drawsOut], 2+n)}, "; ")
			if got := read[flipped]["strokes by node"]; got != atSeats {
				t.Errorf("%d strokes, flipped %t: the strokes by node read %q, want %q: each at its seat's node, a log "+
					"row at its verdict's node (stationlog.CartRowsSQL)", n, flipped, got, atSeats)
			}
			events, _, err := audit.ListCycleEvents(p.db.DB, p.start.Add(-time.Hour), 0)
			testutil.MustNoErr(t, err, "cycle time's events")
			if len(events) != 6+2*n {
				t.Errorf("%d strokes, flipped %t: cycle time reads %d events, want %d: six on the old stream and "+
					"each stroke on the log's two, once (stationlog.DrawsSQL)", n, flipped, len(events), 6+2*n)
			}
			nr, err := sourceability.ReadNodeRates(p.db.DB, 4*time.Hour)
			testutil.MustNoErr(t, err, "/inventory's rates")
			secs := (4 * time.Hour).Seconds()
			if c, m := nr.Consume(p.node[drawsIn], drawsIn), nr.Produce(p.node[drawsOut], drawsOut); c != float64(5+n)/secs ||
				m != float64(2+n)/secs {
				t.Errorf("%d strokes, flipped %t: the seats read consume %v and produce %v, want %d and %d parts over "+
					"the window: the old stream's and each stroke on the log's, once (stationlog.DrawsSQL)", n, flipped,
					c*secs, m*secs, 5+n, 2+n)
			}
		}
		for _, reader := range []string{"sourcing", "/inventory's rates", "cycle time", "strokes by node"} {
			if read[false][reader] != read[true][reader] {
				t.Errorf("%d strokes on the log: %s changes at the flip; it should read each stroke from one source "+
					"(stationlog.DrawsSQL).\nbefore: %s\nafter:  %s", n, reader, read[false][reader], read[true][reader])
			}
		}
	}
}

// applyCounting decodes and applies a wire page for station, as apply does:
// the name the count's tests read it by.
func applyCounting(t *testing.T, db *store.DB, station string, p protocol.LogPage) stationlog.Result {
	t.Helper()
	return apply(t, db, station, p)
}

// setCount sets cart's count, bins.uop_remaining.
func (w *judgedWorld) setCount(cart int64, n int) {
	w.t.Helper()
	_, err := w.db.Exec(`UPDATE bins SET uop_remaining = $2 WHERE id = $1`, cart, n)
	testutil.MustNoErr(w.t, err, "set the cart's count")
}

// count is cart's count, bins.uop_remaining.
func (w *judgedWorld) count(cart int64) int {
	w.t.Helper()
	var n int
	testutil.MustNoErr(w.t, w.db.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, cart).Scan(&n), "the cart's count")
	return n
}

// coreCounts is the station's verdicts, "id|Core's count" ("-" for none), in
// key order.
func (w *judgedWorld) coreCounts() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT id || '|' || COALESCE(core_count::text, '-') FROM station_log_verdicts
		WHERE station_uid = $1 ORDER BY era, id`, w.station)
}

// sentDeltas records that Core applied a delta of cart's from the station on
// the old stream (its inventory_delta_dedup row), as at a station that ran on
// it before its cutover row.
func (w *judgedWorld) sentDeltas(cart int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net)
		VALUES ($1, 'bin', $2, 0, 5, 0)`, w.station, fmt.Sprint(cart))
	testutil.MustNoErr(w.t, err, "an old-stream delta scope")
}

// pagesOf is rows (kind, body pairs) from row 1 as era-1 pages of at most
// size rows each.
func (w *judgedWorld) pagesOf(size int, rs []any) []protocol.LogPage {
	var out []protocol.LogPage
	for i := 0; i < len(rs); i += 2 * size {
		out = append(out, w.page(int64(i/2+1), rs[i:min(i+2*size, len(rs))]...))
	}
	return out
}

// TestCount_EachDrawAboveTheCutoverCountsOnce: a station that sent Core
// deltas logs draws on cart A, counted 40, below its cutover row and above it,
// in pages of several sizes so the cutover lands mid-page, at a page's edge and
// after whole pages below it: each draw above the cutover takes one part off A
// once and carries A's count after it; none below it in the cutover's page
// moves A. A whole page below it, ahead of the cutover's, counts from the log
// start as any station with no cutover row does (CountsFromLogAt); an upgraded
// Edge should send none, its cutover row written by Edge v72 before any draw.
// Every page sent again is a repeat and moves nothing. Banded: 0 below and 1
// above, 2 and 3, 1 and 5, 4 and 2.
func TestCount_EachDrawAboveTheCutoverCountsOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, c := range []struct{ below, above, size int }{{0, 1, 1}, {2, 3, 2}, {1, 5, 3}, {4, 2, 5}} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-count-%d.line", i), fmt.Sprintf("COUNT-%d", i))
		a := w.cart("PART-A")
		w.setCount(a, 40)
		w.sentDeltas(a)
		stamp := int64(3000 + 10*i)
		w.arrive(stamp, a, 0)
		rs := w.draws(c.below, a, stamp)
		rs = append(rs, stationlog.KindCutover, json.RawMessage(`{"carried":[]}`))
		rs = append(rs, w.draws(c.above, a, stamp)...)
		pages := w.pagesOf(c.size, rs)
		counted := 0
		for _, p := range pages {
			counted += len(applyCounting(t, db, w.station, p).Counted)
		}
		for _, p := range pages {
			if res := applyCounting(t, db, w.station, p); res.Outcome != stationlog.Repeat || len(res.Counted) != 0 {
				t.Errorf("%+v: page %d again: %+v, want a repeat that counts nothing", c, p.First, res)
			}
		}
		early := c.below / c.size * c.size // the draws below the cutover in whole pages ahead of its page
		if got, want := w.count(a), 40-early-c.above; got != want || counted != early+c.above {
			t.Errorf("%+v: A counts %d after %d counted, want %d after %d", c, got, counted, want, early+c.above)
		}
		want := []string{}
		for j := 1; j <= c.below; j++ {
			if j <= early {
				want = append(want, fmt.Sprintf("%d|%d", j, 40-j))
			} else {
				want = append(want, fmt.Sprintf("%d|-", j))
			}
		}
		for j := 1; j <= c.above; j++ {
			want = append(want, fmt.Sprintf("%d|%d", c.below+1+j, 40-early-j))
		}
		if got := w.coreCounts(); !reflect.DeepEqual(got, want) {
			t.Errorf("%+v: the verdicts' counts are %q, want %q", c, got, want)
		}
	}
}

// TestCount_AStationWithNoCutoverCountsFromItsLogStart: a station with no
// cutover row counts every draw from its log's first row: one that never sent
// Core a delta (an Edge born on the log), three draws taking A from 40 to 37
// and four in two pages taking B from 40 to 36, the second page's on from the
// first's; and one that sent Core deltas (a box started fresh under its uid,
// which holds no bin scope and so writes no cutover row), three draws taking
// C from 40 to 37.
func TestCount_AStationWithNoCutoverCountsFromItsLogStart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-born.line", "BORN-SEAT")
	a := w.cart("PART-A")
	w.setCount(a, 40)
	w.arrive(3100, a, 0)
	applyCounting(t, db, w.station, w.page(1, w.draws(3, a, 3100)...))
	if got, want := w.coreCounts(), []string{"1|39", "2|38", "3|37"}; w.count(a) != 37 || !reflect.DeepEqual(got, want) {
		t.Errorf("born: A counts %d with the verdicts' counts %q, want 37 with %q", w.count(a), got, want)
	}
	w = newJudgedWorld(t, db, "edge-paged.line", "PAGED-SEAT")
	b := w.cart("PART-A")
	w.setCount(b, 40)
	w.arrive(3110, b, 0)
	applyCounting(t, db, w.station, w.page(1, w.draws(2, b, 3110)...))
	if w.count(b) != 38 {
		t.Fatalf("the first page took B to %d, want 38", w.count(b))
	}
	applyCounting(t, db, w.station, w.page(3, w.draws(2, b, 3110)...))
	if got, want := w.coreCounts(), []string{"1|39", "2|38", "3|37", "4|36"}; w.count(b) != 36 || !reflect.DeepEqual(got, want) {
		t.Errorf("two pages: B counts %d with the verdicts' counts %q, want 36 with %q", w.count(b), got, want)
	}
	w = newJudgedWorld(t, db, "edge-waiting.line", "WAITING-SEAT")
	c := w.cart("PART-A")
	w.setCount(c, 40)
	w.sentDeltas(c)
	w.arrive(3120, c, 0)
	applyCounting(t, db, w.station, w.page(1, w.draws(3, c, 3120)...))
	if got, want := w.coreCounts(), []string{"1|39", "2|38", "3|37"}; w.count(c) != 37 || !reflect.DeepEqual(got, want) {
		t.Errorf("deltas sent, no cutover row: C counts %d with the verdicts' counts %q, want 37 with %q", w.count(c),
			got, want)
	}
}

// TestCount_AVerdictCarriesCoresCount: cart A, counted 40, lands at 101 and
// is lifted at 102 with Core applied to row 2; cart B, counted 30, lands at
// 103. Page 1-3: a draw stands on A (row 2: A 39) and one waits on A's lift
// (row 3: no count yet). Page 4-5: A's pickup word settles row 3 standing (A
// 38, its count then), and a "no cart" draw row 5 charges to B (B 29). Each
// verdict that moved a count carries the count it left.
func TestCount_AVerdictCarriesCoresCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-carries.line", "CARRIES-SEAT")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	w.setCount(a, 40)
	w.setCount(b, 30)
	w.arrive(101, a, 0)
	w.lift(102, a, 2)
	w.arrive(103, b, 4)
	applyCounting(t, db, w.station, w.page(1, "told", w.told("landing", 101, a), "draw", w.consumeDraw(a, 101),
		"draw", w.consumeDraw(a, 101)))
	if got, want := w.coreCounts(), []string{"2|39", "3|-"}; w.count(a) != 39 || !reflect.DeepEqual(got, want) {
		t.Fatalf("page 1-3: A counts %d with the verdicts' counts %q, want 39 with %q", w.count(a), got, want)
	}
	res := applyCounting(t, db, w.station, w.page(4, "told", w.told("pickup", 102, a), "draw", w.consumeDraw(0, 102)))
	if got, want := w.coreCounts(), []string{"2|39", "3|38", "5|29"}; w.count(a) != 38 || w.count(b) != 29 ||
		!reflect.DeepEqual(got, want) {
		t.Errorf("page 4-5: A %d, B %d with the verdicts' counts %q, want 38, 29 with %q", w.count(a), w.count(b), got, want)
	}
	wantCounted := []stationlog.Counted{{Cart: a, Payload: "PART-A", Parts: -1, Count: 38, Era: 1, ID: 3},
		{Cart: b, Payload: "PART-A", Parts: -1, Count: 29, Era: 1, ID: 5}}
	if !reflect.DeepEqual(res.Counted, wantCounted) {
		t.Errorf("page 4-5 counted %+v, want %+v", res.Counted, wantCounted)
	}
}

// TestCount_ARowAtOrBelowACountsAnchorIsNotCounted: a RELEASE of cart A
// declares 30 at row 2 of its station's log, and Core takes it before the
// page that carries rows 1-4: rows 1-2 are in the count it declared, so only
// rows 3-4 count, and A ends on its fold, 28.
func TestCount_ARowAtOrBelowACountsAnchorIsNotCounted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-anchored.line", "ANCHORED-SEAT")
	a := w.cart("PART-A")
	w.arrive(3200, a, 0)
	w.setCount(a, 30)
	w.declare(a, 30, audit.OpReleasedPartial, 2)
	applyCounting(t, db, w.station, w.page(1, w.draws(4, a, 3200)...))
	if got, want := w.coreCounts(), []string{"1|-", "2|-", "3|29", "4|28"}; w.count(a) != 28 || !reflect.DeepEqual(got, want) {
		t.Errorf("A counts %d with the verdicts' counts %q, want 28 with %q", w.count(a), got, want)
	}
	if f := w.fold(a); f.Count != w.count(a) {
		t.Errorf("A folds to %+v, Core counts %d: want them equal", f, w.count(a))
	}
}

// TestCount_TheCutoverRowOutlivesThePurge: a station that sent Core deltas
// logs its cutover row and a draw above it on cart A, counted 40; 91 days
// on, the 90-day purge takes the draw's row and keeps the cutover row, so the
// station's next draws still count above it: A goes from 39 to 37.
func TestCount_TheCutoverRowOutlivesThePurge(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-outlives.line", "OUTLIVES-SEAT")
	a := w.cart("PART-A")
	w.setCount(a, 40)
	w.sentDeltas(a)
	w.arrive(3300, a, 0)
	applyCounting(t, db, w.station, w.page(1, stationlog.KindCutover, json.RawMessage(`{"carried":[]}`),
		"draw", w.consumeDraw(a, 3300)))
	now := time.Now().UTC()
	_, err := db.Exec(`UPDATE station_log SET applied_at = $2 WHERE station_uid = $1`, w.station, now.AddDate(0, 0, -91))
	testutil.MustNoErr(t, err, "age the rows")
	_, err = db.PurgeOldStationLog(90, now)
	testutil.MustNoErr(t, err, "the purge")
	if got, want := logged(t, db, w.station), []string{"1|1|cutover|{\"carried\": []}"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after the purge the log holds %q, want %q", got, want)
	}
	applyCounting(t, db, w.station, w.page(3, w.draws(2, a, 3300)...))
	if w.count(a) != 37 {
		t.Errorf("A counts %d after two draws above the kept cutover, want 37", w.count(a))
	}
}

// cutoverRow is a cutover row's body carrying carried.
func cutoverRow(t *testing.T, carried ...stationlog.Carry) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{"carried": append([]stationlog.Carry{}, carried...)})
	testutil.MustNoErr(t, err, "a cutover row")
	return b
}

// scope records the old stream's delta scope of cart from the station: its
// epoch, last seq and the net Core applied.
func (w *judgedWorld) scope(cart, epoch, seq, applied int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net)
		VALUES ($1, 'bin', $2, $3, $4, $5)`, w.station, fmt.Sprint(cart), epoch, seq, applied)
	testutil.MustNoErr(w.t, err, "an old-stream delta scope")
}

// scopes is the station's bin scopes, "cart@epoch|last seq|applied net", in
// cart and epoch order.
func (w *judgedWorld) scopes() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT scope_key || '@' || epoch || '|' || last_seq || '|' || COALESCE(applied_net::text, '-')
		FROM inventory_delta_dedup WHERE station_uid = $1 AND scope_kind = 'bin' ORDER BY scope_key::bigint, epoch`, w.station)
}

// generation sets cart's delta epoch, its generation.
func (w *judgedWorld) generation(cart, epoch int64) {
	w.t.Helper()
	_, err := w.db.Exec(`UPDATE bins SET delta_epoch = $2 WHERE id = $1`, cart, epoch)
	testutil.MustNoErr(w.t, err, "set the cart's generation")
}

// TestCutover_ACartWhoseGenerationChangedIsListedAndGetsNothing: a cutover
// row carries three carts the old stream left Core 2 short of, each from
// epoch 1. Y is still at epoch 1 and gets its 2. X and Z were reloaded while
// the Edge was down (epochs 2 and 4): each is listed, keeps its count, is
// flagged on the bins page (anomaly_at) and has its scope's net set, so it is
// never carried again; neither is a change the apply counted.
func TestCutover_ACartWhoseGenerationChangedIsListedAndGetsNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-generation.line", "GENERATION-SEAT")
	x, y, z := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	for c, gen := range map[int64]int64{x: 2, y: 1, z: 4} {
		w.setCount(c, 40)
		w.generation(c, gen)
		w.scope(c, 1, 6, 3)
	}
	res := applyCounting(t, db, w.station, w.page(1, stationlog.KindCutover, cutoverRow(t,
		stationlog.Carry{Bin: x, Epoch: 1, Seq: 9, Net: 5}, stationlog.Carry{Bin: y, Epoch: 1, Seq: 9, Net: 5},
		stationlog.Carry{Bin: z, Epoch: 1, Seq: 9, Net: 5})))
	if w.count(x) != 40 || w.count(y) != 42 || w.count(z) != 40 {
		t.Errorf("X %d, Y %d, Z %d, want 40, 42, 40: only Y, still at its epoch, gets its 2", w.count(x), w.count(y), w.count(z))
	}
	if res.Cutover == nil || len(res.Cutover.Carried) != 3 {
		t.Fatalf("the apply took %+v, want the cutover row with its three carries", res.Cutover)
	}
	for _, c := range res.Cutover.Carried {
		listed := c.Bin != y
		if (c.Listed != "") != listed || c.Add != map[bool]int64{true: 0, false: 2}[listed] {
			t.Errorf("cart %d's carry was taken as %+v, want listed %t", c.Bin, c, listed)
		}
	}
	if len(res.Counted) != 1 || res.Counted[0].Cart != y || res.Counted[0].Parts != 2 || res.Counted[0].Count != 42 {
		t.Errorf("the apply counted %+v, want Y's 2 alone", res.Counted)
	}
	flagged := rows(t, db, `SELECT id::text FROM bins WHERE id = ANY($1::bigint[]) AND anomaly_at IS NOT NULL ORDER BY id`,
		[]int64{x, y, z})
	if want := []string{fmt.Sprint(x), fmt.Sprint(z)}; !reflect.DeepEqual(flagged, want) {
		t.Errorf("flagged for a look: %q, want X and Z %q", flagged, want)
	}
	want := []string{fmt.Sprintf("%d@1|9|5", x), fmt.Sprintf("%d@1|9|5", y), fmt.Sprintf("%d@1|9|5", z)}
	if got := w.scopes(); !reflect.DeepEqual(got, want) {
		t.Errorf("the scopes are %q, want %q", got, want)
	}
}

// TestCutover_EachCarriedAmountIsAddedOnce: a cutover row carries four carts
// at their epochs. A has no scope at Core (its net, 5, is added whole); B's
// scope applied 3 of 8 (5 added); C's applied all 8 (nothing); D, a consume
// scope, applied -5 of -8 (-3). Each scope's net and seq are Core's after;
// the page again is a repeat and adds nothing.
func TestCutover_EachCarriedAmountIsAddedOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-carried.line", "CARRIED-SEAT")
	a, b, c, d := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	for cart, n := range map[int64]int{a: 40, b: 30, c: 20, d: 50} {
		w.setCount(cart, n)
	}
	w.scope(b, 1, 4, 3)
	w.scope(c, 1, 12, 8)
	w.scope(d, 1, 7, -5)
	page := w.page(1, stationlog.KindCutover, cutoverRow(t,
		stationlog.Carry{Bin: a, Epoch: 1, Seq: 2, Net: 5}, stationlog.Carry{Bin: b, Epoch: 1, Seq: 6, Net: 8},
		stationlog.Carry{Bin: c, Epoch: 1, Seq: 12, Net: 8}, stationlog.Carry{Bin: d, Epoch: 1, Seq: 9, Net: -8}))
	res := applyCounting(t, db, w.station, page)
	if again := applyCounting(t, db, w.station, page); again.Outcome != stationlog.Repeat || again.Cutover != nil {
		t.Errorf("the page again: %+v, want a repeat that takes no cutover", again)
	}
	if w.count(a) != 45 || w.count(b) != 35 || w.count(c) != 20 || w.count(d) != 47 {
		t.Errorf("A %d, B %d, C %d, D %d, want 45, 35, 20, 47", w.count(a), w.count(b), w.count(c), w.count(d))
	}
	if len(res.Counted) != 3 {
		t.Errorf("the apply counted %+v, want A's, B's and D's carries", res.Counted)
	}
	want := []string{fmt.Sprintf("%d@1|2|5", a), fmt.Sprintf("%d@1|6|8", b), fmt.Sprintf("%d@1|12|8", c),
		fmt.Sprintf("%d@1|9|-8", d)}
	if got := w.scopes(); !reflect.DeepEqual(got, want) {
		t.Errorf("the scopes are %q, want %q", got, want)
	}
}

// TestCutover_ASecondApplyOfTheCutoverRowAddsNothing: a cutover row at row 2
// carries cart X's 7 (40 to 47). The Edge's log goes back to row 1, so Core
// closes era 1 before row 2, and a cutover row of the same scope comes as row
// 1 of era 2. Era 1's row, at the close, is still the station's cutover, so
// Core takes the new one as a row, not a cutover: it adds nothing, and X stays
// 47.
func TestCutover_ASecondApplyOfTheCutoverRowAddsNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-second.line", "SECOND-SEAT")
	x := w.cart("PART-A")
	w.setCount(x, 40)
	w.scope(x, 1, 3, 0)
	carry := cutoverRow(t, stationlog.Carry{Bin: x, Epoch: 1, Seq: 5, Net: 7})
	applyCounting(t, db, w.station, w.page(1, "reading", json.RawMessage(`{"delta":1}`), stationlog.KindCutover, carry))
	if w.count(x) != 47 {
		t.Fatalf("after the first apply X counts %d, want 47", w.count(x))
	}
	ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 1})
	testutil.MustNoErr(t, err, "the heartbeat of a log that went back")
	if !ans.Closed || ans.Era != 2 {
		t.Fatalf("the heartbeat: %+v, want era 1 closed and era 2 named", ans)
	}
	res := applyCounting(t, db, w.station, w.page2(1, stationlog.KindCutover, carry))
	if res.Cutover != nil || len(res.Counted) != 0 {
		t.Errorf("the second apply took %+v and counted %+v, want no cutover taken and nothing counted", res.Cutover,
			res.Counted)
	}
	if w.count(x) != 47 {
		t.Errorf("after the second apply X counts %d, want 47", w.count(x))
	}
}

// declarations is cart's declarations, "op|count|station@era/anchor|edge", in
// write order; no anchor is "-".
func (w *judgedWorld) declarations(cart int64) []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT op || '|' || count || '|' || COALESCE(station_uid || '@' || era || '/' || anchor, '-')
		|| '|' || edge FROM bin_declarations WHERE bin_id = $1 ORDER BY id`, cart)
}

// claim makes the world's station claim its node, by a style claim of a
// process of its own.
func (w *judgedWorld) claim() {
	w.t.Helper()
	process := "PROC-" + w.node
	_, err := w.db.ReplacePlantClaimsFromStation(process, w.station,
		[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: process, StyleID: process + "-RUN", CoreNodeName: w.node,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A",
			UOPCapacity: 100}}, nil, 0)
	testutil.MustNoErr(w.t, err, "the station claims its node")
}

// standAt sets the node cart stands at (bins.node_id); 0 is none.
func (w *judgedWorld) standAt(cart, nodeID int64) {
	w.t.Helper()
	_, err := w.db.Exec(`UPDATE bins SET node_id = NULLIF($2, 0) WHERE id = $1`, cart, nodeID)
	testutil.MustNoErr(w.t, err, "stand the cart")
}

// TestCutover_EachCartIsDeclaredOnceAtTheCutoverAndFoldsToCoresCount: the
// station claims its node. Its cutover row (row 1) carries X (at the node,
// 40, -2 carried) and Z (at no node, 20, 4 carried); Y stands at the node,
// 30, carried nothing; W stands elsewhere, 10. X and Y are declared once at
// the cutover row (the station's own, the Edge's row), at 38 and 30; Z once
// with no anchor at 24; W not at all. Two draws on X above the cutover take
// it to 36, and each cart folds to Core's count. The page again declares
// nothing more.
func TestCutover_EachCartIsDeclaredOnceAtTheCutoverAndFoldsToCoresCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-declared.line", "DECLARED-SEAT")
	w.claim()
	x, y, z, wc := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	for cart, n := range map[int64]int{x: 40, y: 30, z: 20, wc: 10} {
		w.setCount(cart, n)
	}
	w.standAt(x, w.nodeID)
	w.standAt(y, w.nodeID)
	var elsewhere int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ('DECLARED-ELSEWHERE') RETURNING id`).Scan(&elsewhere),
		"another node")
	w.standAt(wc, elsewhere)
	w.scope(x, 1, 1, 0)
	w.scope(z, 1, 1, 0)
	w.arrive(4100, x, 0)
	page := w.page(1, stationlog.KindCutover, cutoverRow(t, stationlog.Carry{Bin: x, Epoch: 1, Seq: 3, Net: -2},
		stationlog.Carry{Bin: z, Epoch: 1, Seq: 3, Net: 4}), "draw", w.consumeDraw(x, 4100), "draw", w.consumeDraw(x, 4100))
	res := applyCounting(t, db, w.station, page)
	applyCounting(t, db, w.station, page)
	if res.Cutover == nil || !reflect.DeepEqual(res.Cutover.Declared, []int64{x, y, z}) {
		t.Errorf("the cutover declared %+v, want X, Y and Z (%d, %d, %d)", res.Cutover, x, y, z)
	}
	at := w.station + "@1/1|true"
	for cart, want := range map[int64][]string{x: {"cutover|38|" + at}, y: {"cutover|30|" + at}, z: {"cutover|24|-|false"},
		wc: {}} {
		if got := w.declarations(cart); !reflect.DeepEqual(got, want) {
			t.Errorf("cart %d's declarations are %q, want %q", cart, got, want)
		}
	}
	for cart, n := range map[int64]int{x: 36, y: 30, z: 24} {
		if f := w.fold(cart); w.count(cart) != n || f.Count != n {
			t.Errorf("cart %d counts %d and folds to %+v, want both %d", cart, w.count(cart), f, n)
		}
	}
}

// TestCutover_ADeclarationAtAnotherStationsCartKeepsItsCharges: cart X
// stands at station A's node, where A (born on the log) has taken two parts
// off it (40 to 38, A applied to row 2). Station B's cutover row carries X's
// -3 (B drew from it before X moved): 35, declared at A's applied row, not at
// B's cutover row. A's next two draws on X, in the same stay, count (33) and
// X folds to 33: B's declaration does not hide A's charges.
func TestCutover_ADeclarationAtAnotherStationsCartKeepsItsCharges(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	wa := newJudgedWorld(t, db, "edge-hides-a.line", "HIDES-A")
	wb := newJudgedWorld(t, db, "edge-hides-b.line", "HIDES-B")
	wa.claim()
	wb.claim()
	x := wa.cart("PART-A")
	wa.setCount(x, 40)
	wa.standAt(x, wa.nodeID)
	wa.arrive(4200, x, 0)
	applyCounting(t, db, wa.station, wa.page(1, wa.draws(2, x, 4200)...))
	wb.scope(x, 1, 2, 0)
	applyCounting(t, db, wb.station, wb.page(1, stationlog.KindCutover, cutoverRow(t,
		stationlog.Carry{Bin: x, Epoch: 1, Seq: 4, Net: -3})))
	if got, want := wb.declarations(x), []string{"cutover|35|" + wa.station + "@1/2|false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("X's declarations are %q, want %q: at A's applied row", got, want)
	}
	applyCounting(t, db, wa.station, wa.page(3, wa.draws(2, x, 4200)...))
	if f := wa.fold(x); wa.count(x) != 33 || f.Count != 33 {
		t.Errorf("X counts %d and folds to %+v, want both 33", wa.count(x), f)
	}
}

// TestDeclaration_ACountAtCoreWaitsForAPageApplyingBesideIt: cart X, 30,
// stands at the station's node while a page of rows 1-3 is applying,
// uncommitted. A count made at Core of X (25) waits for that page's commit
// before it reads the station's applied row, and is anchored at row 3, above
// the page's rows, not at row 0 below them.
func TestDeclaration_ACountAtCoreWaitsForAPageApplyingBesideIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-anchor.line", "ANCHOR-SEAT")
	w.claim()
	x := w.cart("PART-A")
	w.setCount(x, 30)
	w.standAt(x, w.nodeID)
	page := stationlog.DecodePage(w.station, wirePage(t, 1, 1, 3))
	inside, release, applied := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := db.ApplyLogPage(page, func(*sql.Tx) error {
			close(inside)
			<-release
			return nil
		})
		applied <- err
	}()
	<-inside
	declared := make(chan error, 1)
	go func() {
		tx, err := db.Begin()
		if err != nil {
			declared <- err
			return
		}
		defer tx.Rollback()
		before := 30
		if _, err := tx.Exec(`UPDATE bins SET uop_remaining = 25 WHERE id = $1`, x); err != nil {
			declared <- err
			return
		}
		if err := audit.AppendBinUOP(tx, x, &before, 25, audit.OpCycleCount, "test", nil, "PART-A", "test",
			audit.BinUOPContext{}); err != nil {
			declared <- err
			return
		}
		declared <- tx.Commit()
	}()
	waited, done := false, false
	for deadline := time.Now().Add(5 * time.Second); !waited && !done && time.Now().Before(deadline); {
		select {
		case err := <-declared:
			testutil.MustNoErr(t, err, "the count at Core")
			done = true
			continue
		default:
		}
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n), "the waiting backends")
		waited = n > 0
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	testutil.MustNoErr(t, <-applied, "the page")
	if !done {
		testutil.MustNoErr(t, <-declared, "the count at Core")
	}
	if !waited {
		t.Errorf("the count at Core did not wait for the page applying beside it")
	}
	if got, want := w.declarations(x), []string{"cycle_count|25|" + w.station + "@1/3|false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("X's declarations are %q, want %q: anchored above the page's rows", got, want)
	}
}

// TestCorrection_OneMovedBetweenTheDueReadAndTheMarkIsDueAgain: cart B,
// declared 30, is at the seat; a page charges B a catch-up (B the one cart
// that arrived in its stretch) and a draw stands on B, so B's count correction
// is 28 as of row 2. The sender reads it due; before it marks what it read, a
// second such page moves the correction in place to 26 as of row 4. The mark
// of the 28 it read leaves the row unmarked, so it is due again with its new
// count, 26 as of row 4; that read, marked, is not due again. Re-based from
// flagged catch-ups (29, then 28) by the final-fixes brief's step 4.
func TestCorrection_OneMovedBetweenTheDueReadAndTheMarkIsDueAgain(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-moved-mark.line", "MOVED-MARK")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 30, audit.OpSetForProduction, 0)
	w.arrive(2601, x, 0)
	w.lift(2602, x, 0)
	w.arrive(2603, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.catchUpDraw(b, 2603, 2602), "draw", w.consumeDraw(b, 2603)))
	read, err := db.DueLogCorrections(w.station)
	testutil.MustNoErr(t, err, "the due read")
	if len(read) != 1 || read[0].Count == nil || *read[0].Count != 28 || read[0].AsOf != 2 {
		t.Fatalf("the due read: %+v, want B's 28 as of row 2", read)
	}
	apply(t, db, w.station, w.page(3, "draw", w.catchUpDraw(b, 2603, 2602), "draw", w.consumeDraw(b, 2603)))
	testutil.MustNoErr(t, db.MarkLogCorrectionsSent(w.station, read), "the mark of what was read")
	if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|26@1|4", b)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("moved to 26 as of row 4 between the read and the mark: due %q, want %q", got, want)
	}
	read, err = db.DueLogCorrections(w.station)
	testutil.MustNoErr(t, err, "the second due read")
	testutil.MustNoErr(t, db.MarkLogCorrectionsSent(w.station, read), "the mark of the second read")
	if got := dueOnly(w); len(got) != 0 {
		t.Errorf("after 26 as of row 4 was read and marked: due %q, want none", got)
	}
}

// TestCorrection_ACorrectionMovedDuringASendIsSentAgain: cart B, declared 30,
// is at the seat; a page charges B a catch-up (B the one cart that arrived in
// its stretch) and a draw stands on B, so B's count correction is 28 as of row
// 2 (29 before the final-fixes brief's step 4 charged the catch-up). A send
// whose write fails sends and marks none. A send
// (store.DB.SendLogCorrections) writes the 28; before it marks it, a count
// made at Core moves the row in place to 25 as of row 2
// (helpers.WriteCorrectionTx). The send marks what it wrote, so the row stays
// due and the next send writes the 25; a third writes none.
func TestCorrection_ACorrectionMovedDuringASendIsSentAgain(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-moved-send.line", "MOVED-SEND")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 30, audit.OpSetForProduction, 0)
	w.arrive(2701, x, 0)
	w.lift(2702, x, 0)
	w.arrive(2703, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.catchUpDraw(b, 2703, 2702), "draw", w.consumeDraw(b, 2703)))
	failed := errors.New("the outbox went away")
	if _, err := db.SendLogCorrections(w.station, func(*sql.Tx, stationlog.DueCorrection) error {
		return failed
	}); !errors.Is(err, failed) {
		t.Fatalf("a send whose write failed: %v, want its failure", err)
	}
	if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|28@1|2", b)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a send whose write failed: due %q, want %q", got, want)
	}
	var wrote []string
	send := func(move bool) {
		t.Helper()
		_, err := db.SendLogCorrections(w.station, func(_ *sql.Tx, c stationlog.DueCorrection) error {
			wrote = append(wrote, fmt.Sprintf("%d@%d|%d", *c.Count, c.AsOfEra, c.AsOf))
			if !move {
				return nil
			}
			n := 25
			return helpers.WriteCorrectionTx(db.DB, helpers.Correction{Station: w.station, Node: w.node,
				Kind: helpers.CorrectionCount, Cart: b, Count: &n, AsOfEra: 1, AsOf: 2, Cause: "a count made at Core",
				State: helpers.CorrectionHeld})
		})
		testutil.MustNoErr(t, err, "a send")
	}
	send(true)
	if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|25@1|2", b)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("moved to 25 while the send wrote the 28: due %q, want %q", got, want)
	}
	send(false)
	send(false)
	if got := dueOnly(w); len(got) != 0 {
		t.Errorf("after the 25 was sent: due %q, want none", got)
	}
	if want := []string{"28@1|2", "25@1|2"}; !reflect.DeepEqual(wrote, want) {
		t.Errorf("the sends wrote %q, want %q: each count once, in order", wrote, want)
	}
}

// TestCorrection_AnEraCloseWaitsForASend: B's count correction, 28 as of row
// 2 (a catch-up charged to B and a draw on it, from 30), is due. While a send writes it, the Edge's heartbeat names a log that
// went back to row 1, which closes era 1 before row 2, at the correction's
// row. The close waits for the send: the correction goes while its row still
// counts, and the close lands after it, in the order the station is told them.
func TestCorrection_AnEraCloseWaitsForASend(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-close-send.line", "CLOSE-SEND")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	w.declare(b, 30, audit.OpSetForProduction, 0)
	w.arrive(2801, x, 0)
	w.lift(2802, x, 0)
	w.arrive(2803, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.catchUpDraw(b, 2803, 2802), "draw", w.consumeDraw(b, 2803)))
	type closed struct {
		ans stationlog.Answer
		err error
	}
	done := make(chan closed, 1)
	during := false
	sent, err := db.SendLogCorrections(w.station, func(*sql.Tx, stationlog.DueCorrection) error {
		go func() {
			ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 1})
			done <- closed{ans, err}
		}()
		select {
		case <-done:
			during = true
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	})
	testutil.MustNoErr(t, err, "the send")
	if during {
		t.Fatal("the era closed at the correction's row while the send was writing it")
	}
	if len(sent) != 1 || sent[0].AsOf != 2 {
		t.Errorf("the send sent %+v, want B's 29 as of row 2", sent)
	}
	select {
	case c := <-done:
		testutil.MustNoErr(t, c.err, "the heartbeat of a log that went back")
		if !c.ans.Closed || c.ans.Rekey == nil || c.ans.Rekey.From != 2 {
			t.Errorf("the heartbeat after the send: %+v, want era 1 closed before row 2", c.ans)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the heartbeat did not answer after the send")
	}
}

// TestSeatDisagreements_AnEmptySeatWhereCoreHoldsABin: cart C stands at the
// node (Core's arrival, stamp 1900) while the station's seat holds no cart
// and draws with none, told 1900: each draw is row 4, flagged, and the seat
// is one open disagreement, none against C with C's label and part, however
// many draws flag it. Core's own count at the seat leaves it open and a
// person's count closes it; a draw standing on C, once the station is told
// of C's landing, closes it too. A seat whose row-4 draws stand (another
// style's part runs, so no cart takes them) keeps its correction unlisted.
func TestSeatDisagreements_AnEmptySeatWhereCoreHoldsABin(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	empty := func(name string, stamp int64) (*judgedWorld, int64) {
		t.Helper()
		w := newJudgedWorld(t, db, "edge-empty-"+name+".line", "EMPTY-"+strings.ToUpper(name))
		c := w.cart("PART-A")
		_, err := db.Exec(`UPDATE bins SET label = $2 WHERE id = $1`, c, "CART-"+strings.ToUpper(name))
		testutil.MustNoErr(t, err, "label C")
		w.arrive(stamp, c, 0)
		return w, c
	}
	// listed is w's open disagreements, "node|seat|the seat's cart>Core's
	// cart|Core's label|Core's part".
	listed := func(w *judgedWorld) []string {
		t.Helper()
		all, err := stationlog.OpenSeatDisagreements(db.DB)
		testutil.MustNoErr(t, err, "the open seat disagreements")
		got := []string{}
		for _, d := range all {
			if d.Station == w.station {
				got = append(got, fmt.Sprintf("%s|%d|%d>%d|%s|%s", d.Node, d.Seat, d.SeatCart, d.Cart, d.CartLabel, d.CartPart))
			}
		}
		return got
	}
	judged := func(w *judgedWorld, want string) {
		t.Helper()
		for _, v := range w.verdicts() {
			if f := strings.Split(v, "|"); f[1] == "draw" && f[2]+"|"+f[3] != want {
				t.Fatalf("%s: verdict %q, want row and verdict %s", w.station, v, want)
			}
		}
	}

	w, c := empty("count", 1900)
	apply(t, db, w.station, w.page(1, w.draws(3, 0, 1900)...))
	judged(w, "4|flagged")
	open := []string{fmt.Sprintf("EMPTY-COUNT|11|0>%d|CART-COUNT|PART-A", c)}
	if got := listed(w); !reflect.DeepEqual(got, open) {
		t.Fatalf("three draws with no cart where Core holds C: %q, want %q", got, open)
	}
	apply(t, db, w.station, w.page(4, "count", w.countRow(11, c, "core", "core")))
	if got := listed(w); !reflect.DeepEqual(got, open) {
		t.Fatalf("Core's own count at the seat: %q, want it still open: %q", got, open)
	}
	apply(t, db, w.station, w.page(5, "count", w.countRow(11, c, "fenced", "SYN-PERSON")))
	if got := listed(w); len(got) != 0 {
		t.Errorf("a person's count at the seat: %q, want none open", got)
	}

	v, d := empty("told", 1910)
	apply(t, db, v.station, v.page(1, v.draws(2, 0, 1910)...))
	if got := listed(v); len(got) != 1 {
		t.Fatalf("two draws with no cart where Core holds C: %q, want one open", got)
	}
	apply(t, db, v.station, v.page(3, "told", v.told("landing", 1910, d), "draw", v.consumeDraw(d, 1910)))
	if got := listed(v); len(got) != 0 {
		t.Errorf("a draw stood on C at the seat: %q, want none open", got)
	}

	x, e := empty("wrong", 1920)
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, PLCPart: protocol.PLCPartOther}
	other, err := json.Marshal(map[string]any{"seat": 11, "node": x.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": 0, "told": 1920})
	testutil.MustNoErr(t, err, "a draw of another style's part")
	apply(t, db, x.station, x.page(1, "draw", json.RawMessage(other), "draw", json.RawMessage(other)))
	judged(x, "4|stands")
	if got, want := x.seatRows(), []string{fmt.Sprintf("0>%d@1|2", e)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("two standing row-4 draws: seat corrections %q, want %q", got, want)
	}
	if got := listed(x); len(got) != 0 {
		t.Errorf("row-4 draws that stand where Core holds C: %q, want none listed", got)
	}
}

// madeAt is a draw row of one part at the consuming seat made by the reading
// row id: the draw p.draw writes, naming its reading.
func (p *drawsPlant) madeAt(reading int64) protocol.LogRow {
	p.t.Helper()
	r := p.draw(drawsIn, 11, protocol.ClaimRoleConsume)
	body := map[string]any{}
	testutil.MustNoErr(p.t, json.Unmarshal(r.Body, &body), "the draw's body")
	body["reading"] = reading
	b, err := json.Marshal(body)
	testutil.MustNoErr(p.t, err, "a draw made by a reading")
	r.Body = b
	p.count[drawsIn]--
	return r
}

// TestDraws_ALogStrokeIsMadeAtItsReading: a stroke on a station's log is made
// at its reading's own at, on the Edge's clock, and applied when Core applied
// its page (stationlog.DrawsSQL's at and applied_at); a row no reading made
// (a capture) is made at its apply. Two strokes in one page keep their own
// times, and a page sent after an outage puts its strokes at their readings,
// not at one instant: cycle time reads them there (audit.ListCycleEvents).
func TestDraws_ALogStrokeIsMadeAtItsReading(t *testing.T) {
	t.Parallel()
	base := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	p := scriptDraws(t, 0, true, base)
	reading := func(at time.Time) protocol.LogRow {
		return protocol.LogRow{Kind: protocol.LogKindReading,
			Body: json.RawMessage(`{"delta":1,"at":"` + at.Format(protocol.LogTimeLayout) + `"}`)}
	}
	stamp := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }
	want := []string{}
	for _, c := range rows(t, p.db, `SELECT id || '|' || to_char(applied_at AT TIME ZONE 'UTC',
		'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM station_log WHERE station_uid = $1 AND era = 1 AND kind = $2 ORDER BY id`,
		drawsStation, stationlog.KindCapture) {
		id, at, _ := strings.Cut(c, "|")
		want = append(want, id+"|capture_reduction|"+at+"|"+at)
	}
	made := []time.Time{}
	page := func(applied time.Time, at ...time.Time) {
		rs := []protocol.LogRow{}
		for i, a := range at {
			id := p.next + int64(2*i)
			rs = append(rs, reading(a), p.madeAt(id))
			want = append(want, fmt.Sprintf("%d|consume_tick|%s|%s", id+1, stamp(applied), stamp(a)))
			made = append(made, a)
		}
		p.page(applied, rs...)
	}
	one := p.clock.Add(10 * time.Second)
	page(p.tick(), one, one.Add(25*time.Second))
	down := p.clock
	page(down.Add(40*time.Minute), down.Add(5*time.Minute), down.Add(15*time.Minute), down.Add(25*time.Minute))
	events, _, err := audit.ListCycleEvents(p.db.DB, p.start, 0)
	testutil.MustNoErr(t, err, "cycle time's events")
	gotAt := []string{}
	for _, e := range events {
		if e.Direction == domain.CycleDirectionConsume {
			gotAt = append(gotAt, stamp(e.At))
		}
	}
	wantAt := []string{}
	for _, a := range made {
		wantAt = append(wantAt, stamp(a))
	}
	if !reflect.DeepEqual(gotAt, wantAt) {
		t.Errorf("cycle time reads the log's consume strokes at %q, want each at its reading %q: two in one page "+
			"apart, and the outage's page over the outage", gotAt, wantAt)
	}
	sort.Strings(want)
	got := rows(t, p.db, `SELECT d.id || '|' || d.reason || '|' ||
		to_char(d.applied_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') || '|' ||
		to_char(d.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM (`+stationlog.DrawsSQL()+`) d WHERE d.station_uid = $1 AND d.era = 1`, drawsStation)
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the log's strokes, id|reason|applied|made, are %q, want %q: each draw made at its reading's at, "+
			"a capture at its apply", got, want)
	}
}

// TestLogHeartbeat_ACloseRecordsTheEraItMovedTheStationInto: a close records
// the era it moved the station into and the highest count declared before
// it. A file that went back in the station's own era 1 closes it, moving the
// station to era 2; one that went back in era 1 below Core's era 2, which
// Core holds open (answerBelow), closes era 1 and moves the station to era
// 3. An era Core only left open records neither.
func TestLogHeartbeat_ACloseRecordsTheEraItMovedTheStationInto(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-close-next.line", "CLOSE-NEXT-SEAT")
	a := w.cart("PART-A")
	w.declare(a, 40, audit.OpSetForProduction, 0)
	start := json.RawMessage(`{"mark":"m-a"}`)
	apply(t, db, w.station, w.page(1, protocol.LogKindStart, start, "reading", json.RawMessage(`{"delta":1}`),
		"reading", json.RawMessage(`{"delta":1}`)))
	declared := rows(t, db, `SELECT max(id)::text FROM bin_declarations`)[0]
	_, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 1,
		Starts: []protocol.LogStart{{ID: 1, Mark: "m-a"}}})
	testutil.MustNoErr(t, err, "the heartbeat of a file that went back")
	w.declare(a, 30, audit.OpCycleCount, 0)
	below := newJudgedWorld(t, db, "edge-close-below.line", "CLOSE-BELOW-SEAT")
	apply(t, db, below.station, below.page(1, protocol.LogKindStart, start, "reading", json.RawMessage(`{"delta":1}`)))
	_, err = db.Exec(`UPDATE station_log_applied SET era = 2, applied_id = 0 WHERE station_uid = $1`, below.station)
	testutil.MustNoErr(t, err, "a Core a wrong era ahead")
	for _, h := range []protocol.LogHead{
		{Era: 1, Head: 2, Starts: []protocol.LogStart{{ID: 1, Mark: "m-a"}}},
		{Era: 1, Head: 2, Starts: []protocol.LogStart{{ID: 1, Mark: "m-a"}, {ID: 2, Mark: "m-b"}}},
	} {
		_, err := db.AnswerLogHeartbeat(below.station, h)
		testutil.MustNoErr(t, err, "a heartbeat below Core's era")
	}
	after := rows(t, db, `SELECT max(id)::text FROM bin_declarations`)[0]
	got := rows(t, db, `SELECT station_uid || '|' || era || '|' || COALESCE(closed_before::text, '-') || '|' ||
		COALESCE(next_era::text, '-') || '|' || COALESCE(declared_through::text, '-')
		FROM station_log_eras WHERE station_uid IN ($1, $2) ORDER BY station_uid, era`, w.station, below.station)
	want := []string{
		below.station + "|1|2|3|" + after,
		below.station + "|2|-|-|-",
		w.station + "|1|2|2|" + declared,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the eras Core left, station|era|closed before|next era|declared through, are %q, want %q", got, want)
	}
}

// edgeRun is a station's log as the Edge writes it, for one consume seat (11)
// at a judgedWorld's node counted at reporting point 7 (shingo-edge's
// engine/station_log.go writeStartRow, then engine/count_tx.go countRead: its
// reading row, then the seat's draw naming it, a catch-up's carrying its
// catch_up and told_before; bodies as store/stationlog/bodies.go's Reading and
// Draw). A restore takes the file back to a backup; a re-key moves the rows
// from a point into the next era as ids 1, 2, ..., bodies unchanged
// (store/stationlog/ship.go, Rekey), so a moved draw names its reading's id
// before the move.
type edgeRun struct {
	w     *judgedWorld
	era   int64
	file  []protocol.LogRow // the era's rows, id i+1 at index i
	value int64             // the counter's last counted value
	cart  int64             // the seat's cart, 0 for none
	told  int64             // the seat's told stamp
	at    time.Time
}

// newEdgeRun is a station's era-1 log at w's seat, holding cart at told
// stamp told, its counter at 1000.
func newEdgeRun(w *judgedWorld, cart, told int64) *edgeRun {
	return &edgeRun{w: w, era: 1, value: 1000, cart: cart, told: told,
		at: time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)}
}

// add writes a row of kind and body at the era's next id, and returns it.
func (e *edgeRun) add(kind string, body map[string]any) int64 {
	e.w.t.Helper()
	b, err := json.Marshal(body)
	testutil.MustNoErr(e.w.t, err, "a row's body")
	id := int64(len(e.file)) + 1
	e.file = append(e.file, protocol.LogRow{ID: id, Kind: kind, Body: b})
	return id
}

// stamp is the next row's time, a second after the last.
func (e *edgeRun) stamp() string {
	e.at = e.at.Add(time.Second)
	return e.at.Format(protocol.LogTimeLayout)
}

// start writes a start row with mark.
func (e *edgeRun) start(mark string) int64 {
	return e.add(protocol.LogKindStart, map[string]any{"mark": mark, "at": e.stamp()})
}

// read writes a counted read of the counter at value: its reading row (delta
// the strokes since the last read, or value itself after a reset) and, for
// strokes, the seat's draw of them. toldBefore is a catch-up's told stamp
// from before its stop.
func (e *edgeRun) read(value int64, anomaly, catchUp string, toldBefore int64) (reading, draw int64) {
	delta := value - e.value
	if anomaly == "reset" {
		delta = value
	}
	e.value = value
	r := map[string]any{"process": 1, "point": 7, "style": 1, "value": value, "delta": delta, "at": e.stamp()}
	if anomaly != "" {
		r["anomaly"] = anomaly
	}
	if catchUp != "" {
		r["catch_up"] = catchUp
	}
	reading = e.add(protocol.LogKindReading, r)
	if delta <= 0 {
		return reading, 0
	}
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: int(delta), CartPresent: e.cart != 0, CartPart: "PART-A", CartPartRecorded: e.cart != 0, Count: 10}
	d := map[string]any{"reading": reading, "seat": 11, "node": e.w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": e.cart, "told": e.told, "after": map[string]any{"cart": e.cart, "count": 10}}
	if catchUp != "" {
		d["catch_up"], d["told_before"] = catchUp, toldBefore
	}
	return reading, e.add(protocol.LogKindDraw, d)
}

// stroke is an ordinary counted read of n strokes.
func (e *edgeRun) stroke(n int64) int64 {
	_, d := e.read(e.value+n, "", "", 0)
	return d
}

// word writes a cart word at the node (shingo-edge stationlog's Told): a
// landing binds cart at placement stamp stamp, a pickup ends the seat's cart.
func (e *edgeRun) word(word string, stamp, cart int64) int64 {
	if word == "landing" {
		e.cart, e.told = cart, stamp
	} else {
		e.cart, e.told = 0, stamp
	}
	return e.add(stationlog.KindTold, map[string]any{"word": word, "node": e.w.node, "stamp": stamp, "cart": cart})
}

// elsewhere is a counted read of another point (8), at a process with no
// seat counted there: a reading row and no draw.
func (e *edgeRun) elsewhere() int64 {
	return e.add(protocol.LogKindReading, map[string]any{"process": 2, "point": 8, "style": 1, "value": 5, "delta": 1,
		"at": e.stamp()})
}

// ship is the era's rows from id from on, as a wire page.
func (e *edgeRun) ship(from int64) protocol.LogPage {
	e.w.t.Helper()
	p := protocol.LogPage{Era: e.era, First: from}
	for _, r := range e.file[from-1:] {
		p.Rows = append(p.Rows, rowJSON(e.w.t, r))
	}
	return p
}

// head is the heartbeat's log: the era, its head and every start row in it.
func (e *edgeRun) head() protocol.LogHead {
	h := protocol.LogHead{Era: e.era, Head: int64(len(e.file))}
	for _, r := range e.file {
		if r.Kind == protocol.LogKindStart {
			var b protocol.LogStartBody
			testutil.MustNoErr(e.w.t, json.Unmarshal(r.Body, &b), "a start row's body")
			h.Starts = append(h.Starts, protocol.LogStart{ID: r.ID, Mark: b.Mark})
		}
	}
	return h
}

// edgeBackup is a backup of the Edge's file and seat, to restore.
type edgeBackup struct {
	file              []protocol.LogRow
	value, cart, told int64
}

// backup is the Edge's file and seat as they stand.
func (e *edgeRun) backup() edgeBackup {
	return edgeBackup{file: slices.Clone(e.file), value: e.value, cart: e.cart, told: e.told}
}

// restore takes the file, the counter's last counted value and the seat back
// to b, as a Pi restored from a backup starts.
func (e *edgeRun) restore(b edgeBackup) {
	e.file, e.value, e.cart, e.told = slices.Clone(b.file), b.value, b.cart, b.told
}

// rekey moves the era's rows from id from on into the next era, as ids 1,
// 2, ..., bodies unchanged (Rekey).
func (e *edgeRun) rekey(from int64) {
	moved := e.file[from-1:]
	e.era, e.file = e.era+1, nil
	for i, r := range moved {
		e.file = append(e.file, protocol.LogRow{ID: int64(i + 1), Kind: r.Kind, Body: r.Body})
	}
}

// restoredRun is a station born on its log, counting from it, whose Pi is
// restored from a backup after Core applied lost rows: era 1 holds a start,
// before strokes on cart A (declared 40 at Core), the backup, then a reading
// at a process with no seat and lost strokes, all applied. The restored Pi
// starts at the backup's head (a start row with a new mark), its counter now
// past the lost strokes by gap more, so its first counted read is a "start"
// catch-up of lost+gap strokes, drawn on the backup's cart; its heartbeat
// closes era 1 before the new start row (from), the Edge re-keys from there
// into era 2, and ships it. before is each of carts' count before the close.
type restoredRun struct {
	*edgeRun
	a       int64
	carts   []int64
	backed  edgeBackup
	before  map[int64]int
	from    int64
	ans     stationlog.Answer
	catchUp struct{ reading, draw int64 }
}

// restoreCase is how a restoredRun goes: A's placement stamp, the strokes
// before the backup, those lost and the gap more made while the Pi was down;
// reset, when not 0, the counter's value after a PLC reset below the restored
// count, so the catch-up reads anomaly "reset"; lostWindow writes more rows
// the backup loses, and atCore is what Core does with them before the close.
type restoreCase struct {
	name                     string
	stamp, before, lost, gap int64
	reset                    int64
	lostWindow, atCore       func(r *restoredRun)
	beforeHeartbeat          func(r *restoredRun) // rows after the catch-up the re-key moves
}

func newRestoredRun(t *testing.T, db *store.DB, c restoreCase) *restoredRun {
	t.Helper()
	w := newJudgedWorld(t, db, "edge-"+c.name+".line", strings.ToUpper(c.name)+"-SEAT")
	a := w.cart("PART-A")
	w.setCount(a, 40)
	w.declare(a, 40, audit.OpSetForProduction, 0)
	w.arrive(c.stamp, a, 0)
	r := &restoredRun{edgeRun: newEdgeRun(w, a, c.stamp), a: a, carts: []int64{a}}
	r.start("m-1")
	for range c.before {
		r.stroke(1)
	}
	r.backed = r.backup()
	r.elsewhere()
	for range c.lost {
		r.stroke(1)
	}
	if c.lostWindow != nil {
		c.lostWindow(r)
	}
	applyCounting(t, db, w.station, r.ship(1))
	if c.atCore != nil {
		c.atCore(r)
	}
	r.before = map[int64]int{}
	for _, cart := range r.carts {
		r.before[cart] = w.count(cart)
	}
	now := r.value + c.gap
	r.restore(r.backed)
	r.from = r.start("m-2")
	if c.reset != 0 {
		r.catchUp.reading, r.catchUp.draw = r.read(c.reset, "reset", "start", r.told)
	} else {
		r.catchUp.reading, r.catchUp.draw = r.read(now, "", "start", r.told)
	}
	if c.beforeHeartbeat != nil {
		c.beforeHeartbeat(r)
	}
	var err error
	r.ans, err = db.AnswerLogHeartbeat(w.station, r.head())
	testutil.MustNoErr(t, err, "the restored Pi's heartbeat")
	if !r.ans.Closed || r.ans.Rekey == nil || r.ans.Rekey.From != r.from || r.ans.Era != 2 {
		t.Fatalf("%s: the restored Pi's heartbeat %+v, want era 1 closed before row %d and era 2 named", c.name, r.ans,
			r.from)
	}
	r.rekey(r.from)
	r.catchUp.reading, r.catchUp.draw = r.catchUp.reading-r.from+1, r.catchUp.draw-r.from+1
	return r
}

// marks is the station's rows judged first since a close, "era|id".
func (w *judgedWorld) marks() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT era || '|' || id FROM station_log_first_since_close WHERE station_uid = $1
		ORDER BY era, id`, w.station)
}

// eraVerdicts is the station's verdicts of era, as verdicts reads them, with
// Core's count after each ("-" for none) last.
func (w *judgedWorld) eraVerdicts(era int64) []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT id || '|' || kind || '|' || COALESCE(m6_row::text, '-') || '|' || verdict || '|' ||
		COALESCE(cart::text, '-') || '|' || parts || '|' || COALESCE(rule_agrees::text, '-') || '|' || reason || '|' ||
		COALESCE(core_count::text, '-')
		FROM station_log_verdicts WHERE station_uid = $1 AND era = $2 ORDER BY id`, w.station, era)
}

// TestRestore_TheFirstCountSinceACloseIsFlaggedAndCountsNothing: A counts
// 38 less the lost strokes at the close (restoredRun). The restored Pi's era-2
// page marks its catch-up's reading and draw; the draw is flagged (m6_row 9)
// with its parts kept, -(lost+2), and counts nothing. As it charged A, still
// at the node, Core keeps a count correction of A to its fold as of the
// page's last row, which should put the Edge's seat on Core's count once
// sent (nothing sends one yet). An ordinary stroke after it stands and
// counts. Banded: lost 0, 1, 5 and 25.
func TestRestore_TheFirstCountSinceACloseIsFlaggedAndCountsNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, lost := range []int64{0, 1, 5, 25} {
		r := newRestoredRun(t, db, restoreCase{name: fmt.Sprintf("restored-%d", lost), stamp: 4000 + 100*int64(i),
			before: 2, lost: lost, gap: 2})
		w, a := r.w, r.a
		if got, want := r.before[a], 38-int(lost); got != want {
			t.Fatalf("lost %d: A counts %d before the close, want %d", lost, got, want)
		}
		applyCounting(t, db, w.station, r.ship(1))
		if got := w.count(a); got != r.before[a] {
			t.Errorf("lost %d: A counts %d after the catch-up, want %d, its count at the close", lost, got, r.before[a])
		}
		wantMarks := []string{fmt.Sprintf("2|%d", r.catchUp.reading), fmt.Sprintf("2|%d", r.catchUp.draw)}
		if got := w.marks(); !reflect.DeepEqual(got, wantMarks) {
			t.Errorf("lost %d: rows marked first since the close %q, want the catch-up's reading and draw %q", lost, got, wantMarks)
		}
		wantVerdicts := []string{fmt.Sprintf("%d|draw|9|flagged|%d|%d|true|the first count of its counter after the "+
			"station's era closed|-", r.catchUp.draw, a, -(lost + 2))}
		if got := w.eraVerdicts(2); !reflect.DeepEqual(got, wantVerdicts) {
			t.Errorf("lost %d: era 2's verdicts %q, want %q", lost, got, wantVerdicts)
		}
		if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|%d@2|%d", a, r.before[a], r.catchUp.draw)}; !reflect.DeepEqual(got, want) {
			t.Errorf("lost %d: corrections due %q, want A's count at Core as of the catch-up %q", lost, got, want)
		}
		next := int64(len(r.file)) + 1
		d := r.stroke(1)
		applyCounting(t, db, w.station, r.ship(next))
		if got, want := w.count(a), r.before[a]-1; got != want {
			t.Errorf("lost %d: A counts %d after an ordinary stroke, want %d", lost, got, want)
		}
		if got := w.eraVerdicts(2); len(got) != 2 || got[1] != fmt.Sprintf("%d|draw|3|stands|%d|-1|-||%d", d, a, r.before[a]-1) {
			t.Errorf("lost %d: era 2's verdicts %q, want the ordinary stroke standing on A at row 3", lost, got)
		}
	}
}

// TestRestore_OnlyAStartsCatchUpInACloseNextEraIsMarked: a start's catch-up
// is marked only in the era a close moved the station into, for a counter
// with no earlier reading there. After a second start in that era, one whose
// counter counted since the close (point 7, station counter 9) is not marked,
// the table judging point 7's (row 3, standing on the seat's cart, counted),
// and one whose counter had not (point 8, station counter 7, not point 7) is.
// Station counter 5 is caught up from one start three times, as a tag of it
// read later than the other is, on two pages: the first alone is marked. Not
// marked either: the catch-up after a restart whose file went back
// nowhere (era 1, nothing closed), and one in an era Core adopted, as an
// Edge's re-key of its own gap begins one (era 2 named above Core's era 1).
func TestRestore_OnlyAStartsCatchUpInACloseNextEraIsMarked(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	standing := func(draw, cart int64, parts, count int) string {
		return fmt.Sprintf("%d|draw|3|stands|%d|%d|-||%d", draw, cart, parts, count)
	}
	r := newRestoredRun(t, db, restoreCase{name: "second-start", stamp: 4000, before: 2, lost: 1, gap: 2})
	other := func(key string, id, value int64, catchUp string) int64 {
		b := map[string]any{"process": 2, key: id, "style": 1, "value": value, "delta": 1, "at": r.stamp()}
		if catchUp != "" {
			b["catch_up"] = catchUp
		}
		return r.add(protocol.LogKindReading, b)
	}
	counter5 := other("counter", 5, 10, "start")
	other("counter", 5, 22, "start")
	applyCounting(t, db, r.w.station, r.ship(1))
	next := int64(len(r.file)) + 1
	other("counter", 5, 31, "start")
	other("counter", 9, 50, "")
	r.start("m-3")
	_, again := r.read(r.value+3, "", "start", r.told)
	point8, counter7 := other("point", 8, 7, "start"), other("counter", 7, 20, "start")
	other("counter", 9, 52, "start")
	applyCounting(t, db, r.w.station, r.ship(next))
	want := []string{fmt.Sprintf("2|%d", r.catchUp.reading), fmt.Sprintf("2|%d", r.catchUp.draw),
		fmt.Sprintf("2|%d", counter5), fmt.Sprintf("2|%d", point8), fmt.Sprintf("2|%d", counter7)}
	if got := r.w.marks(); !reflect.DeepEqual(got, want) {
		t.Errorf("a second start in the close's next era: marked %q, want the first start's catch-up and the "+
			"first catch-ups of the counters with no reading since the close, station counters 5 and 7 and point 8 %q", got, want)
	}
	if got := r.w.eraVerdicts(2); len(got) != 2 || got[1] != standing(again, r.a, -3, r.before[r.a]-3) {
		t.Errorf("a second start in the close's next era: era 2's verdicts %q, want its catch-up standing on A", got)
	}

	restart := newJudgedWorld(t, db, "edge-restart.line", "RESTART-SEAT")
	a := restart.cart("PART-A")
	restart.setCount(a, 40)
	restart.declare(a, 40, audit.OpSetForProduction, 0)
	restart.arrive(5000, a, 0)
	e := newEdgeRun(restart, a, 5000)
	e.start("m-1")
	e.stroke(1)
	e.start("m-2")
	_, caught := e.read(e.value+2, "", "start", e.told)
	applyCounting(t, db, restart.station, e.ship(1))
	if got := restart.marks(); len(got) != 0 {
		t.Errorf("a restart that went back nowhere: marked %q, want none", got)
	}
	if got := restart.eraVerdicts(1); len(got) != 2 || got[1] != standing(caught, a, -2, 37) {
		t.Errorf("a restart that went back nowhere: era 1's verdicts %q, want its catch-up standing on A at 37", got)
	}

	adopted := newJudgedWorld(t, db, "edge-adopted.line", "ADOPTED-SEAT")
	b := adopted.cart("PART-A")
	adopted.setCount(b, 40)
	adopted.declare(b, 40, audit.OpSetForProduction, 0)
	adopted.arrive(6000, b, 0)
	adopted.toEra2()
	g := newEdgeRun(adopted, b, 6000)
	g.era = 2
	g.start("m-1")
	_, first := g.read(g.value+2, "", "start", g.told)
	applyCounting(t, db, adopted.station, g.ship(1))
	if got := adopted.marks(); len(got) != 0 {
		t.Errorf("an era Core adopted: marked %q, want none", got)
	}
	if got := adopted.eraVerdicts(2); len(got) != 1 || got[0] != standing(first, b, -2, 38) {
		t.Errorf("an era Core adopted: era 2's verdicts %q, want its catch-up standing on B at 38", got)
	}
}

// TestRestore_TheMarkIsOneStatementOnlyOnAPageCaughtUpFromAStart: the page
// apply writes the marks in one statement on a page with a row caught up from
// a start, whether or not it marks one, and in none on a page with no such
// row: the restored Pi's first era-2 page (it marks), an ordinary stroke
// after it, and a restart's catch-up in an era no close began (it marks
// nothing).
func TestRestore_TheMarkIsOneStatementOnlyOnAPageCaughtUpFromAStart(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "a counting database")
	t.Cleanup(func() { cdb.Close() })
	marks := func() int {
		n := 0
		for _, s := range counter.Statements() {
			if strings.Contains(s, "INSERT INTO station_log_first_since_close") {
				n++
			}
		}
		return n
	}
	r := newRestoredRun(t, db, restoreCase{name: "mark-cost", stamp: 4000, before: 2, lost: 1, gap: 2})
	counter.Reset()
	applyCounting(t, cdb, r.w.station, r.ship(1))
	if n := marks(); n != 1 || len(r.w.marks()) != 2 {
		t.Errorf("the restored Pi's first page wrote its marks in %d statements, want 1 marking 2 rows (marked %q)",
			n, r.w.marks())
	}
	next := int64(len(r.file)) + 1
	r.stroke(1)
	counter.Reset()
	applyCounting(t, cdb, r.w.station, r.ship(next))
	if n := marks(); n != 0 {
		t.Errorf("an ordinary stroke's page wrote marks in %d statements, want none:\n%s", n,
			testutil.StatementBreakdown(counter.Statements()))
	}
	next = int64(len(r.file)) + 1
	r.start("m-3")
	r.read(r.value+1, "", "start", r.told)
	counter.Reset()
	applyCounting(t, cdb, r.w.station, r.ship(next))
	if n := marks(); n != 1 || len(r.w.marks()) != 2 {
		t.Errorf("a later start's catch-up page wrote marks in %d statements, want 1 marking nothing (marked %q)",
			n, r.w.marks())
	}
}

// TestRestore_EachCaseKeepsCoresCountAndListsItsBinsUntilCounted: restores
// with 3 strokes lost and 2 made while down (restoredRun): (a) no cart moved;
// (b) A lifted and B landed in the lost window; (c) a RELEASE of A there, its
// capture and release rows above the close; (d) a person's count of A there;
// (e) a PLC counter reset below the restored count. In each, Core's counts
// stay as at the close; the catch-up's draw is flagged at m6_row 9 with its
// parts and counts nothing; the next stroke is judged by the table; each cart
// folds to its count; the close is named (EraCloses); and the carts it
// touched are listed (RestoredBins) until a person counts each after it, but
// not by a count anchored above the close and declared after it (d).
func TestRestore_EachCaseKeepsCoresCountAndListsItsBinsUntilCounted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	listed := func(r *restoredRun) []int64 {
		bins, err := stationlog.RestoredBins(db.DB, audit.OpCycleCount)
		testutil.MustNoErr(t, err, "the bins a close touched")
		out := []int64{}
		for _, b := range bins {
			if slices.Contains(r.carts, b.ID) {
				out = append(out, b.ID)
			}
		}
		return out
	}
	var release, counted int64
	cases := []struct {
		c     restoreCase
		parts int64  // the catch-up draw's parts
		next  string // the next stroke's verdict, "m6_row|verdict"
	}{
		{restoreCase{name: "case-a", stamp: 7000, before: 2, lost: 3, gap: 2}, -5, "3|stands"},
		{restoreCase{name: "case-b", stamp: 7100, before: 2, lost: 0, gap: 2, lostWindow: func(r *restoredRun) {
			b := r.w.cart("PART-A")
			r.w.setCount(b, 40)
			r.w.declare(b, 40, audit.OpSetForProduction, 0)
			r.carts = append(r.carts, b)
			r.w.lift(7101, r.a, 0)
			r.word("pickup", 7101, r.a)
			r.w.arrive(7102, b, 0)
			r.word("landing", 7102, b)
			for range 3 {
				r.stroke(1)
			}
		}}, -5, "8|flagged"},
		{restoreCase{name: "case-c", stamp: 7200, before: 2, lost: 3, gap: 2, lostWindow: func(r *restoredRun) {
			r.add(stationlog.KindCapture, map[string]any{"seat": 11, "node": r.w.node, "part": "PART-A", "parts": 4,
				"after": map[string]any{"cart": r.a, "count": 31, "told": r.told}})
			release = r.add("release", map[string]any{"seat": 11, "node": r.w.node, "cart": r.a, "count": 20,
				"settings": protocol.CountSettings{Role: protocol.ClaimRoleConsume}, "rule": protocol.CountRuleVersion,
				"after": map[string]any{"cart": r.a, "closed": true, "count": 20, "told": r.told}})
		}, atCore: func(r *restoredRun) {
			r.w.setCount(r.a, 20)
			r.w.declare(r.a, 20, audit.OpReleasedPartial, release)
		}}, -5, "3|stands"},
		{restoreCase{name: "case-d", stamp: 7300, before: 2, lost: 3, gap: 2, lostWindow: func(r *restoredRun) {
			counted = r.add("count", map[string]any{"seat": 11, "cart": r.a, "count": 30, "reason": "count",
				"after": map[string]any{"cart": r.a, "count": 30, "told": r.told}})
		}, atCore: func(r *restoredRun) {
			r.w.setCount(r.a, 30)
			r.w.declare(r.a, 30, audit.OpCycleCount, counted)
		}}, -5, "3|stands"},
		{restoreCase{name: "case-e", stamp: 7400, before: 2, lost: 3, gap: 2, reset: 3}, -3, "3|stands"},
	}
	for _, k := range cases {
		r := newRestoredRun(t, db, k.c)
		w, name := r.w, k.c.name
		applyCounting(t, db, w.station, r.ship(1))
		next := int64(len(r.file)) + 1
		r.stroke(1)
		applyCounting(t, db, w.station, r.ship(next))
		for _, cart := range r.carts {
			if f := w.fold(cart); f.Count != w.count(cart) {
				t.Errorf("%s: cart %d folds to %d and counts %d, want them equal", name, cart, f.Count, w.count(cart))
			}
		}
		if k.next != "3|stands" {
			for _, cart := range r.carts {
				if got := w.count(cart); got != r.before[cart] {
					t.Errorf("%s: cart %d counts %d, want %d, its count at the close", name, cart, got, r.before[cart])
				}
			}
		} else if got := w.count(r.a); got != r.before[r.a]-1 {
			t.Errorf("%s: A counts %d, want %d, its count at the close less the next stroke", name, got, r.before[r.a]-1)
		}
		got := w.eraVerdicts(2)
		catchUp := fmt.Sprintf("%d|draw|9|flagged|%d|%d|true|the first count of its counter after the station's era "+
			"closed|-", r.catchUp.draw, r.a, k.parts)
		if len(got) != 2 || got[0] != catchUp || !strings.HasPrefix(got[1], fmt.Sprintf("%d|draw|%s|", next+1, k.next)) {
			t.Errorf("%s: era 2's verdicts %q, want the catch-up %q, then the next stroke at %s", name, got, catchUp, k.next)
		}
		closes, err := stationlog.EraCloses(db.DB)
		testutil.MustNoErr(t, err, "the era closes")
		if c := closes[w.station]; len(c) != 1 || c[0].Era != 1 || c[0].ClosedBefore != r.from || c[0].ClosedAt.IsZero() {
			t.Errorf("%s: the closes named %+v, want era 1 closed before row %d", name, c, r.from)
		}
		if got := listed(r); !reflect.DeepEqual(got, r.carts) {
			t.Errorf("%s: the bins listed %v, want %v", name, got, r.carts)
		}
		if counted != 0 && name == "case-d" {
			w.declare(r.a, 30, audit.OpCycleCount, counted)
			if got := listed(r); !reflect.DeepEqual(got, r.carts) {
				t.Errorf("%s: after a count anchored above the close, declared after it, the bins listed %v, want %v",
					name, got, r.carts)
			}
		}
		for _, cart := range r.carts {
			w.declare(cart, 10, audit.OpCycleCount, 0)
		}
		if got := listed(r); len(got) != 0 {
			t.Errorf("%s: after a person counts them the bins listed %v, want none", name, got)
		}
	}
}

// TestDraws_AReKeyedStrokeIsMadeAtItsOwnReading: a stroke the restored Pi
// counted after its catch-up and before its heartbeat is moved into era 2 by
// the re-key, its draw's body still naming its reading's id from before the
// move (restoredRun). Core reads it made at its own reading's at, the nearest
// reading before it in its era, not at a row the stale id names or at its
// apply.
func TestDraws_AReKeyedStrokeIsMadeAtItsOwnReading(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newRestoredRun(t, db, restoreCase{name: "rekeyed-draw", stamp: 4500, before: 2, lost: 1, gap: 2,
		beforeHeartbeat: func(r *restoredRun) { r.stroke(1) }})
	draw, reading := r.file[len(r.file)-1], r.file[len(r.file)-2]
	var d struct {
		Reading int64 `json:"reading"`
	}
	var rd struct {
		At string `json:"at"`
	}
	testutil.MustNoErr(t, json.Unmarshal(draw.Body, &d), "the moved draw's body")
	testutil.MustNoErr(t, json.Unmarshal(reading.Body, &rd), "the moved reading's body")
	if draw.Kind != protocol.LogKindDraw || reading.Kind != protocol.LogKindReading || d.Reading == reading.ID {
		t.Fatalf("the moved stroke: draw %d (%s) names reading %d, its reading is %d (%s); want a draw naming its "+
			"reading's id from before the re-key", draw.ID, draw.Kind, d.Reading, reading.ID, reading.Kind)
	}
	madeAt, err := time.Parse(protocol.LogTimeLayout, rd.At)
	testutil.MustNoErr(t, err, "the reading's at")
	applyCounting(t, db, r.w.station, r.ship(1))
	got := rows(t, db, `SELECT d.id || '|' || to_char(d.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM (`+stationlog.DrawsSQL()+`) d WHERE d.station_uid = $1 AND d.era = 2 ORDER BY d.id`, r.w.station)
	want := []string{fmt.Sprintf("%d|%s", draw.ID, madeAt.UTC().Format(time.RFC3339))}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("era 2's strokes, id|made, are %q, want the moved stroke at its own reading's at %q", got, want)
	}
}

// TestRestore_ACatchUpsDrawOnALaterPageIsMarkedWithItsReading: the restored
// Pi's era-2 rows reach Core in two pages, split between the catch-up's
// reading and its draw (restoredRun). The reading is marked with the first
// page; the draw, on the second, is marked as its reading's, and flagged.
func TestRestore_ACatchUpsDrawOnALaterPageIsMarkedWithItsReading(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newRestoredRun(t, db, restoreCase{name: "split-page", stamp: 4800, before: 2, lost: 1, gap: 2})
	first := r.ship(1)
	first.Rows = first.Rows[:r.catchUp.reading]
	applyCounting(t, db, r.w.station, first)
	applyCounting(t, db, r.w.station, r.ship(r.catchUp.draw))
	want := []string{fmt.Sprintf("2|%d", r.catchUp.reading), fmt.Sprintf("2|%d", r.catchUp.draw)}
	if got := r.w.marks(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows marked first since the close %q, want the catch-up's reading and its draw %q", got, want)
	}
	verdict := fmt.Sprintf("%d|draw|9|flagged|%d|-3|true|the first count of its counter after the station's era "+
		"closed|-", r.catchUp.draw, r.a)
	if got := r.w.eraVerdicts(2); !reflect.DeepEqual(got, []string{verdict}) {
		t.Errorf("era 2's verdicts %q, want the catch-up's draw flagged %q", got, verdict)
	}
}

// TestCutover_ACutoverRowFromAPiRestoredBeforeItsUpgradeChangesNoCount: a
// station that sent bin deltas (cart X at 50, its scope applied -5)
// upgrades: its cutover row, row 2 behind a reading, carries X's net of -8,
// so X counts 47 and is declared there. Its Pi is then restored from a backup
// taken before the upgrade: the log goes back to row 1, Core closes era 1
// before row 2, and the upgrade, run again, writes a cutover row carrying the
// backup's older net, -6 (the Edge's v72Carried shape), as row 1 of era 2. It
// is not the station's cutover: the page takes no cutover and counts nothing,
// X stays 47 with its one declaration and folds to 47, and its scope stays -8.
func TestCutover_ACutoverRowFromAPiRestoredBeforeItsUpgradeChangesNoCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-restoredflip.line", "RESTOREDFLIP-SEAT")
	x := w.cart("PART-A")
	w.setCount(x, 50)
	w.scope(x, 1, 3, -5)
	applyCounting(t, db, w.station, w.page(1, "reading", json.RawMessage(`{"delta":1}`), stationlog.KindCutover,
		cutoverRow(t, stationlog.Carry{Bin: x, Epoch: 1, Seq: 6, Net: -8})))
	declared := w.declarations(x)
	if w.count(x) != 47 || len(declared) != 1 {
		t.Fatalf("after the upgrade X counts %d with declarations %q, want 47 with one", w.count(x), declared)
	}
	ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 1})
	testutil.MustNoErr(t, err, "the heartbeat of the restored Pi's log")
	if !ans.Closed || ans.Era != 2 {
		t.Fatalf("the heartbeat: %+v, want era 1 closed and era 2 named", ans)
	}
	res := applyCounting(t, db, w.station, w.page2(1, stationlog.KindCutover,
		cutoverRow(t, stationlog.Carry{Bin: x, Epoch: 1, Seq: 4, Net: -6})))
	if res.Cutover != nil || len(res.Counted) != 0 {
		t.Errorf("the restored Pi's cutover row was taken as %+v, counting %+v; want it a row, no cutover, nothing counted",
			res.Cutover, res.Counted)
	}
	if got := w.declarations(x); w.count(x) != 47 || !reflect.DeepEqual(got, declared) {
		t.Errorf("X counts %d with declarations %q, want 47 with %q: the stale carry moved Core's count", w.count(x), got,
			declared)
	}
	if f := w.fold(x); f.Count != 47 {
		t.Errorf("X folds to %+v, want 47", f)
	}
	if got, want := w.scopes(), []string{fmt.Sprintf("%d@1|6|-8", x)}; !reflect.DeepEqual(got, want) {
		t.Errorf("the scopes are %q, want %q", got, want)
	}
}

// TestApplyPage_APageOverlappingTheAppliedRowAppliesFromItsNewRows: cart A,
// counted 40, stands at the seat, and page 1-3, three draws on it, takes A to
// 37. A shipper whose cursor went back sends rows 2-6: draws 2 and 3 again,
// draws 4 and 5, and a row 6 that is not a log row. Rows 2 and 3 are held, so
// the page applies from row 4: draws 4 and 5 are stored, judged and counted
// once (A 35), row 6 is set aside, and the applied row is 6; rows 2 and 3 are
// neither judged nor counted again. The same page again is a repeat that
// counts nothing, and a page that leaves a gap (8-9) is refused and writes
// nothing.
func TestApplyPage_APageOverlappingTheAppliedRowAppliesFromItsNewRows(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-overlap.line", "OVERLAP-SEAT")
	a := w.cart("PART-A")
	w.setCount(a, 40)
	w.arrive(5600, a, 0)
	rs := w.draws(5, a, 5600)
	applyCounting(t, db, w.station, w.page(1, rs[:6]...))
	overlap := w.page(2, rs[2:]...)
	overlap.Rows = append(overlap.Rows, json.RawMessage(`{"id":"bad"}`))
	res := applyCounting(t, db, w.station, overlap)
	var counted []int64
	for _, c := range res.Counted {
		counted = append(counted, c.ID)
	}
	if res.Outcome != stationlog.Stored || res.Applied != 6 || !reflect.DeepEqual(res.Stored, []int64{4, 5}) ||
		len(res.Aside) != 1 || res.Aside[0].ID != 6 || !reflect.DeepEqual(counted, []int64{4, 5}) {
		t.Fatalf("page 2-6 over the applied row 3: %+v, counting rows %v; want stored to row 6 from row 4, rows 4-5 "+
			"stored and counted, row 6 set aside", res, counted)
	}
	want := []string{"1|39", "2|38", "3|37", "4|36", "5|35"}
	if got := w.coreCounts(); w.count(a) != 35 || !reflect.DeepEqual(got, want) {
		t.Errorf("A counts %d with the verdicts' counts %q, want 35 with %q: each draw judged and counted once",
			w.count(a), got, want)
	}
	if got := setAside(t, db, w.station); len(got) != 1 || !strings.HasPrefix(got[0], "1|6|") {
		t.Errorf("the rows set aside are %q, want row 6 alone", got)
	}
	if res := applyCounting(t, db, w.station, overlap); res.Outcome != stationlog.Repeat || len(res.Counted) != 0 {
		t.Errorf("page 2-6 again: %+v, want a repeat that counts nothing", res)
	}
	held := logged(t, db, w.station)
	if res := applyCounting(t, db, w.station, w.page(8, w.draws(2, a, 5600)...)); res.Outcome != stationlog.Refused ||
		res.Applied != 6 {
		t.Errorf("page 8-9 past the applied row 6: %+v, want refused at row 6", res)
	}
	if got := logged(t, db, w.station); w.count(a) != 35 || len(got) != 5 || !reflect.DeepEqual(got, held) ||
		appliedRow(t, db, w.station) != "1|6" {
		t.Errorf("after the repeat and the gap A counts %d, the rows %d, the applied row %s; want 35, 5 and 1|6",
			w.count(a), len(got), appliedRow(t, db, w.station))
	}
}

// TestCount_ANewSeatsRepairBindChargesItsDrawsToCoresCart: cart X, counted
// 40, stands at the node (stamp 5700) when the station makes a seat there.
// The seat asks the seat repair at once (shingo-edge Engine.askMadeSeats), and
// the page is what the Edge then sends: the seat-created row, the repair's
// told row and its bind of X at X's stamp, then three draws carrying that told
// stamp. Each stands, judged at the told stamp, charged to X: X counts 37. A
// draw with no told stamp (one counted before the repair's answer lands)
// still stands charged to nothing, unjudged (DESIGN M6 row 0), as before.
func TestCount_ANewSeatsRepairBindChargesItsDrawsToCoresCart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-newseat.line", "NEWSEAT-SEAT")
	x := w.cart("PART-A")
	w.setCount(x, 40)
	w.arrive(5700, x, 0)
	bind := json.RawMessage(fmt.Sprintf(`{"seat":11,"cart":%d,"count":40,"reason":"landing","by":"repair",`+
		`"after":{"cart":%d,"count":40,"told":5700}}`, x, x))
	rs := append([]any{"seat_created", json.RawMessage(`{"seat":11}`), "told", w.told("repair", 5700, x),
		"bind", bind}, w.draws(3, x, 5700)...)
	applyCounting(t, db, w.station, w.page(1, rs...))
	var want []string
	for id := 4; id <= 6; id++ {
		want = append(want, fmt.Sprintf("%d|draw|3|stands|%d|-1|-|", id, x))
	}
	if got := w.verdicts(); w.count(x) != 37 || !reflect.DeepEqual(got, want) {
		t.Errorf("after the new seat's repair bound X at its stamp, X counts %d and the draws' verdicts are "+
			"%q; want 37 and %q: each draw charged to X", w.count(x), got, want)
	}
}

// TestFold_AFirstCountSinceACloseIsNotAStrokeNotPlaced: a fold's strokes not
// placed (Folded.Flagged, /inventory's doubt line) leave out a restored Pi's
// first count since the close, flagged at m6_row 9 though it charged A: it is
// not among the rows that count (CountsSQL), and the restore's own reason
// names A (RestoredBins), so one cause is not named twice. Banded: lost 0, 1
// and 5.
func TestFold_AFirstCountSinceACloseIsNotAStrokeNotPlaced(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, lost := range []int64{0, 1, 5} {
		r := newRestoredRun(t, db, restoreCase{name: fmt.Sprintf("restored-unplaced-%d", lost),
			stamp: 5000 + 100*int64(i), before: 2, lost: lost, gap: 2})
		applyCounting(t, db, r.w.station, r.ship(1))
		if got := r.w.eraVerdicts(2); len(got) != 1 || !strings.HasPrefix(got[0], fmt.Sprintf("%d|draw|9|flagged|%d|",
			r.catchUp.draw, r.a)) {
			t.Fatalf("lost %d: era 2's verdicts %q, want the catch-up's draw flagged at row 9 on A", lost, got)
		}
		if f := r.w.fold(r.a); f.Flagged != 0 {
			t.Errorf("lost %d: A folds to %+v, want no stroke not placed: the first count since the close is the "+
				"restore's", lost, f)
		}
	}
}

// TestRestore_ADrawToldAPlacementCoreLostStandsOnTheEdgesWord: Core, restored
// from a dump, holds cart A's arrival at the seat node (7501) and its sequence
// there; the restore lost A's lift (7502) and B's arrival (7503), which the
// Edge was told. The heartbeat's catch-up moves the sequence past 7503 and
// Core places a cart at another node, so its highest stamp is above every
// stamp the Edge holds. Then a draw told 7501, a placement Core holds, is
// judged as before (row 3 on A); one told 7503, a placement Core lost, is row
// 1 on B, counted on B and not a stroke not placed, with no seat correction;
// and another station's draw told above every stamp is row 1, as before.
func TestRestore_ADrawToldAPlacementCoreLostStandsOnTheEdgesWord(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-row1.line", "ROW1-SEAT")
	other := newJudgedWorld(t, db, "edge-row1-other.line", "ROW1-OTHER")
	a, b, c := w.cart("PART-A"), w.cart("PART-A"), other.cart("PART-A")
	w.arrive(7501, a, 0)
	_, err := db.Exec(`SELECT setval('bin_placement_seq', 7501)`)
	testutil.MustNoErr(t, err, "the restored sequence")
	if from, moved, err := db.CatchUpPlacementSeq(7503); err != nil || !moved || from != 7501 {
		t.Fatalf("the heartbeat's catch-up: from %d, moved %t, err %v; want from 7501, moved", from, moved, err)
	}
	var placed int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id)
		VALUES (nextval('bin_placement_seq'), $1, 'arrival', $2) RETURNING seq`, c, other.nodeID).Scan(&placed),
		"Core's placement at another node")
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, 7501), "told", w.told("pickup", 7502, a),
		"told", w.told("landing", 7503, b), "draw", w.consumeDraw(b, 7503)))
	apply(t, db, other.station, other.page(1, "draw", other.consumeDraw(c, placed+1)))
	want := []string{fmt.Sprintf("1|draw|3|stands|%d|-1|-|", a), fmt.Sprintf("4|draw|1|stands|%d|-1|-|", b)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Errorf("after the restore and Core's placement at %d, the verdicts are %q, want %q", placed, got, want)
	}
	if got := w.corrections(); len(got) != 0 {
		t.Errorf("the restored Core kept corrections %q toward the carts it still holds, want none", got)
	}
	if f := w.fold(b); f.Count != -1 || f.Rows != 1 || f.Flagged != 0 {
		t.Errorf("B folds to %+v, want its draw counted (-1, one row) and no stroke not placed", f)
	}
	if got, want := other.verdicts(), []string{fmt.Sprintf("1|draw|1|stands|%d|-1|-|", c)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a draw told above every stamp: verdicts %q, want %q", got, want)
	}
}

// TestRestore_ADrawToldAtOrBelowWhatCoreHoldsIsJudged: row 1 stands on the
// Edge's word only where Core's record is older than the Edge's. A draw told a
// placement Core no longer holds (7410), with a later one at its node (cart
// C's lift, 7420; a Pi restored from a backup older than Core's retention),
// is judged: its charge of C waits on the lift (row 7). A draw at a node with
// no placement, told a stamp from before Core's placements began (5: what an
// upgraded Edge carried for cart R, which Core retired before then), is
// judged: row 4, the seat corrected to no cart.
func TestRestore_ADrawToldAtOrBelowWhatCoreHoldsIsJudged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	old := newJudgedWorld(t, db, "edge-row1-old.line", "ROW1-OLD")
	retired := newJudgedWorld(t, db, "edge-row1-retired.line", "ROW1-RETIRED")
	c, r := old.cart("PART-A"), retired.cart("PART-A")
	old.arrive(7401, c, 0)
	old.lift(7420, c, 0)
	apply(t, db, old.station, old.page(1, "draw", old.consumeDraw(c, 7410)))
	apply(t, db, retired.station, retired.page(1, "draw", retired.consumeDraw(r, 5)))
	if got, want := old.verdicts(), []string{fmt.Sprintf("1|draw|7|waits|%d|-1|true|", c)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a draw told a placement Core purged, below its lift: verdicts %q, want %q", got, want)
	}
	if got, want := retired.verdicts(), []string{fmt.Sprintf("1|draw|4|flagged|%d|0|true|", r)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a draw told a stamp from before Core's placements: verdicts %q, want %q", got, want)
	}
}

// TestRestore_ADrawToldALostPlacementAfterCorePlacesAtItsNodeIsFlagged: as
// TestRestore_ADrawToldAPlacementCoreLostStandsOnTheEdgesWord, but Core's
// placement after the catch-up is at the seat's node: the restored Core lifts
// A, which it still holds there, before it applies the Edge's page. Core then
// holds a stamp at the node above 7503 (B's arrival, which it lost), so row 1
// cannot tell the lost stamp from one Core purged; it would take a record of
// the stamps the catch-up moved past. The draw is flagged for a person (row
// 8): a stroke not placed on B, and the seat is not corrected toward A.
func TestRestore_ADrawToldALostPlacementAfterCorePlacesAtItsNodeIsFlagged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-row1-again.line", "ROW1-AGAIN")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	w.arrive(7501, a, 0)
	_, err := db.Exec(`SELECT setval('bin_placement_seq', 7501)`)
	testutil.MustNoErr(t, err, "the restored sequence")
	_, _, err = db.CatchUpPlacementSeq(7503)
	testutil.MustNoErr(t, err, "the heartbeat's catch-up")
	_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era, from_applied)
		VALUES (nextval('bin_placement_seq'), $1, 'lift', $2, $3, 1, 0)`, a, w.nodeID, w.station)
	testutil.MustNoErr(t, err, "the restored Core's lift of A")
	apply(t, db, w.station, w.page(1, "told", w.told("pickup", 7502, a), "told", w.told("landing", 7503, b),
		"draw", w.consumeDraw(b, 7503)))
	if got, want := w.verdicts(), []string{fmt.Sprintf("3|draw|8|flagged|%d|0|true|", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a draw told a placement Core lost, after Core placed at its node: verdicts %q, want %q", got, want)
	}
	if got := w.corrections(); len(got) != 0 {
		t.Errorf("the restored Core kept corrections %q toward the cart it still holds, want none", got)
	}
	if f := w.fold(b); f.Flagged != 1 || f.Rows != 0 {
		t.Errorf("B folds to %+v, want its draw a stroke not placed, for a person's count", f)
	}
}

// TestCorrection_ACartWithNoDeclarationGetsNoCount: cart B, counted 24 at
// Core, stands at the seat with no count declared for it, which no door should
// leave (store.DB.CreateBinsAt and v213 declare every bin): the guard. A page
// re-places draws the Edge charged to B: a catch-up after a start, charged at
// row 2 to B (the one cart that arrived in its stretch; flagged before the
// final-fixes brief's step 4), then N draws standing on B; or a "no cart" draw
// that row 5 charges to B. B's fold starts from no count Core knows, so Core
// keeps no count correction for it and none is due: the seat keeps its own
// count until a person counts B. The same pages with B declared 24 keep one,
// 24 less the parts, so the guard had its input. Banded: N = 0, 1, 5 and 12.
func TestCorrection_ACartWithNoDeclarationGetsNoCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	noCart := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume},
		Part: "PART-A", Parts: 1}
	stamp := int64(7600)
	for i, c := range []struct {
		name string
		n    int
		row5 bool
	}{{"catch-up, 0 standing", 0, false}, {"catch-up, 1 standing", 1, false}, {"catch-up, 5 standing", 5, false},
		{"catch-up, 12 standing", 12, false}, {"row 5", 0, true}} {
		for _, declared := range []bool{false, true} {
			stamp += 10
			name := fmt.Sprintf("%s, declared %v", c.name, declared)
			w := newJudgedWorld(t, db, fmt.Sprintf("edge-undeclared-%d-%v.line", i, declared),
				fmt.Sprintf("UNDECLARED-%d-%v", i, declared))
			x, b := w.cart("PART-A"), w.cart("PART-A")
			w.setCount(b, 24)
			if declared {
				w.declare(b, 24, audit.OpSetForProduction, 0)
			}
			w.arrive(stamp+1, x, 0)
			w.lift(stamp+2, x, 0)
			w.arrive(stamp+3, b, 0)
			rs, row, parts := []any{"draw", w.drawOf(noCart, 0, stamp+2)}, "5|charged_to", 1
			if !c.row5 {
				rs = append([]any{"draw", w.catchUpDraw(b, stamp+3, stamp+2)}, w.draws(c.n, b, stamp+3)...)
				row, parts = "2|charged_to", c.n+1
			}
			apply(t, db, w.station, w.page(1, rs...))
			if got := w.verdicts(); len(got) == 0 || !strings.HasPrefix(got[0], fmt.Sprintf("1|draw|%s|%d|", row, b)) {
				t.Fatalf("%s: the verdicts are %q, want row 1 at %s on B (%d)", name, got, row, b)
			}
			last := int64(len(rs) / 2)
			var want, wantDue []string
			if declared {
				want = []string{fmt.Sprintf("count|-|%d|%d|1|%d|held", b, 24-parts, last)}
				wantDue = []string{fmt.Sprintf("count|%d|%d@1|%d", b, 24-parts, last)}
			}
			if got := w.corrections(); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
				t.Errorf("%s: the corrections are %q, want %q: a cart with no count declared folds from "+
					"no count Core knows, so it gets no count correction", name, got, want)
			}
			if got := dueOnly(w); !reflect.DeepEqual(got, wantDue) && !(len(got) == 0 && len(wantDue) == 0) {
				t.Errorf("%s: due %q, want %q", name, got, wantDue)
			}
		}
	}
}

// TestCorrection_ACartAtTheUpgradeAndOneMadeSinceAreEachCorrected: carts that
// stand at the upgrade, B1 counted 24, are declared at their counts by v213
// (op upgrade); B2, made after it through Core's create door and never
// counted, is declared at 0 by its creation. Each stands at a seat where a
// page charges it a catch-up (row 2: the one cart that arrived in the
// stretch) and two draws stand on it. B1 gets a count correction, 21 as of
// row 3, folded from the upgrade's 24; B2 gets one, -3, from its creation's 0,
// nothing flagged. Before every bin was declared at its creation B2 had none.
func TestCorrection_ACartAtTheUpgradeAndOneMadeSinceAreEachCorrected(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 213), "down through v213")
	at := newJudgedWorld(t, db, "edge-upgrade-at.line", "UPGRADE-AT")
	x1, b1 := at.cart("PART-A"), at.cart("PART-A")
	at.setCount(b1, 24)
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up through v213")
	up.Close()
	since := newJudgedWorld(t, db, "edge-upgrade-since.line", "UPGRADE-SINCE")
	x2, b2 := since.cart("PART-A"), since.made("PART-A")
	for _, c := range []struct {
		w     *judgedWorld
		x, b  int64
		stamp int64
	}{{at, x1, b1, 7700}, {since, x2, b2, 7710}} {
		c.w.arrive(c.stamp+1, c.x, 0)
		c.w.lift(c.stamp+2, c.x, 0)
		c.w.arrive(c.stamp+3, c.b, 0)
		apply(t, db, c.w.station, c.w.page(1, append([]any{"draw", c.w.catchUpDraw(c.b, c.stamp+3, c.stamp+2)},
			c.w.draws(2, c.b, c.stamp+3)...)...))
	}
	if got, want := at.corrections(), []string{fmt.Sprintf("count|-|%d|21|1|3|held", b1)}; !reflect.DeepEqual(got, want) {
		t.Errorf("B1, at the upgrade: the corrections are %q, want %q: 24 as v213 declared it, less three parts", got, want)
	}
	if f := at.fold(b1); !f.Declared || f.From.Op != "upgrade" || f.Count != 21 || f.Flagged != 0 {
		t.Errorf("B1 folds to %+v, want 21 from v213's declaration of 24, nothing flagged", f)
	}
	if got, want := since.corrections(), []string{fmt.Sprintf("count|-|%d|-3|1|3|held", b2)}; !reflect.DeepEqual(got,
		want) {
		t.Errorf("B2, made since and never counted: the corrections are %q, want %q: 0 as its creation declared "+
			"it, less three parts", got, want)
	}
	if f := since.fold(b2); !f.Declared || f.From.Op != "created" || f.Count != -3 || f.Flagged != 0 {
		t.Errorf("B2 folds to %+v, want -3 from its creation's declaration of 0, nothing flagged", f)
	}
}

// beforeFirstPage sets the station's applied row to era 0 and row 0: a
// station that has sent Core no page.
func (w *judgedWorld) beforeFirstPage() {
	w.t.Helper()
	_, err := w.db.Exec(`UPDATE station_log_applied SET era = 0, applied_id = 0 WHERE station_uid = $1`, w.station)
	testutil.MustNoErr(w.t, err, "the station before its first page")
}

// firstHeartbeat is the station's first heartbeat on its log, of era 1: Core
// takes era 1 at row 0, so its first page applies.
func (w *judgedWorld) firstHeartbeat() {
	w.t.Helper()
	ans, err := w.db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1})
	testutil.MustNoErr(w.t, err, "the first heartbeat")
	if !ans.Adopted || ans.Era != 1 || ans.Applied != 0 {
		w.t.Fatalf("the first heartbeat: %+v, want era 1 taken at row 0", ans)
	}
}

// upgradePlacement writes the upgrade's placement of cart at the node, stamped
// seq, naming the station at era 0 and applied row 0, as v199 writes it.
func (w *judgedWorld) upgradePlacement(seq, cart int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'upgrade', $3, $4, 0, 0)`, seq, cart, w.nodeID, w.station)
	testutil.MustNoErr(w.t, err, "an upgrade placement")
}

// TestDeclaration_V213AtAStationBeforeItsFirstPageCountsItsDraws: at the
// upgrade the station has sent Core no page (era 0) and is the one claiming
// its node, where cart B stands, 24, placed by the upgrade (stamp 7801). v213
// declares B at the station before any row of its log (era 0, row 0). The
// station, born on the log (no cutover row), then takes era 1 and sends its
// first page: two draws on B in that stay. Core counts both, 22, and B folds
// to 22: a count declared before the station's first page hides none of its
// rows.
func TestDeclaration_V213AtAStationBeforeItsFirstPageCountsItsDraws(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 213), "down through v213")
	w := newJudgedWorld(t, db, "edge-v213-first.line", "V213-FIRST")
	w.claim()
	w.beforeFirstPage()
	b := w.cart("PART-A")
	w.setCount(b, 24)
	w.standAt(b, w.nodeID)
	w.upgradePlacement(7801, b)
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up through v213")
	up.Close()
	if got, want := w.declarations(b), []string{"upgrade|24|" + w.station + "@0/0|false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("B's declarations are %q, want %q: at the station, before any row of its log", got, want)
	}
	w.firstHeartbeat()
	applyCounting(t, db, w.station, w.page(1, w.draws(2, b, 7801)...))
	if got := w.count(b); got != 22 {
		t.Errorf("Core counts B %d, want 22: v213's 24 less the first page's two draws", got)
	}
	if f := w.fold(b); !f.Declared || f.Count != 22 || f.Rows != 2 {
		t.Errorf("B folds to %+v, want 22 from v213's 24 and the two draws", f)
	}
}

// TestDeclaration_ACountAtCoreBeforeAStationsFirstPageCountsItsDraws: the
// station has sent Core no page (era 0) and is the one claiming its node,
// where cart B stands, placed by the upgrade (stamp 7811). A count made at
// Core of B, 24, is declared at the station before any row of its log (era 0,
// row 0), and is the seat's count correction as of that row. The station then
// takes era 1, and its first page, two draws on B in that stay, counts both:
// Core 22, and B folds to 22.
func TestDeclaration_ACountAtCoreBeforeAStationsFirstPageCountsItsDraws(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-count-first.line", "COUNT-FIRST")
	w.claim()
	w.beforeFirstPage()
	b := w.cart("PART-A")
	w.setCount(b, 30)
	w.standAt(b, w.nodeID)
	w.upgradePlacement(7811, b)
	w.setCount(b, 24)
	w.declare(b, 24, audit.OpCycleCount, 0)
	if got, want := w.declarations(b), []string{"cycle_count|24|" + w.station + "@0/0|false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("B's declarations are %q, want %q: at the station, before any row of its log", got, want)
	}
	if got, want := w.corrections(), []string{fmt.Sprintf("count|-|%d|24|0|0|held", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("the corrections are %q, want %q: the count at Core, as of before any row", got, want)
	}
	w.firstHeartbeat()
	applyCounting(t, db, w.station, w.page(1, w.draws(2, b, 7811)...))
	if got := w.count(b); got != 22 {
		t.Errorf("Core counts B %d, want 22: the count at Core, 24, less the first page's two draws", got)
	}
	if f := w.fold(b); !f.Declared || f.Count != 22 || f.Rows != 2 {
		t.Errorf("B folds to %+v, want 22 from the count at Core, 24, and the two draws", f)
	}
}

// TestCutover_ADeclarationBeforeTheFirstPageGivesWayToTheCutover: at the
// upgrade stations A and B, each on the old stream (Core applied deltas of
// its cart), have sent Core no page (era 0); each is the one claiming its
// node, where its cart stands, 24, placed by the upgrade. v213 declares each
// cart at its station before any row of its log (era 0, row 0).
//   - A's log starts with its cutover row (row 1), and two draws follow. The
//     cutover declares A's cart at row 1 (24, nothing carried), the later of
//     the two at one station and one stay; Core counts both draws above it,
//     22, and the cart folds to 22.
//   - B's log holds two draws on its cart below its cutover row (rows 1-2),
//     in a page before the cutover's: a log an upgraded Edge should not ship,
//     its cutover row written by Edge v72 before any draw. With no cutover
//     row held, Core counts them from the log start (CountsFromLogAt), 22,
//     and the cart folds to 22 from v213's declaration, before every row of
//     the log. The cutover row (row 3) and two draws above it then land. The
//     cutover declares the cart at row 3 at Core's count, 22, the later
//     declaration; Core counts rows 4-5 (20), and the cart folds to 20.
func TestCutover_ADeclarationBeforeTheFirstPageGivesWayToTheCutover(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 213), "down through v213")
	wa := newJudgedWorld(t, db, "edge-gives-way-a.line", "GIVES-WAY-A")
	wb := newJudgedWorld(t, db, "edge-gives-way-b.line", "GIVES-WAY-B")
	carts := map[*judgedWorld]int64{}
	for i, w := range []*judgedWorld{wa, wb} {
		w.claim()
		w.beforeFirstPage()
		c := w.cart("PART-A")
		w.setCount(c, 24)
		w.standAt(c, w.nodeID)
		w.upgradePlacement(7821+int64(i), c)
		w.scope(c, 1, 2, -2)
		carts[w] = c
	}
	a, b := carts[wa], carts[wb]
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up through v213")
	up.Close()

	wa.firstHeartbeat()
	applyCounting(t, db, wa.station, wa.page(1, append([]any{stationlog.KindCutover, cutoverRow(t)},
		wa.draws(2, a, 7821)...)...))
	if got, want := wa.declarations(a), []string{"upgrade|24|" + wa.station + "@0/0|false",
		"cutover|24|" + wa.station + "@1/1|true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("A's cart's declarations are %q, want %q", got, want)
	}
	if f := wa.fold(a); wa.count(a) != 22 || f.Count != 22 || f.From.Op != stationlog.KindCutover {
		t.Errorf("A's cart counts %d and folds to %+v, want both 22, from the cutover's declaration", wa.count(a), f)
	}

	wb.firstHeartbeat()
	applyCounting(t, db, wb.station, wb.page(1, wb.draws(2, b, 7822)...))
	if f := wb.fold(b); wb.count(b) != 22 || f.Count != 22 || f.From.Op != "upgrade" {
		t.Errorf("before its cutover row, B's cart counts %d and folds to %+v, want both 22: rows 1-2 counted "+
			"from the log start, after v213's declaration", wb.count(b), f)
	}
	applyCounting(t, db, wb.station, wb.page(3, append([]any{stationlog.KindCutover, cutoverRow(t)},
		wb.draws(2, b, 7822)...)...))
	if got, want := wb.declarations(b), []string{"upgrade|24|" + wb.station + "@0/0|false",
		"cutover|22|" + wb.station + "@1/3|true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("B's cart's declarations are %q, want %q", got, want)
	}
	if got, want := wb.coreCounts(), []string{"1|23", "2|22", "4|21", "5|20"}; !reflect.DeepEqual(got, want) {
		t.Errorf("B's rows' counts are %q, want %q: rows 1-2 counted once, before the cutover row landed", got, want)
	}
	if f := wb.fold(b); wb.count(b) != 20 || f.Count != 20 || f.From.Op != stationlog.KindCutover {
		t.Errorf("B's cart counts %d and folds to %+v, want both 20, from the cutover's declaration", wb.count(b), f)
	}
}

// TestCutover_AnotherStationsCartBeforeItsFirstPageCountsItsDraws: station A,
// born on the log, has sent Core no page (era 0) and is the one claiming its
// node, where cart X stands, placed by the upgrade (stamp 7901), its count at
// Core 30 declared at A before any row of A's log. Station B's cutover row
// carries X's -3 (B drew from it on the old stream): 27, declared at A's
// applied row as for any cart at another station's node, here era 0, row 0.
// A then takes era 1, and its first page, two draws on X in that stay,
// counts both: Core 25, and X folds to 25.
func TestCutover_AnotherStationsCartBeforeItsFirstPageCountsItsDraws(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	wa := newJudgedWorld(t, db, "edge-other-first-a.line", "OTHER-FIRST-A")
	wb := newJudgedWorld(t, db, "edge-other-first-b.line", "OTHER-FIRST-B")
	for _, w := range []*judgedWorld{wa, wb} {
		w.claim()
		w.beforeFirstPage()
	}
	x := wa.cart("PART-A")
	wa.setCount(x, 30)
	wa.standAt(x, wa.nodeID)
	wa.upgradePlacement(7901, x)
	wa.declare(x, 30, audit.OpCycleCount, 0)
	wb.scope(x, 1, 2, 0)
	wb.firstHeartbeat()
	applyCounting(t, db, wb.station, wb.page(1, stationlog.KindCutover, cutoverRow(t,
		stationlog.Carry{Bin: x, Epoch: 1, Seq: 4, Net: -3})))
	if got, want := wa.declarations(x), []string{"cycle_count|30|" + wa.station + "@0/0|false",
		"cutover|27|" + wa.station + "@0/0|false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("X's declarations are %q, want %q: B's at A, before any row of A's log", got, want)
	}
	wa.firstHeartbeat()
	applyCounting(t, db, wa.station, wa.page(1, wa.draws(2, x, 7901)...))
	if got, want := wa.coreCounts(), []string{"1|26", "2|25"}; !reflect.DeepEqual(got, want) {
		t.Errorf("A's rows' counts are %q, want %q", got, want)
	}
	if f := wa.fold(x); wa.count(x) != 25 || f.Count != 25 {
		t.Errorf("Core counts X %d and X folds to %+v, want both 25: B's 27 less A's two draws", wa.count(x), f)
	}
}

// repairBind is the page a seat made at the world's node sends once the seat
// repair binds cart there at the stamp the repair read (store.NodePlacedAt,
// what the service's placedInState answers): the seat-created row, the
// repair's told row and the bind, at that stamp, or with no told stamp where
// the read found no placement that left cart there; then n draws on cart, told
// the same.
func (w *judgedWorld) repairBind(cart int64, count, n int) []any {
	w.t.Helper()
	at, err := store.NodePlacedAt(w.db, w.nodeID)
	testutil.MustNoErr(w.t, err, "the seat repair's read")
	var told any
	rs := []any{"seat_created", json.RawMessage(`{"seat":11}`)}
	if at.BinID == cart && at.Seq != 0 {
		told = at.Seq
		rs = append(rs, "told", w.told("repair", at.Seq, cart))
	}
	bind, err := json.Marshal(map[string]any{"seat": 11, "cart": cart, "count": count, "reason": "landing",
		"by": "repair", "after": map[string]any{"cart": cart, "count": count, "told": told}})
	testutil.MustNoErr(w.t, err, "the bind")
	rs = append(rs, "bind", json.RawMessage(bind))
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 10}
	for range n {
		b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": cart, "told": told})
		testutil.MustNoErr(w.t, err, "a draw")
		rs = append(rs, "draw", json.RawMessage(b))
	}
	return rs
}

// TestCount_ACartAtANodeAStationNewlyClaimsCountsItsSeatsDraws: cart X,
// counted N, stands at a node no station claims, declared there with no station
// and no stamp (v213 at an unclaimed node). Core takes the station's claim of
// the node, then answers the seat made there, which binds X (an ask owed to the
// next ack: past the cap, or before Core's first). The seat draws X to 0. Core
// counts every draw: X holds 0. Banded: N = 1, 5 and 40. Sim 12's order, the
// ask answered before the claim, is not this: the seat binds X untold.
func TestCount_ACartAtANodeAStationNewlyClaimsCountsItsSeatsDraws(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, n := range []int{1, 5, 40} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-newclaim-%d.line", n), fmt.Sprintf("NEWCLAIM-%d", n))
		x := w.cart("PART-A")
		w.setCount(x, n)
		w.standAt(x, w.nodeID)
		_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, edge, stamp) VALUES ($1, $2, 'upgrade', false, 0)`,
			x, n)
		testutil.MustNoErr(t, err, "v213's declaration")
		if got, want := w.declarations(x), []string{fmt.Sprintf("upgrade|%d|-|false", n)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("N=%d: X's declarations are %q, want %q: with no station, at no stamp", n, got, want)
		}
		w.claim()
		applyCounting(t, db, w.station, w.page(1, w.repairBind(x, n, n)...))
		if got := w.count(x); got != 0 {
			t.Errorf("N=%d: Core holds %d while the seat drew X from %d to 0; want 0: a station newly claiming the "+
				"node X stands at places X there, so the repair binds X at a stamp and its draws count", n, got, n)
		}
	}
}

// TestCount_ABinMadeOnTheBinsPageBeforeAStationClaimsItsNodeCountsItsSeatsDraws:
// a new plant. X is made through the Bins page's create door
// (store.DB.CreateBinsAt) at a node no station claims yet, so its creation
// declares 0 with no station and writes no placement; a person loads it with
// N (the load's declaration, op set_for_production, with no station either).
// Core then takes the station's claim of the node, which places X there, and
// answers the seat made there, which binds X at that stamp. The seat draws X
// to 0, and Core counts every draw: X holds 0. Banded: N = 1, 5 and 40.
func TestCount_ABinMadeOnTheBinsPageBeforeAStationClaimsItsNodeCountsItsSeatsDraws(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, n := range []int{1, 5, 40} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-made-first-%d.line", n), fmt.Sprintf("MADE-FIRST-%d", n))
		b := &bins.Bin{BinTypeID: testdb.SetupStandardData(t, db).BinType.ID, Label: w.node + "-X", NodeID: &w.nodeID,
			Status: domain.BinStatusAvailable}
		testutil.MustNoErr(t, db.CreateBinsAt([]*bins.Bin{b}, nil), "make X on the Bins page")
		x := b.ID
		_, err := db.Exec(`UPDATE bins SET payload_code = 'PART-A', uop_remaining = $2 WHERE id = $1`, x, n)
		testutil.MustNoErr(t, err, "load X")
		w.declare(x, n, audit.OpSetForProduction, 0)
		if got, want := w.declarations(x), []string{"created|0|-|false", fmt.Sprintf("set_for_production|%d|-|false", n)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("N=%d: X's declarations are %q, want %q: made and loaded where no station claims the node", n, got, want)
		}
		if got := w.placementsHere(); len(got) != 0 {
			t.Fatalf("N=%d: before the claim the placements at the node are %q, want none: no station claims it", n, got)
		}
		w.claim()
		applyCounting(t, db, w.station, w.page(1, w.repairBind(x, n, n)...))
		if got := w.count(x); got != 0 {
			t.Errorf("N=%d: Core holds %d while the seat drew X from %d to 0; want 0: a person at a new plant who "+
				"makes and loads bins before the line's Edge claims their spots would see Core's count stand still "+
				"while the line draws", n, got, n)
		}
	}
}

// claimVia replaces process's claims at the world's station: its node when
// claims, none otherwise.
func (w *judgedWorld) claimVia(process string, claims bool) {
	w.t.Helper()
	var cs []plantclaims.ClaimRow
	if claims {
		cs = []plantclaims.ClaimRow{{ProcessID: process, StyleID: process + "-RUN", CoreNodeName: w.node,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A",
			UOPCapacity: 100}}
	}
	_, err := w.db.ReplacePlantClaimsFromStation(process, w.station,
		[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}}, cs, nil, 0)
	testutil.MustNoErr(w.t, err, "the station's claims")
}

// placementsHere is the placements at the world's node, "source|cart|station
// at era/applied|the cart stays" ("-" for no station), in stamp order.
func (w *judgedWorld) placementsHere() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT source || '|' || bin_id || '|' ||
		COALESCE(to_station_uid || '@' || to_era || '/' || to_applied, '-') || '|' ||
		(from_node_id IS NOT DISTINCT FROM to_node_id) FROM bin_placements
		WHERE to_node_id = $1 OR from_node_id = $1 ORDER BY seq`, w.nodeID)
}

// TestPlacement_AClaimUndoneAndMadeAgainPlacesItsCartEachTime: cart X, 20,
// stands at a node no station claims. Each replace that makes the station
// claim the node writes one placement of X there, the cart staying, naming the
// station at its era and applied row then: the first claim at row 0; the same
// claim again, the claim undone, and a second process of the station claiming
// it beside the first write nothing; the claim made again after its seat's
// rows 1-5 writes one more at row 5. The seat bound at the first claim's stamp
// draws on after the second, and each draw stands and counts: X 15. A node
// with no cart writes nothing when claimed (a made seat there is answered as
// before).
func TestPlacement_AClaimUndoneAndMadeAgainPlacesItsCartEachTime(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-reclaim.line", "RECLAIM-SEAT")
	x := w.cart("PART-A")
	w.setCount(x, 20)
	w.standAt(x, w.nodeID)
	_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, edge, stamp) VALUES ($1, 20, 'upgrade', false, 0)`, x)
	testutil.MustNoErr(t, err, "v213's declaration")
	process := "PROC-" + w.node
	first := fmt.Sprintf("claim|%d|%s@1/0|true", x, w.station)
	for _, step := range []struct {
		what string
		do   func()
		want []string
	}{
		{"the first claim", func() { w.claimVia(process, true) }, []string{first}},
		{"the same claim again", func() { w.claimVia(process, true) }, []string{first}},
		{"the seat's first page", func() { applyCounting(t, db, w.station, w.page(1, w.repairBind(x, 20, 2)...)) },
			[]string{first}},
		{"the claim undone", func() { w.claimVia(process, false) }, []string{first}},
		{"the claim made again", func() { w.claimVia(process, true) },
			[]string{first, fmt.Sprintf("claim|%d|%s@1/5|true", x, w.station)}},
		{"a second process claiming it too", func() { w.claimVia(process+"-B", true) },
			[]string{first, fmt.Sprintf("claim|%d|%s@1/5|true", x, w.station)}},
	} {
		step.do()
		if got := w.placementsHere(); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("after %s the placements at the node are %q, want %q", step.what, got, step.want)
		}
	}
	at, err := store.NodePlacedAt(db, w.nodeID)
	testutil.MustNoErr(t, err, "the seat repair's read")
	var told int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT min(seq) FROM bin_placements WHERE to_node_id = $1`, w.nodeID).Scan(&told),
		"the first claim's stamp")
	if at.BinID != x || at.Seq <= told {
		t.Errorf("the seat repair now reads %+v, want X at the second claim's stamp, above %d", at, told)
	}
	applyCounting(t, db, w.station, w.page(6, w.draws(3, x, told)...))
	var want []string
	for _, id := range []int{4, 5, 6, 7, 8} {
		want = append(want, fmt.Sprintf("%d|draw|3|stands|%d|-1|-|", id, x))
	}
	if got := w.verdicts(); w.count(x) != 15 || !reflect.DeepEqual(got, want) {
		t.Errorf("draws at the first claim's stamp after the second: X counts %d and the verdicts are %q; want 15 "+
			"and %q: a claim's placement leaves the cart where it stood", w.count(x), got, want)
	}
	empty := newJudgedWorld(t, db, "edge-reclaim-empty.line", "RECLAIM-EMPTY")
	empty.claim()
	if got := empty.placementsHere(); len(got) != 0 {
		t.Errorf("a node with no cart, claimed: the placements are %q, want none", got)
	}
}

// TestCount_AReplacedBoxCountsFromItsLogStart: a box that replaced a
// station's box under its uid and started fresh, its log from row 1 with no
// cutover row (it holds no bin scope, so Edge v72 writes none), counts at
// Core. Cart X, counted 30, landed at the station's seat, and the fresh box's
// seat, bound by the seat repair at that landing's stamp, draws three. After
// the old stream (Core applied the old box's bin deltas for X and never held a
// live era of the station): X 27. After an earlier log (the old box's log
// counted two draws above its cutover row, X 28; the fresh box's heartbeat
// names its log at row 0, so Core closes the era): the three draws, in the
// next era, count above the old box's cutover row, X 25.
func TestCount_AReplacedBoxCountsFromItsLogStart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	fresh := func(w *judgedWorld, x, stamp int64) []any {
		return append([]any{"told", w.told("repair", stamp, x)}, w.draws(3, x, stamp)...)
	}
	w := newJudgedWorld(t, db, "edge-replaced-old.line", "REPLACED-OLD")
	x := w.cart("PART-A")
	w.setCount(x, 30)
	w.arrive(5000, x, 0)
	w.sentDeltas(x)
	w.beforeFirstPage()
	w.firstHeartbeat()
	applyCounting(t, db, w.station, w.page(1, fresh(w, x, 5000)...))
	if got, want := w.coreCounts(), []string{"2|29", "3|28", "4|27"}; w.count(x) != 27 || !reflect.DeepEqual(got, want) {
		t.Errorf("after the old stream: X counts %d with the verdicts' counts %q, want 27 with %q: a box started "+
			"fresh under a station's uid counts from its log start", w.count(x), got, want)
	}
	w = newJudgedWorld(t, db, "edge-replaced-log.line", "REPLACED-LOG")
	x = w.cart("PART-A")
	w.setCount(x, 30)
	w.arrive(5010, x, 0)
	w.sentDeltas(x)
	applyCounting(t, db, w.station, w.page(1, append([]any{stationlog.KindCutover, json.RawMessage(`{"carried":[]}`)},
		w.draws(2, x, 5010)...)...))
	if w.count(x) != 28 {
		t.Fatalf("the old box's log took X to %d, want 28", w.count(x))
	}
	ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 0})
	testutil.MustNoErr(t, err, "the fresh box's heartbeat")
	if !ans.Closed || ans.Era != 2 {
		t.Fatalf("the fresh box's heartbeat: %+v, want era 1 closed and era 2 named", ans)
	}
	applyCounting(t, db, w.station, w.page2(1, fresh(w, x, 5010)...))
	if got := w.eraCoreCounts(2); w.count(x) != 25 || !reflect.DeepEqual(got, []string{"2|27", "3|26", "4|25"}) {
		t.Errorf("after an earlier log: X counts %d with era 2's verdicts' counts %q, want 25 with %q", w.count(x), got,
			[]string{"2|27", "3|26", "4|25"})
	}
}

// eraCoreCounts is coreCounts of era's verdicts alone.
func (w *judgedWorld) eraCoreCounts(era int64) []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT id || '|' || COALESCE(core_count::text, '-') FROM station_log_verdicts
		WHERE station_uid = $1 AND era = $2 ORDER BY id`, w.station, era)
}

// TestFold_AFlaggedRowCountsThePartsItChargedTheCart: the parts not placed a
// fold counts (Folded.Flagged, /inventory's doubt line) are the parts each
// flagged row charged its cart on the Edge, not its rows. Cart X stood at the
// seat (told 2100); A came and went, then B came (2101 to 2104), and the
// station, told of none of it, drew 1,024 parts on X: flagged at row 8, so X
// folds 1,024 not placed, then 1,031 after 7 more. A catch-up of 5 on X across
// the same swaps is flagged at row 2 and adds nothing: its bins are
// CatchUpBins' (the final-fixes brief's step 5), its 5 kept on its verdict
// (judgeOne). A hold of 4 carried onto
// produce cart C at a node where Core holds D is flagged at row 4: C folds 4.
func TestFold_AFlaggedRowCountsThePartsItChargedTheCart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-unplaced-parts.line", "UNPLACED-PARTS")
	x, a, b := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	w.declare(x, 2000, audit.OpSetForProduction, 0)
	w.arrive(2100, x, 0)
	w.lift(2101, x, 0)
	w.arrive(2102, a, 0)
	w.lift(2103, a, 0)
	w.arrive(2104, b, 0)
	drawOnX := func(parts int, catchUp bool) json.RawMessage {
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
			Parts: parts, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 2000}
		body := map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": x, "told": 2100}
		if catchUp {
			body["catch_up"], body["told_before"] = "read_failed", 2100
		}
		raw, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "a draw")
		return raw
	}
	apply(t, db, w.station, w.page(1, "draw", drawOnX(1024, false)))
	if got, want := w.verdicts(), []string{fmt.Sprintf("1|draw|8|flagged|%d|0|true|", x)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a draw on X across two swaps the seat was not told of: verdicts %q, want %q", got, want)
	}
	if f := w.fold(x); f.Flagged != 1024 || f.Count != 2000 || f.Rows != 0 {
		t.Errorf("X folds to %+v after a flagged draw of 1,024, want 2,000 with 1,024 parts not placed", f)
	}
	apply(t, db, w.station, w.page(2, "draw", drawOnX(7, false)))
	if f := w.fold(x); f.Flagged != 1031 || f.Count != 2000 {
		t.Errorf("X folds to %+v after flagged draws of 1,024 and 7, want 2,000 with 1,031 parts not placed", f)
	}
	apply(t, db, w.station, w.page(3, "draw", drawOnX(5, true)))
	if got := w.verdicts(); len(got) != 3 || got[2] != fmt.Sprintf("3|draw|2|flagged|%d|-5|true|%s", x,
		"a catch-up its seat's cart words or placements overtook") {
		t.Fatalf("a catch-up on X across the two swaps: verdicts %q, want the third flagged at row 2", got)
	}
	if f := w.fold(x); f.Flagged != 1031 || f.Count != 2000 {
		t.Errorf("X folds to %+v after a flagged catch-up of 5, want 2,000 with 1,031 parts not placed still", f)
	}

	p := newJudgedWorld(t, db, "edge-unplaced-hold.line", "UNPLACED-HOLD")
	c, d := p.cart("PART-A"), p.cart("PART-A")
	p.declare(c, 0, audit.OpSetForProduction, 0)
	p.arrive(2201, d, 0)
	carried := json.RawMessage(fmt.Sprintf(`{"seat":11,"node":%q,"part":"PART-A","parts":6,"count":4,`+
		`"reason":"flip from the partner","after":{"cart":%d,"count":4,"told":2201}}`, p.node, c))
	apply(t, db, p.station, p.page(1, "hold_carried", carried))
	if got, want := p.verdicts(), []string{fmt.Sprintf("1|hold_carried|4|flagged|%d|0|-|", c)}; !reflect.DeepEqual(got,
		want) {
		t.Fatalf("a hold carried onto C where Core holds D: verdicts %q, want %q", got, want)
	}
	if f := p.fold(c); f.Flagged != 4 || f.Count != 0 {
		t.Errorf("C folds to %+v after a flagged hold of 4, want 0 with 4 parts not placed", f)
	}
}

// lateDraw is a consume draw's body at seat 11 of the node read after a
// failed counter read: parts of PART-A as the rule decides them for the seat's
// cart (0 for none) at 100, told stamp told, and the seat's told stamp before
// the stop toldBefore (nil: the Edge kept none).
func (w *judgedWorld) lateDraw(cart, told int64, toldBefore *int64, parts int) json.RawMessage {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: parts, CartPresent: cart != 0, CartPart: "PART-A", CartPartRecorded: cart != 0, Count: 100}
	body := map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told, "catch_up": "read_failed"}
	if toldBefore != nil {
		body["told_before"] = *toldBefore
	}
	b, err := json.Marshal(body)
	testutil.MustNoErr(w.t, err, "a late draw")
	return b
}

// arriveByHand writes cart's arrival at the node, stamped seq, as a person's
// move on the bins page writes it (service.BinService.MoveByHand: source
// hand_move), its side naming the station with era 1 and Core's applied row.
func (w *judgedWorld) arriveByHand(seq, cart, applied int64) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'hand_move', $3, $4, 1, $5)`, seq, cart, w.nodeID, w.station, applied)
	testutil.MustNoErr(w.t, err, "an arrival by hand")
}

// TestCatchUp_AStretchWithOneArrivalChargesItAndAnyOtherIsFlagged: cart X
// stood at the seat (the seat's told stamp when its counter stopped being
// read), and a catch-up of 30 parts read late. Charged to B, the one cart that
// arrived in the stretch, whether the seat was told of the swap or not: B
// folds to 70 from 100. Flagged, B at 100: two swaps in the stretch (both
// read from the told stamp before the stop), an arrival of another part, one
// a person moved by hand, and no told stamp kept before the stop, each with
// its 30 kept on its verdict (judgeOne). X keeps its 100 and no parts not
// placed: a catch-up's bins are CatchUpBins' (step 5). The final-fixes brief's
// step 4.
func TestCatchUp_AStretchWithOneArrivalChargesItAndAnyOtherIsFlagged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const (
		charged = "a catch-up charged to the one cart that arrived while its counter was not read"
		flagged = "a catch-up its seat's cart words or placements overtook"
		unknown = "a catch-up whose seat's told stamp before the stop the Edge did not keep"
	)
	for i, c := range []struct {
		name string
		// place writes the placements after X's arrival at s+1, with carts
		// made by mk (declared 100), and returns the cart B the case is about
		// and the seat's cart on the draw.
		place  func(w *judgedWorld, mk func(string) int64, s, x int64) (b, seat int64)
		before bool // the draw carries the told stamp before the stop, s+1
		want   string
		fold   int // B's fold
	}{
		{"one swap, the seat told", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			b := mk("PART-A")
			w.lift(s+2, x, 0)
			w.arrive(s+3, b, 0)
			return b, b
		}, true, "charged_to|%[1]d|-30|true|" + charged, 70},
		{"one swap, the seat not told", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			b := mk("PART-A")
			w.lift(s+2, x, 0)
			w.arrive(s+3, b, 0)
			return b, x
		}, true, "charged_to|%[1]d|-30|true|" + charged, 70},
		{"two swaps", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			a, b := mk("PART-A"), mk("PART-A")
			w.lift(s+2, x, 0)
			w.arrive(s+3, a, 0)
			w.lift(s+4, a, 0)
			w.arrive(s+5, b, 0)
			return b, b
		}, true, "flagged|%[1]d|-30|true|" + flagged, 100},
		{"an arrival of another part", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			b := mk("PART-Q")
			w.lift(s+2, x, 0)
			w.arrive(s+3, b, 0)
			return b, x
		}, true, "flagged|%[2]d|-30|true|" + flagged, 100},
		{"an arrival by hand", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			b := mk("PART-A")
			w.lift(s+2, x, 0)
			w.arriveByHand(s+3, b, 0)
			return b, b
		}, true, "flagged|%[1]d|-30|true|" + flagged, 100},
		{"no told stamp before the stop", func(w *judgedWorld, mk func(string) int64, s, x int64) (int64, int64) {
			b := mk("PART-A")
			w.lift(s+2, x, 0)
			w.arrive(s+3, b, 0)
			return b, b
		}, false, "flagged|%[1]d|-30|true|" + unknown, 100},
	} {
		s := int64(8000 + 100*i)
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-stretch-%d.line", i), fmt.Sprintf("STRETCH-%d", i))
		mk := func(part string) int64 {
			cart := w.cart(part)
			w.declare(cart, 100, audit.OpSetForProduction, 0)
			w.setCount(cart, 100)
			return cart
		}
		x := mk("PART-A")
		w.arrive(s+1, x, 0)
		b, seat := c.place(w, mk, s, x)
		var before *int64
		if c.before {
			stop := s + 1
			before = &stop
		}
		told, err := w.db.Query(`SELECT max(seq) FROM bin_placements WHERE to_node_id = $1 AND bin_id = $2`, w.nodeID, seat)
		testutil.MustNoErr(t, err, "the seat's told stamp")
		var at int64
		for told.Next() {
			testutil.MustNoErr(t, told.Scan(&at), "the seat's told stamp")
		}
		testutil.MustNoErr(t, told.Close(), "the seat's told stamp")
		apply(t, db, w.station, w.page(1, "draw", w.lateDraw(seat, at, before, 30)))
		if got, want := w.verdicts(), []string{"1|draw|2|" + fmt.Sprintf(c.want, b, seat)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the verdicts are %q, want %q", c.name, got, want)
		}
		if f := w.fold(b); f.Count != c.fold {
			t.Errorf("%s: B folds to %+v, want %d", c.name, f, c.fold)
		}
		if f := w.fold(x); f.Count != 100 || f.Flagged != 0 {
			t.Errorf("%s: X folds to %+v, want its 100 with no parts not placed", c.name, f)
		}
	}
}

// TestCatchUp_TheOldCartsRecordIsNotChanged: cart X stood at the seat when its
// counter stopped being read; Core lifted X and set B down, and the seat, told
// of neither, read a catch-up of 30 and charged it to X. Core charges B, the
// one cart that arrived in the stretch (the final-fixes brief's step 4), and
// X's record is as it was: its count, its fold, its declarations, and no
// correction names it. B's count correction is due at 70.
func TestCatchUp_TheOldCartsRecordIsNotChanged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-old-cart.line", "OLD-CART")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	for _, c := range []int64{x, b} {
		w.declare(c, 100, audit.OpSetForProduction, 0)
		w.setCount(c, 100)
	}
	w.arrive(9001, x, 0)
	w.lift(9002, x, 0)
	w.arrive(9003, b, 0)
	beforeDecl := w.declarations(x)
	stop := int64(9001)
	apply(t, db, w.station, w.page(1, "draw", w.lateDraw(x, 9001, &stop, 30)))
	if got := w.verdicts(); len(got) != 1 || !strings.HasPrefix(got[0], fmt.Sprintf("1|draw|2|charged_to|%d|-30|", b)) {
		t.Fatalf("the catch-up's verdict is %q, want charged to B (%d), 30 parts", got, b)
	}
	if n := w.count(x); n != 100 {
		t.Errorf("X counts %d after a catch-up charged to B, want its 100", n)
	}
	if f := w.fold(x); f.Count != 100 || f.Rows != 0 || f.Flagged != 0 {
		t.Errorf("X folds to %+v after a catch-up charged to B, want its 100, no row and nothing flagged", f)
	}
	if got := w.declarations(x); !reflect.DeepEqual(got, beforeDecl) {
		t.Errorf("X's declarations are %q after a catch-up charged to B, want %q", got, beforeDecl)
	}
	if got, want := dueOnly(w), []string{fmt.Sprintf("count|%d|70@1|1", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("due %q after a catch-up charged to B, want B's 70 and nothing for X: %q", got, want)
	}
}

// TestWait_ALiftTheSeatRepairHealedStandsOnItsStamp: cart A lands at 101 and
// is lifted at 102 (Core applied to row 2), and the draw at row 3 charging A
// waits on the lift (row 7). The seat repair heals the lift: its told row
// carries the lift's stamp and the word repair, and the wait stands on it as
// on a pickup word; a repair of another stamp flags it. The final-fixes
// brief's step 9: the stamp decides, whatever the word.
func TestWait_ALiftTheSeatRepairHealedStandsOnItsStamp(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, c := range []struct {
		off  int64 // the repair's stamp past the lift's
		want string
	}{
		{0, "stands|%d|-1|true|its cart's own lift word followed"},
		{1, "flagged|%d|-1|true|its seat's next cart row was not its cart's lift"},
	} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-repair-heal-%d.line", i), fmt.Sprintf("REPAIR-HEAL-%d", i))
		a, s := w.cart("PART-A"), int64(100+10*i)
		w.arrive(s+1, a, 0)
		w.lift(s+2, a, 2)
		apply(t, db, w.station, w.page(1, "told", w.told("landing", s+1, a), "draw", w.consumeDraw(a, s+1),
			"draw", w.consumeDraw(a, s+1)))
		if got := w.verdicts(); len(got) != 2 || got[1] != fmt.Sprintf("3|draw|7|waits|%d|-1|true|", a) {
			t.Fatalf("before the repair: the verdicts are %q, want row 3 waiting on A's lift", got)
		}
		apply(t, db, w.station, w.page(4, "told", w.told("repair", s+2+c.off, 0)))
		if got, want := w.verdicts()[1], "3|draw|7|"+fmt.Sprintf(c.want, a); got != want {
			t.Errorf("a repair told at the lift's stamp %+d: row 3 is %q, want %q", c.off, got, want)
		}
	}
}

// TestFold_ADrawOnAnArrivalCountsAfterACountMadeBeforeIt: cart X stood at the
// seat and left (901, 902); cart B, moved at a node another station holds
// (903), is counted 9 at Core there, at no log row; then B arrives at the
// seat (904), and a "no cart" draw told 902 is charged to B (row 5). The
// draw places at B's arrival (verdictStaySQL: its stay, before its told
// stamp), after the count: B folds to 8. The purge, which reads the same
// stamp, keeps the draw, and B folds to 8 after it.
func TestFold_ADrawOnAnArrivalCountsAfterACountMadeBeforeIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-stay-stamp.line", "STAY-STAMP")
	x, b := w.cart("PART-A"), w.cart("PART-A")
	var elsewhere int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ('STAY-ELSEWHERE') RETURNING id`).Scan(&elsewhere),
		"another node")
	w.arrive(901, x, 0)
	w.lift(902, x, 0)
	_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES (903, $1, 'arrival', $2, 'edge-stay-elsewhere.line', 1, 0)`, b, elsewhere)
	testutil.MustNoErr(t, err, "B moved elsewhere")
	w.declare(b, 9, audit.OpCycleCount, 0)
	w.arrive(904, b, 0)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(0, 902)))
	if got, want := w.verdicts(), []string{fmt.Sprintf("1|draw|5|charged_to|%d|-1|true|", b)}; !reflect.DeepEqual(got,
		want) {
		t.Fatalf("the verdicts are %q, want row 5 charging B", got)
	}
	if f := w.fold(b); f.Count != 8 || f.Rows != 1 || f.From.Stamp != 903 {
		t.Errorf("B folds to %+v, want 8: its count of 9 at stamp 903, then the draw at its arrival, 904", f)
	}
	_, err = stationlog.PurgeOldVerdicts(db.DB, 1, time.Now().AddDate(0, 0, 30))
	testutil.MustNoErr(t, err, "the purge")
	if f := w.fold(b); f.Count != 8 || f.Rows != 1 {
		t.Errorf("after the purge B folds to %+v, want 8 still", f)
	}
}

// splitDraw is a catch-up draw's body at seat 11 of the node, read after a
// failed counter read: parts of PART-A by role as the count rule decides them
// for the seat's cart (0 for none) at count, told stamp told, with the seat's
// told stamp, cart (0 for none) and count before the stop.
func (w *judgedWorld) splitDraw(role protocol.ClaimRole, cart, told int64, parts, count int, toldBefore,
	cartBefore int64, countBefore int) json.RawMessage {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: role, Pack: 5000}, Part: "PART-A",
		Parts: parts, CartPresent: cart != 0, CartPart: "PART-A", CartPartRecorded: cart != 0, Count: count}
	b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told, "catch_up": "read_failed", "told_before": toldBefore,
		"cart_before": cartBefore, "count_before": countBefore})
	testutil.MustNoErr(w.t, err, "a catch-up draw")
	return b
}

// releaseRow is a RELEASE row's body at seat 11 of the node: cart released at
// count, as the Edge writes it (shingo-edge store.DB.ReleaseCount).
func (w *judgedWorld) releaseRow(cart int64, count int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"seat":11,"node":%q,"cart":%d,"count":%d}`, w.node, cart, count))
}

// applyRecorded applies page p as the apply takes it, recording what a
// catch-up's split took as used, "bin|parts|release row|charged to|rest".
func (w *judgedWorld) applyRecorded(p protocol.LogPage) []string {
	w.t.Helper()
	page := stationlog.DecodePage(w.station, p)
	got := []string{}
	page.Absorbed = func(_ *sql.Tx, a stationlog.Absorption) error {
		if a.Station != w.station || a.Era != p.Era || a.ID != p.First || a.Node != w.node {
			w.t.Errorf("a split recorded at %s %d/%d %s, want %s %d/%d %s", a.Station, a.Era, a.ID, a.Node,
				w.station, p.Era, p.First, w.node)
		}
		got = append(got, fmt.Sprintf("%d|%d|%d|%d|%d", a.Bin, a.Parts, a.Release, a.ChargedTo, a.Rest))
		return nil
	}
	res, err := w.db.ApplyLogPage(page, nil)
	testutil.MustNoErr(w.t, err, "apply the page")
	if res.Outcome != stationlog.Stored {
		w.t.Fatalf("the page at row %d: %+v, want stored", p.First, res)
	}
	return got
}

// TestCatchUp_TheNewBinIsChargedTheLumpLessWhatTheOldBinLost: cart X stands at
// the seat with 400 when its counter stops being read (100 on a produce seat);
// X leaves and B arrives, and the catch-up's lump of L is charged to B less
// what X's record lost inside the stretch, c − n (n − c on a produce seat),
// clamped to 0 and L: c the seat's count at the stop, n the count X's RELEASE
// declared, or c where X left with no release. The split took the rest as
// used from X, and says so; X's count, fold and declarations are not changed.
// A release before the stop left the seat at n, so it takes nothing; one
// below the told row of X's stay is not read. Before the final-fixes brief's
// step 7 B was charged the whole lump.
func TestCatchUp_TheNewBinIsChargedTheLumpLessWhatTheOldBinLost(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const charged = "a catch-up charged to the one cart that arrived while its counter was not read"
	consume, produce := protocol.ClaimRoleConsume, protocol.ClaimRoleProduce
	n := func(v int) *int { return &v }
	for i, c := range []struct {
		name     string
		role     protocol.ClaimRole
		c, l     int
		release  *int // X's RELEASE's count, nil for none
		noCart   bool // the seat held no cart at the stop: X left before it
		earlier  bool // X's RELEASE is below the told row of its stay at the stop
		want     int  // the parts B is charged
		absorbed string
	}{
		{"released empty in the stretch", consume, 400, 1000, n(0), false, false, 600, "%[1]d|400|2|%[2]d|600"},
		{"under count, a lump of 300", consume, 400, 300, n(0), false, false, 0, "%[1]d|300|2|%[2]d|0"},
		{"a typed partial", consume, 400, 1000, n(150), false, false, 750, "%[1]d|250|2|%[2]d|750"},
		{"released at the station's number", consume, 400, 1000, n(400), false, false, 1000, ""},
		{"released empty before the stop", consume, 0, 1000, n(0), false, false, 1000, ""},
		{"gone with no release", consume, 400, 1000, nil, false, false, 1000, ""},
		{"no cart at the stop", consume, 0, 1000, nil, true, false, 1000, ""},
		{"a release of an earlier stay", consume, 400, 1000, n(0), false, true, 1000, ""},
		{"produce, a typed count over the stop's", produce, 100, 1000, n(500), false, false, 600,
			"%[1]d|400|2|%[2]d|600"},
	} {
		s := int64(9100 + 100*i)
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-split-%d.line", i), fmt.Sprintf("SPLIT-%d", i))
		full, sign := 1000, -1
		if c.role == produce {
			full, sign = 0, 1
		}
		mk := func(n int) int64 {
			cart := w.cart("PART-A")
			w.declare(cart, n, audit.OpSetForProduction, 0)
			w.setCount(cart, n)
			return cart
		}
		x, b := mk(c.c), mk(full)
		w.arrive(s+1, x, 0)
		next, before, cartBefore := int64(1), s+1, x
		if c.earlier {
			apply(t, db, w.station, w.page(next, "release", w.releaseRow(x, *c.release)))
			next++
		}
		apply(t, db, w.station, w.page(next, "told", w.told("landing", s+1, x)))
		next++
		if c.release != nil && !c.earlier {
			apply(t, db, w.station, w.page(next, "release", w.releaseRow(x, *c.release)))
			w.declare(x, *c.release, audit.OpReleasedPartial, next)
			w.setCount(x, *c.release)
			next++
		}
		w.lift(s+2, x, 0)
		if c.noCart {
			apply(t, db, w.station, w.page(next, "told", w.told("pickup", s+2, 0)))
			next, before, cartBefore = next+1, s+2, 0
		}
		w.arrive(s+3, b, 0)
		xCount, xFold, xDecl := w.count(x), w.fold(x), w.declarations(x)
		got := w.applyRecorded(w.page(next, "draw", w.splitDraw(c.role, b, s+3, c.l, full, before, cartBefore, c.c)))
		want := []string{}
		if c.absorbed != "" {
			want = append(want, fmt.Sprintf(c.absorbed, x, b))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the split recorded %q, want %q", c.name, got, want)
		}
		if got, want := w.verdicts(), []string{fmt.Sprintf("%d|draw|2|charged_to|%d|%d|true|%s", next, b,
			sign*c.want, charged)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the catch-up's verdict is %q, want %q", c.name, got, want)
		}
		if f := w.fold(b); f.Count != full+sign*c.want {
			t.Errorf("%s: B folds to %+v, want %d", c.name, f, full+sign*c.want)
		}
		if w.count(x) != xCount || !reflect.DeepEqual(w.fold(x), xFold) || !reflect.DeepEqual(w.declarations(x), xDecl) {
			t.Errorf("%s: X is %d, %+v, %q after the catch-up, want as before: %d, %+v, %q", c.name, w.count(x),
				w.fold(x), w.declarations(x), xCount, xFold, xDecl)
		}
	}
}

// TestCatchUp_AReleaseInsideTheStretchIsNotTakenOffTwice: cart X stands at the
// seat with 400 when its counter stops being read, and is released in the
// stretch with no swap; the catch-up of L stands on X (row 3), after the
// release's count. The release took c − n off X already, so the draw takes
// only the rest: typed 150 with a lump of 300, X ends at 100, not -150. No
// count goes onto a bin a person cleared: released empty, a lump of 300 takes
// nothing; a lump of 1,000 counts past what X held, so the draw is flagged,
// keeping the rest, 600, and X stays at 0. At the station's number it is as
// before. Before the final-fixes brief's step 7 each stood with the whole lump.
func TestCatchUp_AReleaseInsideTheStretchIsNotTakenOffTwice(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const cleared = "a catch-up that counted past what its seat's cart held when a person cleared it"
	for i, c := range []struct {
		name     string
		n, l     int
		op       string
		want     string // the catch-up's verdict past its row
		fold     int
		absorbed string
	}{
		{"typed 150, a lump of 300", 150, 300, audit.OpReleasedPartial, "3|stands|%d|-50|-|", 100, "%[1]d|250|2|%[1]d|50"},
		{"released empty, a lump of 300", 0, 300, audit.OpReleasedEmpty, "3|stands|%d|0|-|", 0, "%[1]d|300|2|%[1]d|0"},
		{"released empty, a lump of 1,000", 0, 1000, audit.OpReleasedEmpty, "2|flagged|%d|-600|true|" + cleared, 0,
			"%[1]d|400|2|0|600"},
		{"at the station's number, a lump of 300", 400, 300, audit.OpReleasedPartial, "3|stands|%d|-300|-|", 100, ""},
	} {
		s := int64(9900 + 100*i)
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-inside-%d.line", i), fmt.Sprintf("INSIDE-%d", i))
		x := w.cart("PART-A")
		w.declare(x, 400, audit.OpSetForProduction, 0)
		w.setCount(x, 400)
		w.arrive(s+1, x, 0)
		apply(t, db, w.station, w.page(1, "told", w.told("landing", s+1, x), "release", w.releaseRow(x, c.n)))
		w.declare(x, c.n, c.op, 2)
		w.setCount(x, c.n)
		got := w.applyRecorded(w.page(3, "draw", w.splitDraw(protocol.ClaimRoleConsume, x, s+1, c.l, c.n, s+1, x, 400)))
		want := []string{}
		if c.absorbed != "" {
			want = append(want, fmt.Sprintf(c.absorbed, x))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the split recorded %q, want %q", c.name, got, want)
		}
		if got, want := w.verdicts(), []string{"3|draw|" + fmt.Sprintf(c.want, x)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the catch-up's verdict is %q, want %q", c.name, got, want)
		}
		if f := w.fold(x); f.Count != c.fold || f.Flagged != 0 {
			t.Errorf("%s: X folds to %+v, want %d", c.name, f, c.fold)
		}
		if n := w.count(x); n != c.fold {
			t.Errorf("%s: X counts %d, want %d", c.name, n, c.fold)
		}
	}
}

// TestCatchUp_TheOldBinsEndIsRecordedOnceOnEveryArm: X stands at the seat when
// its counter stops, and its RELEASE in the stretch takes 400 off it (consume:
// 400 to 0, or 500 to 100 where X stays uncleared; produce: 100 to 500). A
// catch-up of 1,000 then lands on each arm: charged to B, the one arrival; on
// X at the seat; flagged on X cleared there; on no bin, X lifted and nothing
// come; flagged across two arrivals; charged to X come back. On every arm the
// 400 are recorded once and the rest, 600, lands once: on the bin charged, or
// kept on a verdict that moves none. A produce release that clears takes
// nothing off, so the cleared arm has no produce twin. Before, the arms moving
// no bin recorded nothing and kept no parts, and X come back took the lump.
func TestCatchUp_TheOldBinsEndIsRecordedOnceOnEveryArm(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	consume, produce := protocol.ClaimRoleConsume, protocol.ClaimRoleProduce
	type arm struct {
		name string
		// place writes the placements after X's arrival at s+1 and X's release,
		// carts made by mk, and answers the seat's cart and told stamp on the
		// draw and the cart the rest should land on (0 for none).
		place func(w *judgedWorld, mk func(int) int64, s, x int64, full int) (seat, told, on int64)
		want  string // the verdict's row and verdict
	}
	charged := arm{"charged to the one arrival", func(w *judgedWorld, mk func(int) int64, s, x int64, full int) (int64,
		int64, int64) {
		b := mk(full)
		w.lift(s+2, x, 0)
		w.arrive(s+3, b, 0)
		return b, s + 3, b
	}, "2|charged_to"}
	onSeat := arm{"standing on X at the seat", func(_ *judgedWorld, _ func(int) int64, s, x int64, _ int) (int64, int64,
		int64) {
		return x, s + 1, x
	}, "3|stands"}
	cleared := arm{"flagged on X cleared at the seat", func(_ *judgedWorld, _ func(int) int64, s, x int64, _ int) (int64,
		int64, int64) {
		return x, s + 1, 0
	}, "2|flagged"}
	noBin := arm{"standing on no bin, X lifted and nothing arrived", func(w *judgedWorld, _ func(int) int64, s, x int64,
		_ int) (int64, int64, int64) {
		w.lift(s+2, x, 0)
		return 0, s + 2, 0
	}, "3|stands"}
	twoArrivals := arm{"flagged across two arrivals", func(w *judgedWorld, mk func(int) int64, s, x int64, full int) (int64,
		int64, int64) {
		a, b := mk(full), mk(full)
		w.lift(s+2, x, 0)
		w.arrive(s+3, a, 0)
		w.lift(s+4, a, 0)
		w.arrive(s+5, b, 0)
		return b, s + 5, 0
	}, "2|flagged"}
	cameBack := arm{"charged to X come back as the one arrival", func(w *judgedWorld, _ func(int) int64, s, x int64,
		full int) (int64, int64, int64) {
		w.lift(s+2, x, 0)
		w.declare(x, full, audit.OpSetForProduction, 0)
		w.setCount(x, full)
		w.arrive(s+3, x, 0)
		return x, s + 3, x
	}, "2|charged_to"}
	i := 0
	for _, c := range []struct {
		role protocol.ClaimRole
		c, n int
		arm  arm
	}{
		{consume, 400, 0, charged}, {consume, 500, 100, onSeat}, {consume, 400, 0, cleared},
		{consume, 400, 0, noBin}, {consume, 400, 0, twoArrivals}, {consume, 400, 0, cameBack},
		{produce, 100, 500, charged}, {produce, 100, 500, onSeat}, {produce, 100, 500, noBin},
		{produce, 100, 500, twoArrivals}, {produce, 100, 500, cameBack},
	} {
		i++
		name := fmt.Sprintf("%s, %s", c.role, c.arm.name)
		s := int64(20000 + 100*i)
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-end-once-%d.line", i), fmt.Sprintf("END-ONCE-%d", i))
		full, sign := 1000, int64(-1)
		if c.role == produce {
			full, sign = 0, 1
		}
		mk := func(n int) int64 {
			cart := w.cart("PART-A")
			w.declare(cart, n, audit.OpSetForProduction, 0)
			w.setCount(cart, n)
			return cart
		}
		x := mk(c.c)
		w.arrive(s+1, x, 0)
		apply(t, db, w.station, w.page(1, "told", w.told("landing", s+1, x), "release", w.releaseRow(x, c.n)))
		w.declare(x, c.n, audit.OpReleasedPartial, 2)
		w.setCount(x, c.n)
		seat, told, on := c.arm.place(w, mk, s, x, full)
		next := int64(3)
		if seat == 0 {
			apply(t, db, w.station, w.page(next, "told", w.told("pickup", told, 0)))
			next++
		}
		count := c.n
		if seat != x {
			count = full
		}
		got := w.applyRecorded(w.page(next, "draw", w.splitDraw(c.role, seat, told, 1000, count, s+1, x, c.c)))
		if want := []string{fmt.Sprintf("%d|400|2|%d|600", x, on)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the split recorded %q, want %q: X's end took 400 off, recorded once, and the rest is 600",
				name, got, want)
		}
		vs := w.verdicts()
		if len(vs) == 0 {
			t.Fatalf("%s: no verdicts", name)
		}
		v := strings.Split(vs[len(vs)-1], "|")
		cart := "-"
		if on != 0 {
			cart = fmt.Sprint(on)
		} else if seat != 0 {
			cart = fmt.Sprint(seat)
		}
		if got, want := strings.Join(v[2:6], "|"), fmt.Sprintf("%s|%s|%d", c.arm.want, cart, sign*600); got != want {
			t.Errorf("%s: the catch-up's verdict is %q, want %q: the rest once, on the bin it charges or on none",
				name, vs[len(vs)-1], want)
		}
	}
}

// made is a new cart of part made through Core's create door
// (store.DB.CreateBinsAt) at no node, then labelled with part as an empty
// carrier's label is written, which declares no count.
func (w *judgedWorld) made(part string) int64 {
	w.t.Helper()
	b := &bins.Bin{BinTypeID: testdb.SetupStandardData(w.t, w.db).BinType.ID, Status: domain.BinStatusAvailable}
	testutil.MustNoErr(w.t, w.db.CreateBinsAt([]*bins.Bin{b}, nil), "make a cart")
	_, err := w.db.Exec(`UPDATE bins SET payload_code = $2 WHERE id = $1`, b.ID, part)
	testutil.MustNoErr(w.t, err, "label the cart")
	return b.ID
}

// TestCorrection_ABinMadeSinceTheUpgradeIsCorrectedWhenASplitChargesIt: X
// stands at a produce seat with 100 when its counter stops being read and a
// person releases it at 500 in the stretch; X is lifted and B, made through
// Core's create door and never counted, is delivered empty, the one arrival. The
// catch-up of 1,000 parts read late carries X and its 100: X's end took 400,
// and B is charged the rest, 600. B's creation declared it at 0, so it gets a
// count correction, 600 as of the page's row; before every bin was declared at
// its creation it got none (recountCarts passes a cart with no declaration).
func TestCorrection_ABinMadeSinceTheUpgradeIsCorrectedWhenASplitChargesIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-made-split.line", "MADE-SPLIT")
	x := w.cart("PART-A")
	w.declare(x, 100, audit.OpSetForProduction, 0)
	w.setCount(x, 100)
	const s = 30000
	w.arrive(s+1, x, 0)
	apply(t, db, w.station, w.page(1, "told", w.told("landing", s+1, x), "release", w.releaseRow(x, 500)))
	w.declare(x, 500, audit.OpReleasedPartial, 2)
	w.setCount(x, 500)
	w.lift(s+2, x, 0)
	b := w.made("PART-A")
	w.arrive(s+3, b, 0)
	apply(t, db, w.station, w.page(3, "draw", w.splitDraw(protocol.ClaimRoleProduce, b, s+3, 1000, 0, s+1, x, 100)))
	if got, want := w.corrections(), []string{fmt.Sprintf("count|-|%d|600|1|3|held", b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("the corrections are %q, want %q: B made at 0 and charged the rest, 600", got, want)
	}
	if f := w.fold(b); !f.Declared || f.From.Op != "created" || f.Count != 600 {
		t.Errorf("B folds to %+v, want 600 from its creation's declaration of 0", f)
	}
}

// foldDecl is a count declared for a cart, as bin_declarations holds it
// (station "" for none; edge for a row the Edge named).
type foldDecl struct {
	count       int
	station     string
	era, anchor int64
	stamp       int64
	edge        bool
}

// foldRow is a verdict on a row of a station's log charging a cart, as
// station_log_verdicts holds it; a stay or told of 0 is NULL.
type foldRow struct {
	station    string
	era, id    int64
	kind       string
	row        any
	verdict    string
	parts      int
	stay, told int64
}

// insertFold stores a cart's declarations, in order, and its verdicts, each
// with a row of the log that charged the cart one part.
func insertFold(t *testing.T, db *store.DB, cart int64, decls []foldDecl, vs []foldRow, declsFirst bool) {
	t.Helper()
	declare := func() {
		for _, d := range decls {
			_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
				VALUES ($1, $2, 'cycle_count', NULLIF($3, ''), CASE WHEN $3 <> '' THEN $4::bigint END,
				        CASE WHEN $3 <> '' THEN $5::bigint END, $6, $7)`,
				cart, d.count, d.station, d.era, d.anchor, d.edge, d.stamp)
			testutil.MustNoErr(t, err, "a declaration")
		}
	}
	if declsFirst {
		declare()
	}
	for _, v := range vs {
		body := `{"count":1,"in":{},"out":{"kind":"charged","charge":1}}`
		_, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			v.station, v.era, v.id, v.kind, body)
		testutil.MustNoErr(t, err, "a row of the log")
		_, err = db.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, m6_row, verdict, cart, parts, stay_seq, told)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9::bigint, 0), NULLIF($10::bigint, 0))`,
			v.station, v.era, v.id, v.kind, v.row, v.verdict, cart, v.parts, v.stay, v.told)
		testutil.MustNoErr(t, err, "a verdict")
	}
	if !declsFirst {
		declare()
	}
}

// foldBoth is each cart's fold, checked against the whole read's
// (stationlog.WholeFoldForTest): the bounded read should count every cart as
// it does.
func foldBoth(t *testing.T, db *store.DB, carts ...int64) map[int64]stationlog.Folded {
	t.Helper()
	got, err := stationlog.FoldCarts(db.DB, carts)
	testutil.MustNoErr(t, err, "fold the carts")
	whole, err := stationlog.WholeFoldForTest(db.DB, carts)
	testutil.MustNoErr(t, err, "fold the carts whole")
	for _, c := range carts {
		if got[c] != whole[c] {
			t.Errorf("cart %d folds to %+v, and to %+v over every verdict it has: the read left out a row its count "+
				"needs, or took one before it", c, got[c], whole[c])
		}
	}
	return got
}

// TestFold_TheReadTakesTheRowsAfterTheLatestCount: which verdicts a cart's
// count adds, one rule a case. At the count's own station a later row is after
// it, whatever its stay; anywhere else, or for a count at no station, a later
// stay is, whatever its row. Each case folds the same with its rows stored
// before its counts and after them: a row that arrives late, or a count that
// does, changes nothing.
func TestFold_TheReadTakesTheRowsAfterTheLatestCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	draw := func(station string, era, id, stay int64) foldRow {
		return foldRow{station, era, id, "draw", 3, stationlog.VerdictStands, -1, stay, stay}
	}
	for i, c := range []struct {
		name    string
		decls   []foldDecl
		rows    []foldRow
		first   []int64 // era 2 rows of station A that are a counter's first count since the close
		count   int
		added   int
		flagged int
	}{
		{"at its station, the rows above its row", []foldDecl{{50, "A", 1, 10, 100, true}},
			[]foldRow{draw("A", 1, 9, 100), draw("A", 1, 10, 100), draw("A", 1, 11, 100)}, nil, 49, 1, 0},
		{"at its station, a later row of an earlier stay", []foldDecl{{50, "A", 1, 10, 100, false}},
			[]foldRow{draw("A", 1, 12, 90)}, nil, 49, 1, 0},
		{"at its station, an earlier row of a later stay", []foldDecl{{50, "A", 1, 10, 100, false}},
			[]foldRow{draw("A", 1, 8, 150)}, nil, 50, 0, 0},
		{"at another station, the later stays", []foldDecl{{50, "A", 1, 10, 100, true}},
			[]foldRow{draw("B", 1, 5, 101), draw("B", 1, 500, 100), draw("B", 1, 501, 99)}, nil, 49, 1, 0},
		{"at two stations, each by its own rule", []foldDecl{{50, "A", 1, 10, 100, false}},
			[]foldRow{draw("A", 1, 11, 100), draw("A", 1, 12, 110), draw("B", 1, 11, 100), draw("B", 1, 12, 110)}, nil, 47, 3, 0},
		{"at no station, the later stays", []foldDecl{{50, "", 0, 0, 100, false}},
			[]foldRow{draw("A", 1, 900, 100), draw("A", 1, 1, 101), draw("B", 1, 1, 101)}, nil, 48, 2, 0},
		{"at a station with no page yet, every row of its live eras", []foldDecl{{50, "A", 0, 0, 100, false}},
			[]foldRow{draw("A", protocol.LogEraDrawsHistory, 7, 150), draw("A", 1, 1, 100)}, nil, 49, 1, 0},
		{"the history rows of its station are before it", []foldDecl{{50, "A", 1, 2, 100, false}},
			[]foldRow{draw("A", protocol.LogEraDrawsHistory, 900, 100), draw("A", protocol.LogEraReadingsHistory, 901, 100)},
			nil, 50, 0, 0},
		{"a later era is after it, whatever the row", []foldDecl{{50, "A", 1, 10, 100, false}},
			[]foldRow{draw("A", 2, 1, 100), draw("A", 2, 2, 100)}, []int64{2}, 49, 1, 0},
		{"an earlier era is before it, whatever the row", []foldDecl{{50, "A", 2, 3, 100, false}},
			[]foldRow{draw("A", 1, 50, 100), draw("A", 2, 4, 100)}, nil, 49, 1, 0},
		{"the highest row is the latest count, not the last to arrive",
			[]foldDecl{{30, "A", 1, 20, 100, true}, {50, "A", 1, 10, 100, true}},
			[]foldRow{draw("A", 1, 15, 100), draw("A", 1, 21, 100)}, nil, 29, 1, 0},
		{"a later stay's count is the latest, whatever its row",
			[]foldDecl{{30, "B", 1, 3, 101, true}, {50, "A", 1, 20, 100, true}},
			[]foldRow{draw("A", 1, 25, 101), draw("B", 1, 4, 101), draw("B", 1, 2, 101)}, nil, 29, 1, 0},
		{"of one stay's counts at two stations, the last written",
			[]foldDecl{{30, "A", 1, 5, 100, true}, {50, "B", 1, 9, 100, true}},
			[]foldRow{draw("A", 1, 6, 100), draw("B", 1, 10, 100)}, nil, 49, 1, 0},
		{"a charge on the cart that arrived, by its arrival", []foldDecl{{50, "", 0, 0, 100, false}},
			[]foldRow{{"A", 1, 1, "draw", 5, stationlog.VerdictChargedTo, -2, 120, 90},
				{"A", 1, 2, "draw", 5, stationlog.VerdictChargedTo, -3, 90, 120}}, nil, 48, 1, 0},
		{"a row with no stay, by its told stamp", []foldDecl{{50, "", 0, 0, 100, false}},
			[]foldRow{{"A", 1, 1, "draw", 1, stationlog.VerdictStands, -1, 0, 120},
				{"A", 1, 2, "draw", 1, stationlog.VerdictStands, -1, 0, 90},
				{"A", 1, 3, "draw", 1, stationlog.VerdictStands, -1, 0, 0}}, nil, 49, 1, 0},
		{"a hold carried on and parts captured off", []foldDecl{{50, "A", 1, 10, 100, true}},
			[]foldRow{{"A", 1, 9, "hold_carried", 3, stationlog.VerdictStands, 4, 100, 100},
				{"A", 1, 11, "hold_carried", 3, stationlog.VerdictStands, 4, 100, 100},
				{"A", 1, 10, "capture", nil, stationlog.VerdictStands, -6, 0, 0},
				{"A", 1, 12, "capture", nil, stationlog.VerdictStands, -6, 0, 0}}, nil, 48, 2, 0},
		{"the flagged rows after it, not a catch-up's, and no waiting row", []foldDecl{{50, "A", 1, 10, 100, true}},
			[]foldRow{{"A", 1, 9, "draw", 8, stationlog.VerdictFlagged, 0, 100, 100},
				{"A", 1, 11, "draw", 8, stationlog.VerdictFlagged, 0, 100, 100},
				{"A", 1, 12, "hold_carried", 4, stationlog.VerdictFlagged, 0, 100, 100},
				{"A", 1, 13, "draw", stationlog.RowCatchUp, stationlog.VerdictFlagged, -5, 100, 100},
				{"A", 1, 14, "draw", 7, stationlog.VerdictWaits, -1, 100, 100},
				{"B", 1, 11, "draw", 8, stationlog.VerdictFlagged, 0, 100, 100}}, nil, 50, 0, 2},
		{"no count declared, every row", nil,
			[]foldRow{draw("A", 1, 1, 100), draw("B", 1, 1, 90), {"A", 1, 2, "draw", 1, stationlog.VerdictStands, -1, 0, 0},
				draw("A", protocol.LogEraDrawsHistory, 1, 0)}, nil, -4, 4, 0},
	} {
		for _, declsFirst := range []bool{true, false} {
			at := func(s string) string {
				if s == "" {
					return ""
				}
				return fmt.Sprintf("edge-after-%d-%t-%s.line", i, declsFirst, strings.ToLower(s))
			}
			decls, vs := slices.Clone(c.decls), slices.Clone(c.rows)
			for j := range decls {
				decls[j].station = at(decls[j].station)
			}
			for j := range vs {
				vs[j].station = at(vs[j].station)
			}
			cart := int64(10*i + 1)
			if declsFirst {
				cart++
			}
			for _, id := range c.first {
				_, err := db.Exec(`INSERT INTO station_log_first_since_close (station_uid, era, id) VALUES ($1, 2, $2)`, at("A"), id)
				testutil.MustNoErr(t, err, "a first count since the close")
			}
			insertFold(t, db, cart, decls, vs, declsFirst)
			if f := foldBoth(t, db, cart)[cart]; f.Count != c.count || f.Rows != c.added || f.Flagged != c.flagged ||
				f.Declared != (len(decls) > 0) {
				t.Errorf("%s (counts stored first: %t): the cart folds to %+v, want %d from %d rows with %d parts not placed",
					c.name, declsFirst, f, c.count, c.added, c.flagged)
			}
		}
	}
}

// TestFold_TheBoundedReadCountsEveryCartAsTheWholeRead: sixty carts with
// counts and verdicts drawn at random (a fixed seed) over three stations, four
// eras, few rows and few stamps, so ties are common: the bounded read and the
// whole one give every cart the same fold. Half the rows should be before
// their cart's count and half after, so neither answer is the trivial one.
func TestFold_TheBoundedReadCountsEveryCartAsTheWholeRead(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	rng := rand.New(rand.NewPCG(47, 1))
	pick := func(vs ...int64) int64 { return vs[rng.IntN(len(vs))] }
	stations := []string{"edge-any-a.line", "edge-any-b.line", "edge-any-c.line"}
	ids := map[string]int64{}
	var carts []int64
	total := 0
	for cart := int64(1); cart <= 60; cart++ {
		carts = append(carts, cart)
		var decls []foldDecl
		for n := rng.IntN(4); n > 0; n-- {
			d := foldDecl{count: rng.IntN(100), stamp: pick(100, 101, 102, 103), edge: rng.IntN(2) == 0}
			if rng.IntN(3) > 0 {
				d.station, d.era, d.anchor = stations[rng.IntN(3)], pick(0, 1, 2), cart*20+pick(-10, 0, 10)
			}
			decls = append(decls, d)
		}
		var vs []foldRow
		for n := 5 + rng.IntN(20); n > 0; n-- {
			station, era := stations[rng.IntN(3)], pick(protocol.LogEraDrawsHistory, 1, 1, 2, 2)
			id := cart*20 + int64(rng.IntN(20)) - 10
			key := fmt.Sprint(station, era, "/", id)
			if ids[key]++; ids[key] > 1 {
				continue
			}
			v := foldRow{station, era, id, "draw", 3, stationlog.VerdictStands, -1 - rng.IntN(5), pick(0, 99, 100, 101, 102, 103, 104),
				pick(0, 100, 102, 104)}
			switch rng.IntN(6) {
			case 0:
				v.row, v.verdict, v.parts = 8, stationlog.VerdictFlagged, 0
			case 1:
				v.row, v.verdict = 5, stationlog.VerdictChargedTo
			case 2:
				v.kind, v.row = "capture", nil
			}
			vs = append(vs, v)
		}
		total += len(vs)
		insertFold(t, db, cart, decls, vs, rng.IntN(2) == 0)
	}
	after := 0
	for _, f := range foldBoth(t, db, carts...) {
		after += f.Rows + f.Flagged
	}
	if after < total/4 || after > total*3/4 {
		t.Errorf("%d of %d rows are after their cart's count: change the draw, since it no longer asks both answers", after, total)
	}
}
