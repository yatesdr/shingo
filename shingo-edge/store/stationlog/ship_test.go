package stationlog_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// keys is every row's key, in key order.
func keys(t *testing.T, db *store.DB) []stationlog.Ref {
	t.Helper()
	rows, err := db.Query(`SELECT era, id FROM station_log ORDER BY era, id`)
	testutil.MustNoErr(t, err, "read the keys")
	defer rows.Close()
	var out []stationlog.Ref
	for rows.Next() {
		var r stationlog.Ref
		testutil.MustNoErr(t, rows.Scan(&r.Era, &r.ID), "scan a key")
		out = append(out, r)
	}
	testutil.MustNoErr(t, rows.Err(), "the keys")
	return out
}

// put writes a row of kind at (era, id) with body, as a test's fixture.
func put(t *testing.T, db *store.DB, era, id int64, kind, body string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (?, ?, ?, ?)`, era, id, kind, body)
	testutil.MustNoErr(t, err, fmt.Sprintf("row %d/%d", era, id))
}

// TestStationLog_RowsAfterStopsAtAHole pins the page read: the rows after a
// key in id order, at most the limit, cut before a missing id, so a page is
// never sent across a hole; a start row's mark is read back by StartsIn, and
// Oldest is the lowest id above a key. The fixture's hole at 4 stands in for
// rows a purge took.
func TestStationLog_RowsAfterStopsAtAHole(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, id := range []int64{2, 3, 5, 6} {
		put(t, db, 1, id, "reading", `{"at":"x"}`)
	}
	put(t, db, 1, 7, protocol.LogKindStart, `{"mark":"m7","at":"x"}`)
	ids := func(rows []stationlog.Row) []int64 {
		var out []int64
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	for _, c := range []struct {
		after int64
		limit int
		want  string
	}{
		{1, 10, "[2 3]"}, {3, 10, "[]"}, {4, 10, "[5 6 7]"}, {4, 2, "[5 6]"}, {7, 10, "[]"},
	} {
		rows, err := stationlog.RowsAfter(db.DB, 1, c.after, c.limit)
		testutil.MustNoErr(t, err, "rows after")
		if got := fmt.Sprint(ids(rows)); got != c.want {
			t.Errorf("after %d (limit %d): ids %s, want %s", c.after, c.limit, got, c.want)
		}
	}
	rows, err := stationlog.RowsAfter(db.DB, 1, 6, 1)
	testutil.MustNoErr(t, err, "row 7")
	if len(rows) != 1 || rows[0].Kind != protocol.LogKindStart || string(rows[0].Body) != `{"mark":"m7","at":"x"}` {
		t.Errorf("row 7 read as %+v", rows)
	}
	starts, err := stationlog.StartsIn(db.DB, 1, 0, 7)
	testutil.MustNoErr(t, err, "starts")
	if fmt.Sprint(starts) != "[{7 m7}]" {
		t.Errorf("starts %v, want [{7 m7}]", starts)
	}
	if oldest, err := stationlog.Oldest(db.DB, 1, 0); err != nil || oldest != 2 {
		t.Errorf("oldest = %d, %v; want 2", oldest, err)
	}
	if oldest, err := stationlog.Oldest(db.DB, 2, 0); err != nil || oldest != 0 {
		t.Errorf("oldest of an empty era = %d, %v; want 0", oldest, err)
	}
}

// TestStationLog_RekeyMovesTheRowsFromThePointIntoTheNextEra pins the re-key
// (design M12): era 1's rows from 4 on become era 2's 1, 2, 3 with their kind
// and body, the rows below 4 stay, and the next row appended lands in era 2
// at 4. A second re-key into era 2, which now holds rows, is refused and moves
// nothing.
func TestStationLog_RekeyMovesTheRowsFromThePointIntoTheNextEra(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i := 1; i <= 6; i++ {
		_, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: fmt.Sprintf("t%d", i)})
		testutil.MustNoErr(t, err, "append")
	}
	moved, err := stationlog.Rekey(db.DB, 1, 4, 2)
	testutil.MustNoErr(t, err, "re-key")
	if moved != 3 {
		t.Errorf("moved %d rows, want 3", moved)
	}
	if got := fmt.Sprint(keys(t, db)); got != "[{1 1} {1 2} {1 3} {2 1} {2 2} {2 3}]" {
		t.Errorf("keys after the re-key: %s", got)
	}
	var body string
	testutil.MustNoErr(t, db.QueryRow(`SELECT body FROM station_log WHERE era = 2 AND id = 1`).Scan(&body), "era 2 row 1")
	if body != `{"at":"t4"}` {
		t.Errorf("era 2's row 1 is %s, want era 1's row 4", body)
	}
	next, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "t7"})
	testutil.MustNoErr(t, err, "append after")
	if next != (stationlog.Ref{Era: 2, ID: 4}) {
		t.Errorf("the next row is %+v, want era 2 id 4", next)
	}
	if moved, err := stationlog.Rekey(db.DB, 1, 1, 2); err == nil || moved != 0 {
		t.Errorf("a re-key into era 2, which holds rows: moved %d, err %v; want refused", moved, err)
	}
	if got := len(keys(t, db)); got != 7 {
		t.Errorf("%d rows after the refused re-key, want 7", got)
	}
}

// TestStationLog_PurgeKeepsTheFloorTheHeadAndTheLastDays pins the purge: a row
// goes only when it is at or below the floor and a timed row at or after it
// was written before the cutoff. The fixture: era 1 (closed, ids 1-3, old),
// then era 2 with readings dated day 1 to day 6 at ids 1, 3, 5, 7, 9, 11, a
// draw (no time) after each, and a reading of day 7 at 13, the head. Cutoff
// day 4: with the floor at era 2 row 9 the rows through era 2's 5 go (the
// draw at 6 waits for the reading at 7, of day 4); with the floor at era 2
// row 4, only through 3. The head is never purged, whatever the floor.
func TestStationLog_PurgeKeepsTheFloorTheHeadAndTheLastDays(t *testing.T) {
	t.Parallel()
	day := func(d int) string {
		return stationlog.Stamp(time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC))
	}
	seed := func(t *testing.T) *store.DB {
		db := testdb.Open(t)
		for id := int64(1); id <= 3; id++ {
			put(t, db, 1, id, "reading", `{"at":"`+day(1)+`"}`)
		}
		for d := 1; d <= 6; d++ {
			id := int64(2*d - 1)
			put(t, db, 2, id, "reading", `{"at":"`+day(d)+`"}`)
			put(t, db, 2, id+1, "draw", `{"seat":1}`)
		}
		return db
	}
	cutoff := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name      string
		floor     stationlog.Ref
		cutoff    time.Time
		wantFirst stationlog.Ref
		wantN     int64
	}{
		{"floor above the cutoff's rows", stationlog.Ref{Era: 2, ID: 9}, cutoff, stationlog.Ref{Era: 2, ID: 6}, 8},
		{"floor below them", stationlog.Ref{Era: 2, ID: 4}, cutoff, stationlog.Ref{Era: 2, ID: 4}, 6},
		{"floor in the closed era", stationlog.Ref{Era: 1, ID: 2}, cutoff, stationlog.Ref{Era: 1, ID: 3}, 2},
		{"nothing old enough", stationlog.Ref{Era: 2, ID: 12}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), stationlog.Ref{Era: 1, ID: 1}, 0},
		{"floor past the head, all old", stationlog.Ref{Era: 9, ID: 99}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), stationlog.Ref{Era: 2, ID: 12}, 14},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := seed(t)
			put(t, db, 2, 13, "reading", `{"at":"`+day(7)+`"}`) // a timed head
			n, _, err := stationlog.Purge(db.DB, c.floor, c.cutoff)
			testutil.MustNoErr(t, err, "purge")
			left := keys(t, db)
			if n != c.wantN || len(left) == 0 || left[0] != c.wantFirst {
				t.Errorf("purged %d, oldest left %v; want %d purged, oldest %+v", n, left, c.wantN, c.wantFirst)
			}
			if len(left) == 0 || left[len(left)-1] != (stationlog.Ref{Era: 2, ID: 13}) {
				t.Errorf("the head went: left %v", left)
			}
		})
	}
}

// TestStationLog_PurgeKeepsTheRowAClosedSeatReadsItsCartFrom pins the purge's
// one keep below the floor and the cutoff: the row a seat with no cart open
// reads its closed cart from (ClosedCartSQL), however old, so a cart a RELEASE
// closed stays closed through any purge. Seat 1's cart 7001 is closed at row
// 2; seat 2's 7002 at row 3, lifted at row 5; seat 3's 7003 at row 4, with a
// cart open now. Every row is older than the cutoff but the head (row 9).
func TestStationLog_PurgeKeepsTheRowAClosedSeatReadsItsCartFrom(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	day := func(d int) string {
		return stationlog.Stamp(time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC))
	}
	_, err := db.Exec(`INSERT INTO process_node_runtime_states (process_node_id, active_bin_id) VALUES (1, NULL), (2, NULL), (3, 7300)`)
	testutil.MustNoErr(t, err, "seats 1 and 2 with no cart open, seat 3 with one")
	closes := func(seat, cart int) string {
		return fmt.Sprintf(`{"seat":%d,"cart":%d,"close":true,"after":{"cart":%d,"closed":true}}`, seat, cart, cart)
	}
	put(t, db, 1, 1, "reading", `{"at":"`+day(1)+`"}`)
	put(t, db, 1, 2, "release", closes(1, 7001))
	put(t, db, 1, 3, "release", closes(2, 7002))
	put(t, db, 1, 4, "release", closes(3, 7003))
	put(t, db, 1, 5, "leave", `{"seat":2,"cart":7002,"after":{"cart":null,"closed":false}}`)
	put(t, db, 1, 6, "reading", `{"at":"`+day(2)+`"}`)
	put(t, db, 1, 7, "draw", `{"seat":1}`)
	put(t, db, 1, 8, "reading", `{"at":"`+day(3)+`"}`)
	put(t, db, 1, 9, "reading", `{"at":"`+day(9)+`"}`)
	n, _, err := stationlog.Purge(db.DB, stationlog.Ref{Era: 9, ID: 99}, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	testutil.MustNoErr(t, err, "purge")
	left := keys(t, db)
	if n != 7 || fmt.Sprint(left) != "[{1 2} {1 9}]" {
		t.Errorf("purged %d, left %v; want 7 purged and seat 1's RELEASE row and the head left", n, left)
	}
	for seat, want := range map[int64]int64{1: 7001, 2: 0, 3: 0} {
		var closed int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(`+stationlog.ClosedCartSQL("rs")+`, 0)
			FROM process_node_runtime_states rs WHERE process_node_id = ?`, seat).Scan(&closed), "the closed cart")
		if closed != want {
			t.Errorf("after the purge seat %d reads closed cart %d, want %d: the purge took the row the seat "+
				"reads its closed cart from, and the cart a RELEASE closed reads as gone", seat, closed, want)
		}
	}
}

// TestStationLog_TheHistoryShipsWhatTheTickShipperWouldHaveInRuns pins the
// stream of the readings history: with no stream's start there is none; the
// rows below the start that the old tick shipper would have sent (a delta
// above zero and a style) come newest first, a run of consecutive ids at a
// time, in id order within it, cut below the first that does not follow its
// successor; the start only moves down (decision D24).
func TestStationLog_TheHistoryShipsWhatTheTickShipperWouldHaveInRuns(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	h := protocol.LogEraReadingsHistory
	put(t, db, h, 3, "reading", `{"process":1,"point":1,"style":1,"value":1,"delta":1,"at":"x"}`)
	put(t, db, h, 5, "reading", `{"process":1,"point":1,"style":1,"value":2,"delta":1,"at":"x"}`)
	put(t, db, h, 6, "reading", `{"process":1,"point":1,"style":1,"value":3,"delta":1,"at":"x"}`)
	put(t, db, h, 7, "reading", `{"process":1,"point":1,"style":0,"value":4,"delta":1,"at":"x"}`)
	put(t, db, h, 8, "reading", `{"process":1,"point":1,"style":1,"value":0,"delta":0,"anomaly":"reset","at":"x"}`)
	put(t, db, h, 9, "reading", `{"process":1,"point":1,"style":1,"value":5,"delta":5,"anomaly":"jump","at":"x"}`)
	put(t, db, h, 10, "reading", `{"process":1,"point":1,"style":1,"value":6,"delta":1,"at":"x"}`)
	put(t, db, 1, 11, "reading", `{"process":1,"point":1,"style":1,"value":7,"delta":1,"at":"x"}`)
	if _, ok, err := stationlog.HistorySent(db.DB); err != nil || ok {
		t.Errorf("with no stream's start: ok %t, err %v; want no stream", ok, err)
	}
	_, err := db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, 11)`)
	testutil.MustNoErr(t, err, "the stream's start")
	ids := func(rows []stationlog.Row) (out []int64) {
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	for _, c := range []struct {
		below int64
		limit int
		want  []int64
	}{
		{11, 500, []int64{9, 10}},
		{9, 500, []int64{5, 6}},
		{11, 1, []int64{10}},
		{5, 500, []int64{3}},
		{3, 500, nil},
	} {
		got, err := stationlog.HistoryToShip(db.DB, c.below, c.limit)
		testutil.MustNoErr(t, err, "the history to ship")
		if fmt.Sprint(ids(got)) != fmt.Sprint(c.want) {
			t.Errorf("below %d, limit %d: rows %v, want %v", c.below, c.limit, ids(got), c.want)
		}
	}
	testutil.MustNoErr(t, stationlog.SetHistorySent(db.DB, 6), "move the stream")
	testutil.MustNoErr(t, stationlog.SetHistorySent(db.DB, 9), "move the stream back")
	if through, ok, err := stationlog.HistorySent(db.DB); err != nil || !ok || through != 6 {
		t.Errorf("the stream is at %d (ok %t, %v), want 6: it never moves back up", through, ok, err)
	}
}

// TestStationLog_TheHistoryAgesOutAfterKeep: PurgeHistory deletes the history
// rows read before the cutoff, oldest first, and no live row; the live era's
// purge never deletes a history row.
func TestStationLog_TheHistoryAgesOutAfterKeep(t *testing.T) {
	t.Parallel()
	day := func(d int) string {
		return stationlog.Stamp(time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC))
	}
	db := testdb.Open(t)
	for d := 1; d <= 6; d++ {
		put(t, db, protocol.LogEraReadingsHistory, int64(10*d), "reading", `{"at":"`+day(d)+`"}`)
		put(t, db, 1, int64(d), "reading", `{"at":"`+day(d)+`"}`)
	}
	n, err := stationlog.PurgeHistory(db.DB, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	testutil.MustNoErr(t, err, "purge the history")
	if left := keys(t, db); n != 3 || fmt.Sprint(left) != "[{-1 40} {-1 50} {-1 60} {1 1} {1 2} {1 3} {1 4} {1 5} {1 6}]" {
		t.Errorf("purged %d, left %v; want the history's first 3 gone and every live row", n, left)
	}
	_, _, err = stationlog.Purge(db.DB, stationlog.Ref{Era: 9, ID: 99}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	testutil.MustNoErr(t, err, "purge the live era")
	if left := keys(t, db); fmt.Sprint(left) != "[{-1 40} {-1 50} {-1 60} {1 6}]" {
		t.Errorf("after the live era's purge, left %v; want the history and the head", left)
	}
}

// TestStationLog_EveryAppendRingsTheBells pins the doorbell: Append,
// AppendDraw and AppendSeat each ring every bell registered, a failed append
// rings none, and a bell taken off is not rung.
func TestStationLog_EveryAppendRingsTheBells(t *testing.T) {
	db := testdb.Open(t)
	var a, b atomic.Int64
	offA := stationlog.OnAppend(func() { a.Add(1) })
	offB := stationlog.OnAppend(func() { b.Add(1) })
	defer offB()
	_, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "t"})
	testutil.MustNoErr(t, err, "append")
	_, err = stationlog.AppendDraw(db.DB, stationlog.Draw{Seat: 1})
	testutil.MustNoErr(t, err, "append a draw")
	_, err = stationlog.AppendSeat(db.DB, stationlog.KindStop, 1, stationlog.Change{Seat: 1})
	testutil.MustNoErr(t, err, "append a seat row")
	if _, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, "not an object"); err == nil {
		t.Fatal("a body that is not an object was written")
	}
	if a.Load() != 3 || b.Load() != 3 {
		t.Errorf("rang %d and %d times, want 3 each", a.Load(), b.Load())
	}
	offA()
	_, err = stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "t2"})
	testutil.MustNoErr(t, err, "append after")
	if a.Load() != 3 || b.Load() != 4 {
		t.Errorf("after one bell came off: rang %d and %d, want 3 and 4", a.Load(), b.Load())
	}
}

// TestSeatPartsAfter_OnlyALaterCountSupersedes: Core's count of 30 as of row
// 1010, and a count correction as of it, are each held against a count of the
// bin the seat has taken since, between two strokes of 2. One as of an earlier
// row came before both, and another number as of the same one before a count a
// person made there, but not before a correction, which is no new count. Its own
// copy, one as of a later row and one that names no row are later.
func TestSeatPartsAfter_OnlyALaterCountSupersedes(t *testing.T) {
	t.Parallel()
	const seat, cart = 7, 31
	made := 30
	for _, tc := range []struct {
		name, count             string
		overMade, overCorrected bool
	}{
		{"as of an earlier row", `"count":18,"as_of":{"era":1,"id":1004}`, false, false},
		{"another number as of the same row", `"count":18,"as_of":{"era":1,"id":1010}`, false, true},
		{"its own copy", `"count":28,"as_of":{"era":1,"id":1010}`, true, true},
		{"as of a later row", `"count":18,"as_of":{"era":1,"id":1011}`, true, true},
		{"naming no row", `"count":18`, true, true},
	} {
		db := testdb.Open(t)
		stroke := `{"seat":7,"cart":31,"in":{"role":"consume"},"out":{"kind":"charged","charge":2}}`
		put(t, db, stationlog.FirstEra, 1011, string(stationlog.KindDraw), stroke)
		put(t, db, stationlog.FirstEra, 1012, string(stationlog.KindCount), `{"seat":7,"cart":31,`+tc.count+`}`)
		put(t, db, stationlog.FirstEra, 1013, string(stationlog.KindDraw), stroke)
		for _, of := range []struct {
			what string
			made *int
			want bool
		}{{"a count", &made, tc.overMade}, {"a correction", nil, tc.overCorrected}} {
			parts, superseded, err := stationlog.SeatPartsAfter(db, seat, cart, stationlog.Ref{Era: stationlog.FirstEra, ID: 1010}, of.made)
			testutil.MustNoErr(t, err, tc.name)
			if superseded != of.want || (!superseded && parts != -4) {
				t.Errorf("%s of Core's, where the seat took one %s: superseded %t with %d parts since, want superseded %t, else -4",
					of.what, tc.name, superseded, parts, of.want)
			}
		}
	}
}

// TestSeatPartsAfter_ACaptureIsTheBinItNames: a correction of a bin's count
// puts back what a capture after its row took off that bin: the bin the row
// names, whatever its seat held, or the seat's where it names none.
func TestSeatPartsAfter_ACaptureIsTheBinItNames(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, body := range []string{
		`{"seat":7,"cart":31,"parts":5,"after":{"cart":null}}`, // named, the seat bare
		`{"seat":7,"cart":31,"parts":3,"after":{"cart":32}}`,   // named, the seat holding another
		`{"seat":7,"parts":2,"after":{"cart":32}}`,             // none named: the seat's
		`{"seat":7,"parts":9,"after":{"cart":null}}`,           // none at all
	} {
		put(t, db, stationlog.FirstEra, int64(1000+i), string(stationlog.KindCapture), body)
	}
	for cart, want := range map[int64]int{31: -8, 32: -2} {
		parts, superseded, err := stationlog.SeatPartsAfter(db, 7, cart, stationlog.Ref{Era: stationlog.FirstEra, ID: 999}, nil)
		testutil.MustNoErr(t, err, "the seat's rows")
		if superseded || parts != want {
			t.Errorf("bin %d: %d parts since (superseded %t), want %d", cart, parts, superseded, want)
		}
	}
}

// TestCartPartsAfter_EverySeatsRowsOfTheBin: what the station's rows after a
// count moved the bin by is every seat's, a consuming line's strokes off it and
// a producing one's on, and neither the rows before nor another bin's.
func TestCartPartsAfter_EverySeatsRowsOfTheBin(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, body := range []string{
		`{"seat":7,"cart":31,"in":{"role":"consume"},"out":{"kind":"charged","charge":9}}`, // the count's own row
		`{"seat":7,"cart":31,"in":{"role":"consume"},"out":{"kind":"charged","charge":4}}`,
		`{"seat":8,"cart":31,"in":{"role":"produce"},"out":{"kind":"charged","charge":1}}`,
		`{"seat":8,"cart":32,"in":{"role":"consume"},"out":{"kind":"charged","charge":5}}`,
	} {
		put(t, db, stationlog.FirstEra, int64(1000+i), string(stationlog.KindDraw), body)
	}
	parts, err := stationlog.CartPartsAfter(db, 31, stationlog.Ref{Era: stationlog.FirstEra, ID: 1000})
	testutil.MustNoErr(t, err, "the bin's rows")
	if parts != -3 {
		t.Errorf("%d parts since, want -3: 4 used at one seat and 1 made at another", parts)
	}
}
