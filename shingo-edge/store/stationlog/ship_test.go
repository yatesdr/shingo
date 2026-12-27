package stationlog_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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

// TestStationLog_PurgeKeepsAnActThatWaits pins the purge's other keep: a
// person's act no answer row names stays with its row's key, however old and in
// a closed era too, and goes as any other row once it has one.
func TestStationLog_PurgeKeepsAnActThatWaits(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	day := func(d int) string {
		return stationlog.Stamp(time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC))
	}
	put(t, db, 1, 1, "reading", `{"at":"`+day(1)+`"}`)
	put(t, db, 1, 2, "act", `{"act":"waits-in-a-closed-era","seat":1}`)
	put(t, db, 1, 3, "act", `{"act":"answered","seat":1}`)
	put(t, db, 1, 4, "answer", `{"act":"answered","status":200}`)
	put(t, db, 2, 1, "reading", `{"at":"`+day(2)+`"}`)
	put(t, db, 2, 2, "act", `{"act":"waits","seat":2}`)
	put(t, db, 2, 3, "reading", `{"at":"`+day(3)+`"}`)
	put(t, db, 2, 4, "reading", `{"at":"`+day(9)+`"}`)
	purge := func(when string, cutoff int, want string) {
		t.Helper()
		_, _, err := stationlog.Purge(db.DB, stationlog.Ref{Era: 9, ID: 99}, time.Date(2026, 12, cutoff, 0, 0, 0, 0, time.UTC))
		testutil.MustNoErr(t, err, "purge")
		if left := fmt.Sprint(keys(t, db)); left != want {
			t.Errorf("%s the purge left %s, want %s", when, left, want)
		}
	}
	purge("while two acts wait", 5, "[{1 2} {2 2} {2 4}]")
	put(t, db, 2, 5, "answer", `{"act":"waits-in-a-closed-era","status":409}`)
	put(t, db, 2, 6, "answer", `{"act":"waits","status":200}`)
	put(t, db, 2, 7, "reading", `{"at":"`+day(9)+`"}`)
	purge("once both have an answer", 10, "[{2 5} {2 6} {2 7}]")
}

// TestReadActs_EveryActWithItsAnswer pins the read of the acts: each act with
// its key, what was pressed and what it was answered, nil for one that waits, in
// key order and with a re-keyed act at its new key. It is one statement, on the
// acts' index: it scans no other row of the log.
func TestReadActs_EveryActWithItsAnswer(t *testing.T) {
	t.Parallel()
	db, sent := testdb.OpenCounting(t)
	act := func(uuid string, seat int64) {
		t.Helper()
		_, err := stationlog.AppendSeat(db.DB, stationlog.KindAct, seat, protocol.LogAct{Act: uuid,
			Kind: protocol.AskBinCount, Node: "W-1", Seat: seat, Bin: 77, Placed: 4, At: "2026-12-01T10:00:00Z",
			Ask: json.RawMessage(`{"bin_id":77}`)})
		testutil.MustNoErr(t, err, "an act")
	}
	act("refused", 1)
	put(t, db, 1, 2, "answer", `{"act":"refused","status":409,"sentence":"the bin changed"}`)
	act("waits", 0)
	put(t, db, 1, 4, "reading", `{"at":"x"}`)
	act("moved", 1)
	_, err := stationlog.Rekey(db.DB, 1, 4, 2)
	testutil.MustNoErr(t, err, "re-key")

	sent.Reset()
	acts, err := stationlog.ReadActs(db.DB)

	testutil.MustNoErr(t, err, "read the acts")
	stmts := sent.Statements()
	var got []string
	for _, a := range acts {
		said := "waits"
		if a.Answer != nil {
			said = fmt.Sprintf("%d %s at %d/%d", a.Answer.Status, a.Answer.Sentence, a.Answer.Ref.Era, a.Answer.Ref.ID)
		}
		got = append(got, fmt.Sprintf("%d/%d %s %s %d %d %s: %s", a.Ref.Era, a.Ref.ID, a.Act, a.Node, a.Bin, a.Placed, a.Ask, said))
	}
	if want := []string{
		`1/1 refused W-1 77 4 {"bin_id":77}: 409 the bin changed at 1/2`,
		`1/3 waits W-1 77 4 {"bin_id":77}: waits`,
		`2/2 moved W-1 77 4 {"bin_id":77}: waits`,
	}; !slices.Equal(got, want) {
		t.Errorf("the acts read\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(stmts) != 1 {
		t.Fatalf("read in %d statements, want 1", len(stmts))
	}
	rows, err := db.Query(`EXPLAIN QUERY PLAN ` + stmts[0])
	testutil.MustNoErr(t, err, "explain it")
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		testutil.MustNoErr(t, rows.Scan(&id, &parent, &unused, &step), "a step")
		if strings.Contains(step, "SCAN") && !strings.Contains(step, "idx_station_log_act") {
			t.Errorf("a step of it is %q: it reads the log's other rows", step)
		}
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
// copy, one as of a later row and one that names no row are later. A bind by a
// count or a hand load is held to its row the same; a landing's is no count.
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
		for _, took := range []struct {
			kind         stationlog.Kind
			reason       string
			countsAsMade bool
		}{{stationlog.KindCount, "core", true}, {stationlog.KindBind, "count", true}, {stationlog.KindBind, "load", true},
			{stationlog.KindBind, "landing", false}} {
			db := testdb.Open(t)
			stroke := `{"seat":7,"cart":31,"in":{"role":"consume"},"out":{"kind":"charged","charge":2}}`
			put(t, db, stationlog.FirstEra, 1011, string(stationlog.KindDraw), stroke)
			put(t, db, stationlog.FirstEra, 1012, string(took.kind), `{"seat":7,"cart":31,"reason":"`+took.reason+`",`+tc.count+`}`)
			put(t, db, stationlog.FirstEra, 1013, string(stationlog.KindDraw), stroke)
			for _, of := range []struct {
				what string
				made *int
				want bool
			}{{"a count", &made, tc.overMade}, {"a correction", nil, tc.overCorrected}} {
				parts, superseded, err := stationlog.SeatPartsAfter(db, seat, cart, stationlog.Ref{Era: stationlog.FirstEra, ID: 1010}, of.made)
				testutil.MustNoErr(t, err, tc.name)
				if want := of.want && took.countsAsMade; superseded != want || (!superseded && parts != -4) {
					t.Errorf("%s of Core's, where the seat took one %s (%s, %s): superseded %t with %d parts since, want superseded %t, else -4",
						of.what, tc.name, took.kind, took.reason, superseded, parts, want)
				}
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
