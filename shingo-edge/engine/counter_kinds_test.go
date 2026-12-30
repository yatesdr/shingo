// counter_kinds_test.go: what the production counter's reads do and a station
// counter's do not, driven through the poll.
package engine

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/store/counters"
	"shingoedge/store/stationlog"
)

// TestStationStroke_WritesNoHourlyRowAndNoLastPart: the hour's parts, the last
// part made and the process's newest counted reading are the production
// counter's alone. A station's clicks charge its position and move none of
// them, as many as they are and as a catch-up; the next production stroke does.
func TestStationStroke_WritesNoHourlyRowAndNoLastPart(t *testing.T) {
	t.Parallel()
	p := newPolledStation(t, "plc")
	p.line(2)
	// Dated back: a stamp of now would read the same within the second.
	_, err := p.db.Exec(`UPDATE line_counters SET last_part_at = '2026-01-01 06:00:00' WHERE point IS NOT NULL`)
	testutil.MustNoErr(t, err, "an older last part")
	lines := func() string {
		t.Helper()
		bucket := counters.HourBucket(time.Now())
		hours, err := p.db.HourlyCountTotals(p.pid, bucket-7200, bucket+7200)
		testutil.MustNoErr(t, err, "the hours")
		made := int64(0)
		for _, n := range hours {
			made += n
		}
		last, err := stationlog.LastCounted(p.db.DB, p.pid)
		testutil.MustNoErr(t, err, "the newest counted reading")
		return fmt.Sprintf("%d made, last part %v, newest counted %v", made, production(t, p.db, p.pid).LastPartAt, last)
	}
	before := lines()
	seat := runtimeOf(t, p.eng, p.node).RemainingUOPCached
	p.click(3)
	p.out("plc", "MES_Cell.Station_Counter_01")
	p.click(4)
	if got := runtimeOf(t, p.eng, p.node).RemainingUOPCached; got != seat-7 {
		t.Fatalf("the bin after 7 clicks is at %d, want %d", got, seat-7)
	}
	if got := lines(); got != before {
		t.Errorf("after 7 clicks at a station:\n  %s\nwant what the production counter left:\n  %s", got, before)
	}
	p.line(1)
	if got := lines(); got == before {
		t.Errorf("a production stroke moved nothing: %s", got)
	}
}

// TestCounterPoll_AnUnchangedReadWritesNothing: with no stop open, a read that
// finds a counter where it stood, a production counter or a station's, writes
// no row of the log and leaves the counter's last poll as it was. The idle rule
// reads a production counter's as the last counted read, so a touched one would
// keep a dead line from idling.
func TestCounterPoll_AnUnchangedReadWritesNothing(t *testing.T) {
	t.Parallel()
	p := newPolledStation(t, "plc")
	p.line(2)
	p.click(1)
	_, err := p.db.Exec(`UPDATE line_counters SET last_poll_at = '2026-01-01 06:00:00'`)
	testutil.MustNoErr(t, err, "an older last poll")
	stand := func() string {
		t.Helper()
		made := production(t, p.db, p.pid)
		lc, err := p.db.GetLineCounter(p.lc)
		testutil.MustNoErr(t, err, "the station counter")
		return fmt.Sprintf("the line's at %d, last polled %v, last part %v; the station's at %d, last polled %v; %d readings",
			made.LastCount, made.LastPollAt, made.LastPartAt, lc.LastCount, lc.LastPollAt,
			len(kindRows(t, p.db, stationlog.KindReading)))
	}
	before := stand()
	for range 3 {
		p.line(0)
	}
	if got := stand(); got != before {
		t.Errorf("after 3 unchanged reads the counters are\n  %s\nwant\n  %s", got, before)
	}
}

// readingsUnder is each reading of the log as "<strokes> under <style>", oldest
// first.
func readingsUnder(t *testing.T, r *pollRig) []string {
	t.Helper()
	var out []string
	for _, body := range kindRows(t, r.db, stationlog.KindReading) {
		var rd stationlog.Reading
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &rd), "decode a reading")
		out = append(out, fmt.Sprintf("%d under %d", rd.Delta, rd.Style))
	}
	return out
}

// TestFlip_AStrokeAfterTheFlipIsTheIncomingStyles: the process's running style
// is the one place that says what a stroke with no part identity counts under,
// so the first pass after a flip's write counts under the incoming style, in
// its reading and its hour.
func TestFlip_AStrokeAfterTheFlipIsTheIncomingStyles(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	from, err := r.db.GetActiveStyleID(r.processID)
	testutil.MustNoErr(t, err, "the running style")
	to, err := r.db.CreateStyle("INCOMING", "", r.processID)
	testutil.MustNoErr(t, err, "the incoming style")
	at := 100.0
	stroke := func(n float64) {
		at += n
		r.set("COUNTER", at)
		r.eng.plcMgr.PollPassForTest()
	}
	stroke(2)
	testutil.MustNoErr(t, r.db.SetActiveStyle(r.processID, &to), "the flip")
	stroke(3)
	stroke(4)
	got := readingsUnder(t, r)
	want := []string{fmt.Sprintf("2 under %d", *from), fmt.Sprintf("3 under %d", to), fmt.Sprintf("4 under %d", to)}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the readings are %v, want %v", got, want)
	}
	if a, b := hourlyUnder(t, r.eng, r.processID, *from), hourlyUnder(t, r.eng, r.processID, to); a != 2 || b != 7 {
		t.Errorf("the hour has %d of the outgoing style and %d of the incoming, want 2 and 7", a, b)
	}
}

// TestFlip_StrokesWithNoRunningStyleCountUnderTheNext: with its running style
// cleared a process counts nothing, at its production counter as at its
// stations. The strokes made meanwhile stay in the PLC's counter, and the first
// pass after a style is set counts them once, as one reading under that style.
func TestFlip_StrokesWithNoRunningStyleCountUnderTheNext(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	from, err := r.db.GetActiveStyleID(r.processID)
	testutil.MustNoErr(t, err, "the running style")
	next, err := r.db.CreateStyle("NEXT", "", r.processID)
	testutil.MustNoErr(t, err, "the next style")
	at := 100.0
	stroke := func(n float64) {
		at += n
		r.set("COUNTER", at)
		r.eng.plcMgr.PollPassForTest()
	}
	stroke(2)
	testutil.MustNoErr(t, r.eng.SetProcessActiveStyle(r.processID, nil), "clear the running style")
	stroke(3)
	stroke(4)
	if got, want := readingsUnder(t, r), []string{fmt.Sprintf("2 under %d", *from)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("with no running style the readings are %v, want %v", got, want)
	}
	testutil.MustNoErr(t, r.eng.SetProcessActiveStyle(r.processID, &next), "set the next style")
	stroke(0)
	stroke(5)
	want := []string{fmt.Sprintf("2 under %d", *from), fmt.Sprintf("7 under %d", next), fmt.Sprintf("5 under %d", next)}
	if got := readingsUnder(t, r); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the readings are %v, want %v", got, want)
	}
}
