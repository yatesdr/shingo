//go:build docker

package stationlog_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/stationlog"
)

// The acts of a station's log (acts.go): opened by the page that brings their
// rows, listed by the station, closed once.

// press is an act row's body: a press of kind on bin, uuid act.
func press(act, kind string, bin int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"act":%q,"kind":%q,"node":"N","seat":11,"bin":%d,"at":"2026-01-02 03:04:05.000",`+
		`"ask":{"bin_id":%[3]d,"epoch":1}}`, act, kind, bin))
}

// waits is a station's list read at row of era: each act "uuid era/row", a LOAD
// of bin 7.
func waits(era, row int64, acts ...string) protocol.LogActs {
	l := protocol.LogActs{Era: era, Row: row, Acts: []protocol.LogActWait{}}
	for _, a := range acts {
		w := protocol.LogActWait{Kind: protocol.AskBinLoad, Bin: 7}
		if _, err := fmt.Sscanf(a, "%s %d/%d", &w.Act, &w.Era, &w.Row); err != nil {
			panic(a + ": " + err.Error())
		}
		l.Acts = append(l.Acts, w)
	}
	return l
}

// acts is the station's acts by uuid, "uuid era/row" and what is so of each:
// listed, stored, tries where there were any, and closed with its status and
// sentence.
func (w *judgedWorld) acts() []string {
	w.t.Helper()
	return rows(w.t, w.db, `SELECT act || ' ' || era || '/' || row_id || CASE WHEN listed_at IS NULL THEN '' ELSE ' listed' END ||
		CASE WHEN stored_at IS NULL THEN '' ELSE ' stored' END || CASE WHEN tries = 0 THEN '' ELSE ' tries ' || tries END ||
		CASE WHEN closed_at IS NULL THEN '' ELSE ' closed ' || COALESCE(status::text, 'unrun') ||
			CASE WHEN sentence = '' THEN '' ELSE ': ' || sentence END END
		FROM station_acts WHERE station_uid = $1 ORDER BY act`, w.station)
}

// take takes a list of the station and fails the test on an error. It returns
// the acts to be answered: for the first time, then again.
func (w *judgedWorld) take(l protocol.LogActs) []string {
	w.t.Helper()
	passed, again, err := w.db.TakeActs(w.station, l, 55*time.Second)
	testutil.MustNoErr(w.t, err, "take the list")
	for i := range passed {
		passed[i] += " unread"
	}
	return append(passed, again...)
}

func (w *judgedWorld) wantActs(when string, want ...string) {
	w.t.Helper()
	if got := w.acts(); !reflect.DeepEqual(got, want) {
		w.t.Errorf("%s the acts are\n  %s\nwant\n  %s", when, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestOpenActs_APageOpensItsActsAndSetsAsideTheOnesItCannot: one page brings a
// draw at fault between two presses, a press whose body is no act, one the
// database refuses to keep, and one more. The page applies: the good presses
// are open at their rows and wait for a list, each bad row is set aside with
// why, and the rows of all but the body Postgres refused stay in the log.
func TestOpenActs_APageOpensItsActsAndSetsAsideTheOnesItCannot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	broken := brokenRows(t, db)
	w := newJudgedWorld(t, db, "edge-acts-open.line", "ACTS-OPEN")
	cart := w.cart("PART-A")
	w.arrive(101, cart, 0)
	broken(w.station, 2)
	_, err := db.Exec(`ALTER TABLE station_acts ADD CONSTRAINT test_no_five CHECK (row_id <> 5)`)
	testutil.MustNoErr(t, err, "a press the database refuses")
	res := apply(t, db, w.station, w.page(1,
		"act", press("a-1", protocol.AskBinLoad, cart),
		"draw", w.consumeDraw(cart, 101),
		"act", press("a-3", protocol.AskBinClear, cart),
		"act", json.RawMessage(`{"act":"","kind":"bin.load"}`),
		"act", press("a-5", protocol.AskBinPush, cart),
		"act", json.RawMessage(`{"act":6}`),
		"act", json.RawMessage(`{"act":"a-7","kind":"bin.push","node":"\u0000"}`),
		"act", press("a-8", protocol.AskBinCount, cart)))
	if res.Outcome != stationlog.Stored || res.Applied != 8 {
		t.Fatalf("the page: %s to row %d, want stored to 8", res.Outcome, res.Applied)
	}
	w.wantActs("after the page", "a-1 1/1 stored", "a-3 1/3 stored", "a-8 1/8 stored")
	var why []string
	for _, a := range res.Aside {
		why = append(why, fmt.Sprintf("%d %s", a.ID, strings.SplitAfter(a.Reason, ": ")[0]))
	}
	if want := []string{"2 Core could not judge the row: ", "4 Core could not read the row: ", "5 Core could not take the press: ",
		"6 Core could not read the row: ", "7 Postgres refused the body: "}; !reflect.DeepEqual(why, want) {
		t.Errorf("set aside %q, want %q", why, want)
	}
	if n := len(logged(t, db, w.station)); n != 7 {
		t.Errorf("Core's copy holds %d rows, want 7: all but the one Postgres refused", n)
	}
}

// TestTakeActs_WhatAListDoesWithEachAct: a page brings four presses, and lists
// come after it. A named one is listed; one the list does not name is closed
// unrun, with nothing to send, and answered at once where a later list names it;
// one whose row has not come waits, and once the log is past its row, which was
// set aside, it is answered that Core could not read it. That answer goes again
// where a list still names the press 55 s later, and not before. A press whose
// row comes after a list named it waits for a list again, its page's own. A list
// that comes again changes nothing, and so does the page.
func TestTakeActs_WhatAListDoesWithEachAct(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-list.line", "ACTS-LIST")
	page := w.page(1, "act", press("a-1", protocol.AskBinLoad, 7), "act", press("a-2", protocol.AskBinLoad, 7),
		"act", press("a-3", protocol.AskBinLoad, 7))
	apply(t, db, w.station, page)

	list := waits(1, 6, "a-1 1/1", "a-3 1/3", "a-5 1/5", "a-6 1/6")
	for _, again := range []string{"after the list", "after the list came again"} {
		if got := w.take(list); len(got) != 0 {
			t.Errorf("%s: %q are to be answered, want none", again, got)
		}
		w.wantActs(again, "a-1 1/1 listed stored", "a-2 1/2 stored closed unrun", "a-3 1/3 listed stored", "a-5 1/5 listed", "a-6 1/6 listed")
	}
	if res := apply(t, db, w.station, page); res.Outcome != stationlog.Repeat {
		t.Fatalf("the page again: %s, want repeat", res.Outcome)
	}
	w.wantActs("after the page came again", "a-1 1/1 listed stored", "a-2 1/2 stored closed unrun", "a-3 1/3 listed stored",
		"a-5 1/5 listed", "a-6 1/6 listed")

	apply(t, db, w.station, w.page(4, "reading", json.RawMessage(`{"delta":1}`), "act", json.RawMessage(`{"act":5}`),
		"act", press("a-6", protocol.AskBinPush, 7)))
	w.wantActs("the rows of two it named came, one of them no act", "a-1 1/1 listed stored", "a-2 1/2 stored closed unrun",
		"a-3 1/3 listed stored", "a-5 1/5 listed", "a-6 1/6 stored")
	if got, want := w.take(waits(1, 5, "a-2 1/2", "a-5 1/5")), []string{"a-5 unread", "a-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the list past the row Core could not read: %q are to be answered, want %q", got, want)
	}
	w.wantActs("after it", "a-1 1/1 listed stored closed unrun", "a-2 1/2 stored closed unrun", "a-3 1/3 listed stored closed unrun",
		"a-5 1/5 listed closed 500: Core could not read this press. Press again.", "a-6 1/6 stored")
	for _, c := range []struct {
		ago   int
		again []string
	}{{0, []string{"a-2"}}, {50, []string{"a-2"}}, {60, []string{"a-2", "a-5"}}, {86400, []string{"a-2", "a-5"}}} {
		_, err := db.Exec(`UPDATE station_acts SET closed_at = now() - make_interval(secs => $2)
			WHERE station_uid = $1 AND act = 'a-5'`, w.station, c.ago)
		testutil.MustNoErr(t, err, "the time since a-5 was closed")
		if got := w.take(waits(1, 5, "a-2 1/2", "a-5 1/5")); !reflect.DeepEqual(got, c.again) {
			t.Errorf("still named %d s after it was closed: %q are to be answered, want %q", c.ago, got, c.again)
		}
	}
	if got := w.take(waits(1, 5)); len(got) != 0 {
		t.Errorf("a list that names none: %q are to be answered, want none", got)
	}
}

// TestTakeActs_AnOldListEndsNoNewerPress: a list read at row 1 comes, late or
// again, after the page that brought presses at rows 2 and 3 of it, and after
// the station's log moved to era 2. It ends neither press, and one it still
// names at its old row stays where the log has put it since.
func TestTakeActs_AnOldListEndsNoNewerPress(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-old.line", "ACTS-OLD")
	apply(t, db, w.station, w.page(1, "act", press("a-1", protocol.AskBinLoad, 7), "act", press("a-2", protocol.AskBinLoad, 7)))
	w.take(waits(1, 1))
	w.wantActs("a list read before the second press", "a-1 1/1 stored closed unrun", "a-2 1/2 stored")

	w.toEra2()
	w.take(waits(2, 2, "a-2 2/2"))
	w.wantActs("the list of era 2, before the press's row there", "a-1 1/1 stored closed unrun", "a-2 2/2 listed")
	apply(t, db, w.station, w.page2(1, "reading", json.RawMessage(`{"delta":1}`), "act", press("a-2", protocol.AskBinLoad, 7),
		"act", press("a-1", protocol.AskBinLoad, 7)))
	w.take(waits(2, 2, "a-2 2/2"))
	w.wantActs("both presses sent again in era 2", "a-1 1/1 stored closed unrun", "a-2 2/2 listed stored")
	w.take(waits(1, 2, "a-2 1/2"))
	w.wantActs("the list of era 1 again", "a-1 1/1 stored closed unrun", "a-2 2/2 listed stored")
}

// TestTakeActs_ARestoredEdgesPresses: Core holds presses at rows 2, 3 and 4 of
// era 1. The station's file goes back to row 1, the station starts, and a
// person presses: its rows 2 and 3 of era 1, where Core holds others. Its
// heartbeat closes the era before row 2 and names the new press at row 3. Core
// has applied past row 3 and does not take that for a row it could not read:
// the press waits for its row in era 2. The presses the file lost are closed
// unrun, each by the first list read at or past its row.
func TestTakeActs_ARestoredEdgesPresses(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-rekey.line", "ACTS-REKEY")
	apply(t, db, w.station, w.page(1, "start", json.RawMessage(`{"mark":"m-1"}`), "act", press("a-2", protocol.AskBinLoad, 7),
		"act", press("a-3", protocol.AskBinLoad, 7), "act", press("a-4", protocol.AskBinLoad, 7)))
	w.take(waits(1, 4, "a-2 1/2", "a-3 1/3", "a-4 1/4"))
	ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 3,
		Starts: []protocol.LogStart{{ID: 1, Mark: "m-1"}, {ID: 2, Mark: "m-2"}}})
	testutil.MustNoErr(t, err, "the heartbeat of the file that went back")
	if ans.Rekey == nil || ans.Rekey.From != 2 || ans.Era != 2 {
		t.Fatalf("the heartbeat's answer is %+v, want era 1 closed before row 2", ans)
	}
	w.take(waits(1, 3, "a-9 1/3"))
	w.wantActs("the file went back", "a-2 1/2 listed stored closed unrun", "a-3 1/3 listed stored closed unrun",
		"a-4 1/4 listed stored", "a-9 1/3 listed")

	w.take(waits(2, 2, "a-9 2/2"))
	apply(t, db, w.station, w.page2(1, "start", json.RawMessage(`{"mark":"m-2"}`), "act", press("a-9", protocol.AskBinLoad, 7)))
	w.take(waits(2, 2, "a-9 2/2"))
	w.wantActs("its row in era 2", "a-2 1/2 listed stored closed unrun", "a-3 1/3 listed stored closed unrun",
		"a-4 1/4 listed stored closed unrun", "a-9 2/2 listed stored")
}

// TestNextAct_TheLowestOnlyOnceItMayRun: two presses at one window are run in
// the order of the log. The first is given out once a list has named it, each
// time as one more try, no sooner than every after the last; a try given back is
// had again, and counted, once. While it waits the second is not given out; once
// it is closed the second is, at once.
func TestNextAct_TheLowestOnlyOnceItMayRun(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-next.line", "ACTS-NEXT")
	apply(t, db, w.station, w.page(1, "act", press("a-1", protocol.AskBinLoad, 7), "act", press("a-2", protocol.AskBinLoad, 7)))
	const every = time.Minute
	now := time.Now()
	next := func(when string, after time.Duration, want string) *stationlog.OpenAct {
		t.Helper()
		a, err := db.NextAct(w.station, now.Add(after), every)
		testutil.MustNoErr(t, err, when)
		got := "none"
		if a != nil {
			got = fmt.Sprintf("%s %s %d/%d try %d", a.Act, a.Kind, a.Era, a.Row, a.Tries)
		}
		if got != want {
			t.Fatalf("%s: the act to run is %q, want %q", when, got, want)
		}
		return a
	}
	next("before a list", 0, "none")
	w.take(waits(1, 2, "a-1 1/1", "a-2 1/2"))
	first := next("listed", 0, "a-1 bin.load 1/1 try 1")
	var body protocol.LogAct
	testutil.MustNoErr(t, json.Unmarshal(first.Body, &body), "the row's body")
	if body.Act != "a-1" || body.Node != "N" || string(body.Ask) != `{"epoch": 1, "bin_id": 7}` {
		t.Errorf("the act's body is %+v, want the row's own", body)
	}
	next("a moment later", every-time.Second, "none")
	next("a minute later", every+time.Second, "a-1 bin.load 1/1 try 2")
	for i, want := range []int{0, 1, 0} { // a try that is not the last, the last, and that one again
		n, err := db.GiveBackActTry(w.station, "a-1", min(i+1, 2))
		testutil.MustNoErr(t, err, "give a try back")
		if n != want {
			t.Errorf("give-back %d: %d in all, want %d", i+1, n, want)
		}
	}
	first = next("the try given back", 3*every, "a-1 bin.load 1/1 try 2")
	w.close(first, protocol.EdgeAnswer{Status: protocol.AnswerOK}, nil)
	next("the first closed", 3*every, "a-2 bin.load 1/2 try 1")
}

// TestNextAct_WaitsForItsWindowItsBinAndTheOneItWasPressedBehind: two presses,
// the first tried a moment ago and still open. The second waits where it is at
// the first's window, on its bin, or was pressed behind it, and for no other: a
// request that names no window or no bin is on none of them, and another
// station's press is in no line of this one's.
func TestNextAct_WaitsForItsWindowItsBinAndTheOneItWasPressedBehind(t *testing.T) {
	t.Parallel()
	db := testdb.OpenShared(t, testdb.FileKey(t))
	type at struct { // a press: its window, its bin, and the one it was pressed behind
		node   string
		bin    int64
		behind string
	}
	row := func(act string, p at) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"act":%q,"kind":"bin.load","node":%q,"seat":11,"bin":%d,"behind":%q,"ask":{}}`, act, p.node, p.bin, p.behind))
	}
	for i, c := range []struct {
		name          string
		first, second at
		waits         bool
	}{
		{"at its window, on another bin", at{"W-1", 7, ""}, at{"W-1", 8, ""}, true},
		{"at its window, on no bin", at{"W-1", 7, ""}, at{"W-1", 0, ""}, true},
		{"on its bin, at another window", at{"W-1", 7, ""}, at{"W-2", 7, ""}, true},
		{"behind it, at another window and on another bin", at{"W-1", 7, ""}, at{"W-2", 8, "a-1"}, true},
		{"behind it, both at no window", at{"", 0, ""}, at{"", 0, "a-1"}, true},
		{"at another window, on another bin", at{"W-1", 7, ""}, at{"W-2", 8, ""}, false},
		{"at another window, both on no bin", at{"W-1", 0, ""}, at{"W-2", 0, ""}, false},
		{"both at no window", at{"", 0, ""}, at{"", 0, ""}, false},
		{"behind one Core does not know", at{"W-1", 7, ""}, at{"W-2", 8, "a-0"}, false},
	} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-acts-line-%d", i), fmt.Sprintf("ACTS-LINE-%d", i))
		apply(t, db, w.station, w.page(1, "act", row("a-1", c.first), "act", row("a-2", c.second)))
		w.take(named(2, waiting("a-1", protocol.AskBinLoad, 1, c.first.bin), waiting("a-2", protocol.AskBinLoad, 2, c.second.bin)))
		now, got := time.Now(), []string{}
		for range 3 {
			a, err := db.NextAct(w.station, now, time.Minute)
			testutil.MustNoErr(t, err, c.name)
			if a == nil {
				break
			}
			got = append(got, a.Act)
		}
		if want := []string{"a-1", "a-2"}[:map[bool]int{true: 1, false: 2}[c.waits]]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the acts to run are %q, want %q", c.name, got, want)
		}
	}
}

// TestCountGivenUp_ReadsItsIndex: among 5,000 closed presses Core gave up two, and
// the count reads them through the partial index, which a condition that is not
// the index's own cannot use.
func TestCountGivenUp_ReadsItsIndex(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, err := db.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, tries, given_back, status, closed_at)
		SELECT 'edge-gave-up', 'a-' || n, 'bin.load', 1, n, CASE n WHEN 1 THEN 3 ELSE 1 END, CASE n WHEN 2 THEN 15 ELSE 0 END, 500, now()
		  FROM generate_series(1, 5000) n`)
	testutil.MustNoErr(t, err, "the presses")
	_, err = db.Exec(`ANALYZE station_acts`)
	testutil.MustNoErr(t, err, "analyze")
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	defer tx.Rollback()
	got, err := stationlog.CountGivenUp(tx, 24*time.Hour)
	testutil.MustNoErr(t, err, "count")
	var scans int
	testutil.MustNoErr(t, tx.QueryRow(`SELECT pg_stat_get_xact_numscans('idx_station_acts_given_up'::regclass)`).Scan(&scans), "the index's scans")
	if got["edge-gave-up"] != 2 || scans != 1 {
		t.Errorf("%d presses given up, read by %d scans of the index, want 2 by one", got["edge-gave-up"], scans)
	}
}

// close closes a with answer in a transaction of its own, and fails the test
// where that is not want.
func (w *judgedWorld) close(a *stationlog.OpenAct, answer protocol.EdgeAnswer, want error) {
	w.t.Helper()
	tx, err := w.db.Begin()
	testutil.MustNoErr(w.t, err, "begin")
	defer tx.Rollback()
	if err := stationlog.CloseAct(tx, w.station, a, &answer); !errors.Is(err, want) {
		w.t.Fatalf("close %s at %d/%d: %v, want %v", a.Act, a.Era, a.Row, err, want)
	}
	testutil.MustNoErr(w.t, tx.Commit(), "commit")
}

// TestCloseAct_OnceAtItsOwnRow: an act is closed once, and only at the row it
// was run at: a second close, and one of a row its log has moved, are refused.
// What it was closed with reads back as it was answered, without the rows of the
// bins; a LOAD Core gave up names the load its bin is on, and one taken none.
func TestCloseAct_OnceAtItsOwnRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-close.line", "ACTS-CLOSE")
	cart := w.cart("PART-A")
	w.generation(cart, 6)
	apply(t, db, w.station, w.page(1, "act", press("a-1", protocol.AskBinLoad, cart), "act", press("a-2", protocol.AskBinLoad, cart)))
	left := 35
	taken := protocol.EdgeAnswer{Kind: protocol.AskBinLoad, Status: protocol.AnswerOK, Body: json.RawMessage(`{"delta_epoch": 7}`),
		Rows: []protocol.NodeBinsRow{{}}, Act: &protocol.ActAnswer{Act: "a-1", Count: &left, AsOfEra: 1, AsOf: 1}}
	w.close(&stationlog.OpenAct{Act: "a-1", Era: 1, Row: 2}, taken, stationlog.ErrActClosed)
	w.close(&stationlog.OpenAct{Act: "a-1", Era: 1, Row: 1}, taken, nil)
	w.close(&stationlog.OpenAct{Act: "a-1", Era: 1, Row: 1}, protocol.EdgeAnswer{Status: protocol.AnswerRefused}, stationlog.ErrActClosed)
	w.close(&stationlog.OpenAct{Act: "a-2", Era: 1, Row: 2},
		protocol.EdgeAnswer{Status: protocol.AnswerFailed, Sentence: "Core could not load the bin. Press again."}, nil)

	got, known, err := db.ReadAct(w.station, "a-1")
	testutil.MustNoErr(t, err, "read a-1")
	want := stationlog.ActRow{InLog: true, Node: "N", Bin: cart, Closed: true, Answer: taken}
	want.Answer.Rows = nil
	if !known || !reflect.DeepEqual(got, want) {
		t.Errorf("a-1 reads back as %+v, want %+v", got, want)
	}
	if _, known, err = db.ReadAct(w.station, "a-0"); err != nil || known {
		t.Errorf("an act Core does not know: known %v, %v; want no and no error", known, err)
	}
	if got := rows(t, db, `SELECT act || ' ' || COALESCE(epoch::text, 'none') FROM station_acts WHERE station_uid = $1 ORDER BY act`,
		w.station); !reflect.DeepEqual(got, []string{"a-1 none", "a-2 6"}) {
		t.Errorf("the loads the acts were closed on are %q, want none for the one taken and 6 for the one given up", got)
	}
}

// named is a list read at row of era 1 that names acts.
func named(row int64, acts ...protocol.LogActWait) protocol.LogActs {
	return protocol.LogActs{Era: 1, Row: row, Acts: append([]protocol.LogActWait{}, acts...)}
}

// waiting is an act of era 1 as a list names it.
func waiting(act, kind string, row, bin int64) protocol.LogActWait {
	return protocol.LogActWait{Act: act, Kind: kind, Era: 1, Row: row, Bin: bin}
}

// held is the press that holds bin's trip for a Core that has listened for up:
// "none", or its kind, with "given up" where Core did.
func (w *judgedWorld) held(bin int64, up time.Duration) string {
	w.t.Helper()
	h, err := w.db.HoldsTrip(bin, up)
	testutil.MustNoErr(w.t, err, "what holds the trip")
	switch {
	case h == nil:
		return "none"
	case h.GaveUp:
		return h.Kind + " given up"
	}
	return h.Kind
}

// inRegistry introduces the station, last heard ago.
func (w *judgedWorld) inRegistry(ago time.Duration) {
	w.t.Helper()
	_, err := w.db.Exec(`INSERT INTO edge_registry (station_uid, last_heartbeat) VALUES ($1, now() - make_interval(secs => $2))
		ON CONFLICT (station_uid) DO UPDATE SET last_heartbeat = EXCLUDED.last_heartbeat`, w.station, ago.Seconds())
	testutil.MustNoErr(w.t, err, "the station's last heartbeat")
}

// TestHoldsTrip_ThroughSilenceForALoadAlone: a press that waits holds its cart's
// trip, also one a list named whose row has not come. Once the station has not
// been heard for three heartbeats a LOAD holds it still and any other kind does
// not, but for a Core that has listened for less itself. A press that names
// another cart, one taken, and one of a station removed hold nothing.
func TestHoldsTrip_ThroughSilenceForALoadAlone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-trip.line", "ACTS-TRIP")
	loaded, pushed, listed, done, other := w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A"), w.cart("PART-A")
	apply(t, db, w.station, w.page(1, "act", press("a-1", protocol.AskBinLoad, loaded), "act", press("a-2", protocol.AskBinPush, pushed),
		"act", press("a-3", protocol.AskBinLoad, done)))
	w.take(named(4, waiting("a-1", protocol.AskBinLoad, 1, loaded), waiting("a-2", protocol.AskBinPush, 2, pushed),
		waiting("a-3", protocol.AskBinLoad, 3, done), waiting("a-4", protocol.AskBinClear, 4, listed)))
	w.close(&stationlog.OpenAct{Act: "a-3", Era: 1, Row: 3}, protocol.EdgeAnswer{Status: protocol.AnswerOK}, nil)
	const long = time.Hour
	for _, c := range []struct {
		name                  string
		heard, up             time.Duration
		loaded, pushed, listd string
	}{
		{"heard", time.Minute, long, protocol.AskBinLoad, protocol.AskBinPush, protocol.AskBinClear},
		{"not heard for under three heartbeats", stationlog.SilentAfter - 20*time.Second, long, protocol.AskBinLoad, protocol.AskBinPush, protocol.AskBinClear},
		{"silent", stationlog.SilentAfter + 20*time.Second, long, protocol.AskBinLoad, "none", "none"},
		{"silent, and Core was down", long, time.Minute, protocol.AskBinLoad, protocol.AskBinPush, protocol.AskBinClear},
	} {
		w.inRegistry(c.heard)
		for _, h := range []struct {
			what string
			bin  int64
			want string
		}{{"a LOAD", loaded, c.loaded}, {"a PUSH", pushed, c.pushed}, {"a CLEAR whose row has not come", listed, c.listd},
			{"a LOAD taken", done, "none"}, {"no press", other, "none"}} {
			if got := w.held(h.bin, c.up); got != h.want {
				t.Errorf("%s: the trip of a cart with %s is held by %q, want %q", c.name, h.what, got, h.want)
			}
		}
		silent, err := stationlog.SilentPresses(db.DB)
		testutil.MustNoErr(t, err, "the silent stations' presses")
		if n, want := silent[w.station], map[bool]int{true: 2}[c.heard >= stationlog.SilentAfter]; n != want {
			t.Errorf("%s: %d presses are said to hold no trip any more, want %d", c.name, n, want)
		}
	}
	_, err := db.Exec(`DELETE FROM edge_registry WHERE station_uid = $1`, w.station)
	testutil.MustNoErr(t, err, "remove the station")
	if got := w.held(loaded, long); got != "none" {
		t.Errorf("a removed station's LOAD holds the trip as %q, want none", got)
	}
}

// TestHoldsTrip_ALoadCoreGaveUp: Core gave up a LOAD, and its cart's trip is held
// still, however silent the station: the parts are in the cart. A press made
// before that and refused for it does not let the trip go, nor one closed unrun;
// one pressed since does once it is taken or refused, and so does another load on
// the cart. A PUSH Core gave up, and a LOAD it refused, hold nothing.
func TestHoldsTrip_ALoadCoreGaveUp(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-acts-gave-up.line", "ACTS-GAVE-UP")
	w.inRegistry(time.Hour)
	var row int64
	pressed := func(act, kind string, bin int64) *stationlog.OpenAct {
		t.Helper()
		row++
		apply(t, db, w.station, w.page(row, "act", press(act, kind, bin)))
		w.take(named(row, waiting(act, kind, row, bin)))
		return &stationlog.OpenAct{Act: act, Era: 1, Row: row}
	}
	want := func(when string, bin int64, want string) {
		t.Helper()
		if got := w.held(bin, time.Hour); got != want {
			t.Errorf("%s: the trip is held by %q, want %q", when, got, want)
		}
	}
	gaveUp, refused := protocol.EdgeAnswer{Status: protocol.AnswerFailed}, protocol.EdgeAnswer{Status: protocol.AnswerRefused}
	const held = protocol.AskBinLoad + " given up"

	cart := w.cart("PART-A")
	load := pressed("a-1", protocol.AskBinLoad, cart)
	row++
	apply(t, db, w.station, w.page(row, "act", press("a-2", protocol.AskBinPush, cart)))
	behind := &stationlog.OpenAct{Act: "a-2", Era: 1, Row: row}
	w.take(named(row, waiting("a-1", protocol.AskBinLoad, 1, cart), waiting("a-2", protocol.AskBinPush, row, cart)))
	w.close(load, gaveUp, nil)
	want("the LOAD given up", cart, held)
	w.close(behind, refused, nil)
	want("the PUSH behind it refused", cart, held)
	pressed("a-3", protocol.AskBinPush, cart)
	want("a PUSH since, and the station silent", cart, held)
	w.take(named(row))
	want("that PUSH closed unrun", cart, held)
	w.close(pressed("a-4", protocol.AskBinPush, cart), refused, nil)
	want("a PUSH since, refused", cart, "none")

	cart = w.cart("PART-A")
	w.close(pressed("b-1", protocol.AskBinLoad, cart), gaveUp, nil)
	want("another LOAD given up", cart, held)
	w.generation(cart, 9)
	want("the cart on another load", cart, "none")

	cart = w.cart("PART-A")
	w.close(pressed("c-1", protocol.AskBinPush, cart), gaveUp, nil)
	want("a PUSH given up", cart, "none")
	w.close(pressed("c-2", protocol.AskBinLoad, cart), refused, nil)
	want("a LOAD refused", cart, "none")
}
