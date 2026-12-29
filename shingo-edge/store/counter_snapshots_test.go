package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shingoedge/store/counters"
	"shingoedge/store/stationlog"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// countedRead is one read of a reporting point (point > 0) or a station
// counter (counter > 0).
type countedRead struct {
	point, counter, process, style int64
	catid                          string
	value, delta                   int64
	anomaly                        string
	at                             time.Duration // after the input's start
}

// countedReadsInput is one input for the counted reads' old source
// (counter_snapshots, dropped by v73; snapshotsOf answers for it) and new (the
// log): an Edge on the old stream reads before (snapshots alone, as the
// release before wrote them), upgrades (v71 copies them into the readings
// history and starts each point at its newest counted one), then reads after
// as the counted poll does (Engine.countRead: a point's reading and its row,
// which carries the reading when it counted, in one transaction; a station
// counter's reading alone). Three points: 11 and 13 on process 1 (styles 1
// and 3), 12 on process 2 (style 2).
func countedReadsInput(t *testing.T, before, after []countedRead) (*DB, time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reads.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 69; v-- {
		testutil.MustNoErr(t, MigrateDown(path, v), "the release before")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v69 file")
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-R1'), (2, 'PROC-R2')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'STYLE-R1'), (2, 2, 'STYLE-R2'), (3, 1, 'STYLE-R3')`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name) VALUES
			(11, 1, 'PLC-R', 'A'), (12, 2, 'PLC-R', 'B'), (13, 3, 'PLC-R', 'C')`,
	} {
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	start := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	for _, r := range before {
		var anomaly *string
		if r.anomaly != "" {
			anomaly = &r.anomaly
		}
		_, err := raw.Exec(`INSERT INTO counter_snapshots
			(reporting_point_id, count_value, delta, anomaly, operator_confirmed, recorded_ms, process_id, style_id, catid)
			VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			r.point, r.value, r.delta, anomaly, start.Add(r.at).UnixMilli(), r.process, r.style, r.catid)
		testutil.MustNoErr(t, err, "a snapshot of the release before")
	}
	raw.Close()
	db, err = Open(path)
	testutil.MustNoErr(t, err, "the upgrade")
	t.Cleanup(func() { db.Close() })
	for _, r := range after {
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, "begin a read")
		ref, err := stationlog.Append(tx, stationlog.KindReading, stationlog.Reading{Process: r.process, Point: r.point,
			Counter: r.counter, Style: r.style, CATID: r.catid, Value: r.value, Delta: r.delta, Anomaly: r.anomaly,
			At: stationlog.Stamp(start.Add(r.at))})
		testutil.MustNoErr(t, err, "the read's reading")
		if r.point > 0 {
			tag := map[int64]string{11: "A", 12: "B", 13: "C"}[r.point]
			wrote, err := counters.UpdateReportingPointCounted(tx, r.point, "PLC-R", tag, r.value, r.delta > 0, ref)
			testutil.MustNoErr(t, err, "the read's point row")
			if !wrote {
				t.Fatalf("point %d's row was not written", r.point)
			}
		}
		testutil.MustNoErr(t, tx.Commit(), "commit a read")
	}
	return db, start
}

// snapshotsOf is the snapshots the release before wrote for an input's
// reads, oldest first: one per point's read, before the upgrade and after it;
// a station counter's read had none.
func snapshotsOf(before, after []countedRead) []countedRead {
	var out []countedRead
	for _, r := range append(append([]countedRead(nil), before...), after...) {
		if r.point > 0 {
			out = append(out, r)
		}
	}
	return out
}

// countedReadsMix is a day's reads across the upgrade: parts and no part, a
// reset, a jump, a style-less read, the two processes and a station
// counter, the reads after it at times that are not whole milliseconds.
var countedReadsMix = struct{ before, after []countedRead }{
	before: []countedRead{
		{point: 11, process: 1, style: 1, catid: "1001", value: 10, delta: 1, at: time.Minute},
		{point: 12, process: 2, style: 2, catid: "2001", value: 50, delta: 1, at: 2 * time.Minute},
		{point: 11, process: 1, style: 1, catid: "1002", value: 13, delta: 3, at: 3 * time.Minute},
		{point: 11, process: 1, style: 1, catid: "1001", value: 0, delta: 0, anomaly: "reset", at: 4 * time.Minute},
		{point: 13, process: 1, style: 0, value: 7, delta: 1, at: 5 * time.Minute},
		{point: 12, process: 2, style: 2, catid: "2001", value: 900, delta: 850, anomaly: "jump", at: 6 * time.Minute},
	},
	after: []countedRead{
		{point: 11, process: 1, style: 1, catid: "1001", value: 1, delta: 1, at: time.Hour + 1234567},
		{counter: 3, process: 1, value: 40, delta: 1, at: time.Hour + 2*time.Second},
		{point: 11, process: 1, style: 1, catid: "1002", value: 3, delta: 2, at: time.Hour + time.Minute + 999999},
		{point: 13, process: 1, style: 3, catid: "1001", value: 8, delta: 1, at: time.Hour + 2*time.Minute + 500000},
		{point: 11, process: 1, style: 1, catid: "1002", value: 3, delta: 0, anomaly: "reset", at: time.Hour + 3*time.Minute},
	},
}

// TestCountedReads_TheLastCountIsTheSnapshotsOnOneInput checks the record's
// last count (DB.LastCountedAt, the repoint catch-up's, CATID health's slot
// item's and the slot watch's read) against its old source on one input:
// with the history alone (the day the Edge upgrades) and with reads after.
// The old source's answer was the newest counted snapshot's recorded_ms.
func TestCountedReads_TheLastCountIsTheSnapshotsOnOneInput(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		after []countedRead
	}{{"the history alone", nil}, {"reads after the upgrade", countedReadsMix.after}} {
		t.Run(c.name, func(t *testing.T) {
			db, start := countedReadsInput(t, countedReadsMix.before, c.after)
			old := func(process int64) (last time.Time) {
				for _, r := range snapshotsOf(countedReadsMix.before, c.after) {
					if r.process == process && r.delta > 0 {
						last = time.UnixMilli(start.Add(r.at).UnixMilli())
					}
				}
				return last
			}
			for _, process := range []int64{1, 2, 3} {
				got, err := db.LastCountedAt(process)
				testutil.MustNoErr(t, err, "the log")
				if want := old(process); !got.Equal(want) {
					t.Errorf("process %d: the log's last count %v, the snapshots' %v", process, got, want)
				}
			}
		})
	}
}

// TestCountedReads_TheStrokesOnAPartAreTheSnapshotsOnOneInput checks the
// strokes a process counted on a part since a time (DB.SumCounterDeltaSince,
// CATID health's wrong-part item) against its old source on one input, at
// times before, between and inside the reads, on each part and none. The old
// source's answer was the sum of the counted snapshots' deltas on the part
// from the time on.
func TestCountedReads_TheStrokesOnAPartAreTheSnapshotsOnOneInput(t *testing.T) {
	t.Parallel()
	db, start := countedReadsInput(t, countedReadsMix.before, countedReadsMix.after)
	old := func(process int64, catid string, sinceMs int64) (n int64) {
		for _, r := range snapshotsOf(countedReadsMix.before, countedReadsMix.after) {
			if r.process == process && r.catid == catid && start.Add(r.at).UnixMilli() >= sinceMs && r.delta > 0 {
				n += r.delta
			}
		}
		return n
	}
	for _, process := range []int64{1, 2} {
		for _, catid := range []string{"1001", "1002", "2001", ""} {
			for _, since := range []time.Duration{0, 3 * time.Minute, time.Hour, time.Hour + time.Millisecond,
				time.Hour + 2*time.Millisecond, time.Hour + time.Minute + time.Millisecond, 2 * time.Hour} {
				ms := start.Add(since).UnixMilli()
				got, err := db.SumCounterDeltaSince(process, catid, ms)
				testutil.MustNoErr(t, err, "the log")
				if want := old(process, catid, ms); got != want {
					t.Errorf("process %d on %q since +%s: the log's %d strokes, the snapshots' %d", process, catid, since, got, want)
				}
			}
		}
	}
}

// TestCountedReads_TheStyleImpactIsTheSnapshotsOnOneInput checks the style
// delete's impact count of snapshots (DB.StyleDeleteImpact) against its old
// source on one input across the upgrade, for each style: one whose point read
// without a style before the upgrade, and one with no reads. The old source's
// answer was the count of snapshots of the style's points (11, 12 and 13 are
// styles 1, 2 and 3's).
func TestCountedReads_TheStyleImpactIsTheSnapshotsOnOneInput(t *testing.T) {
	t.Parallel()
	db, _ := countedReadsInput(t, countedReadsMix.before, countedReadsMix.after)
	_, err := db.Exec(`INSERT INTO styles (id, process_id, name) VALUES (4, 2, 'STYLE-R4')`)
	testutil.MustNoErr(t, err, "a style with no reads")
	for _, style := range []int64{1, 2, 3, 4} {
		imp, err := db.StyleDeleteImpact(style)
		testutil.MustNoErr(t, err, "the impact")
		var want int
		for _, r := range snapshotsOf(countedReadsMix.before, countedReadsMix.after) {
			if r.point-10 == style {
				want++
			}
		}
		if imp.Snapshots != want {
			t.Errorf("style %d: the log's %d readings, the snapshots' %d", style, imp.Snapshots, want)
		}
	}
}

// boundRig is a born Edge with processes 1 (points 11 on style 1 and 13 on
// style 3), 2 (point 12 on style 2) and 3 (no point), every point on PLC-B.
func boundRig(t *testing.T) *DB {
	t.Helper()
	db := coverageDB(t)
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-B1'), (2, 'PROC-B2'), (3, 'PROC-B3')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'STYLE-B1'), (2, 2, 'STYLE-B2'), (3, 1, 'STYLE-B3')`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name) VALUES
			(11, 1, 'PLC-B', 'A'), (12, 2, 'PLC-B', 'B'), (13, 3, 'PLC-B', 'C')`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	return db
}

// boundRead writes a point's read as the counted poll does (Engine.countRead):
// its reading and, when it counted, a draw of it taking out (the wrong part or
// not), with the point's row, in one transaction. It returns the reading's
// time as LastCounted answers it.
func boundRead(t *testing.T, db *DB, point, process, value, delta int64, catid string, out protocol.StrokeKind, at time.Time) time.Time {
	t.Helper()
	var tag string
	testutil.MustNoErr(t, db.QueryRow(`SELECT tag_name FROM reporting_points WHERE id = ?`, point).Scan(&tag), "the point's tag")
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin a read")
	defer tx.Rollback()
	ref, err := stationlog.Append(tx, stationlog.KindReading, stationlog.Reading{Process: process, Point: point, Style: 1,
		CATID: catid, Value: value, Delta: delta, At: stationlog.Stamp(at)})
	testutil.MustNoErr(t, err, "the reading")
	if delta > 0 {
		_, err = stationlog.Append(tx, stationlog.KindDraw, stationlog.Draw{Reading: ref.ID, Rule: protocol.CountRuleVersion,
			Out: protocol.StrokeOutcome{Kind: out}})
		testutil.MustNoErr(t, err, "the draw")
	}
	wrote, err := counters.UpdateReportingPointCounted(tx, point, "PLC-B", tag, value, delta > 0, ref)
	testutil.MustNoErr(t, err, "the point's row")
	if !wrote {
		t.Fatalf("point %d's row was not written", point)
	}
	testutil.MustNoErr(t, tx.Commit(), "commit a read")
	return time.UnixMilli(at.UnixMilli())
}

// poison appends a reading row whose body is not JSON: a reader that reads it
// fails with SQLite's "malformed JSON", so a reader that passes over it read
// no more than it had to.
func poison(t *testing.T, db *DB, era int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO station_log (era, id, kind, body)
		SELECT ?1, COALESCE(MAX(id), 0) + 1, 'reading', 'not json' FROM station_log WHERE era = ?1`, era)
	testutil.MustNoErr(t, err, "a poisoned row")
}

// TestCountedReads_AProcessThatNeverCountedReadsNoLog: the record's last count
// and the wrong-part run start from the reading each of the process's points
// carries on its row (counters.UpdateReportingPointCounted, in the counted
// poll's own statement), so a process whose points never counted answers at
// once with no row of the log read, whatever the log holds: here a reading
// row that is not JSON before, between and after the counted rows, and in the
// readings history. Process 2's point read once and counted nothing (a reset);
// process 3 has no point. Process 1 counted, and its answers read its newest
// counted reading and the draws behind it, no further.
func TestCountedReads_AProcessThatNeverCountedReadsNoLog(t *testing.T) {
	t.Parallel()
	db := boundRig(t)
	start := time.Now().Add(-time.Hour).UTC()
	poison(t, db, protocol.LogEraReadingsHistory)
	poison(t, db, stationlog.FirstEra)
	boundRead(t, db, 11, 1, 10, 2, "1001", protocol.StrokeWrongPart, start)
	poison(t, db, stationlog.FirstEra)
	last := boundRead(t, db, 11, 1, 11, 1, "1001", protocol.StrokeCharged, start.Add(time.Minute+1234567))
	boundRead(t, db, 12, 2, 0, 0, "2001", "", start.Add(2*time.Minute))
	poison(t, db, stationlog.FirstEra)

	for _, c := range []struct {
		process int64
		last    time.Time
	}{{1, last}, {2, time.Time{}}, {3, time.Time{}}} {
		got, err := db.LastCountedAt(c.process)
		if err != nil {
			t.Errorf("process %d's last count read a row it had no need of: %v", c.process, err)
		} else if !got.Equal(c.last) {
			t.Errorf("process %d's last count %v, want %v", c.process, got, c.last)
		}
		run, err := db.LatestWrongPartRun(c.process)
		if err != nil {
			t.Errorf("process %d's wrong-part run read a row it had no need of: %v", c.process, err)
		} else if run != (stationlog.WrongPartRun{}) {
			t.Errorf("process %d's wrong-part run %+v, want none: its newest counted reading drew no wrong part", c.process, run)
		}
	}
}

// TestCountedReads_ARepointedPointDoesNotAnswerForItsOldProcess: a point's
// counts answer for its process (the record's last count, the wrong-part run)
// only until it is re-pointed: a PLC or tag change (counters.UpdateReportingPoint)
// or a move to another process, its own or its style's (processes.UpdateStyle).
// Each clears the reading its row carries, so its old counts answer neither
// for the process it read them for nor for the one it moved to, nor for the
// first again when it moves back. A count read for the old process and
// written after the move (the poll's list read before it) answers for
// neither. A style flip on the same process keeps them, and a count after the
// re-point answers again.
func TestCountedReads_ARepointedPointDoesNotAnswerForItsOldProcess(t *testing.T) {
	t.Parallel()
	start := time.Now().Add(-time.Hour).UTC()
	for _, c := range []struct {
		name    string
		repoint func(t *testing.T, db *DB)
		kept    bool
	}{
		{"a tag change", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A2", 1, true), "re-point to A2")
		}, false},
		{"a PLC change", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B2", "A", 1, true), "re-point to PLC-B2")
		}, false},
		{"to another process's style", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A", 2, true), "point 11 to style 2")
		}, false},
		{"its style to another process", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateStyle(1, "STYLE-B1", "", 2), "style 1 to process 2")
		}, false},
		{"to another process's style and back", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A", 2, true), "point 11 to style 2")
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A", 1, true), "point 11 back to style 1")
		}, false},
		{"its style to another process and back", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateStyle(1, "STYLE-B1", "", 2), "style 1 to process 2")
			testutil.MustNoErr(t, db.UpdateStyle(1, "STYLE-B1", "", 1), "style 1 back to process 1")
		}, false},
		{"a count read before a move, written after it", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A", 2, true), "point 11 to style 2")
			boundRead(t, db, 11, 1, 13, 1, "1002", protocol.StrokeWrongPart, start.Add(90*time.Second))
		}, false},
		{"a style flip on its process", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateReportingPoint(11, "PLC-B", "A", 3, true), "point 11 to style 3")
		}, true},
		{"a save of its style that moves nothing", func(t *testing.T, db *DB) {
			testutil.MustNoErr(t, db.UpdateStyle(1, "STYLE-B1-RENAMED", "", 1), "style 1 renamed")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := boundRig(t)
			boundRead(t, db, 11, 1, 10, 1, "1001", protocol.StrokeCharged, start)
			last := boundRead(t, db, 11, 1, 12, 2, "1002", protocol.StrokeWrongPart, start.Add(time.Minute))
			c.repoint(t, db)
			want, wantRun := time.Time{}, stationlog.WrongPartRun{}
			if c.kept {
				want, wantRun = last, stationlog.WrongPartRun{CATID: "1002", Since: last, Before: "1001"}
			}
			for _, process := range []int64{1, 2} {
				got, err := db.LastCountedAt(process)
				testutil.MustNoErr(t, err, "the last count")
				run, err := db.LatestWrongPartRun(process)
				testutil.MustNoErr(t, err, "the wrong-part run")
				w, wr := time.Time{}, stationlog.WrongPartRun{}
				if process == 1 {
					w, wr = want, wantRun
				}
				if !got.Equal(w) {
					t.Errorf("process %d's last count %v after %s, want %v", process, got, c.name, w)
				}
				if run.CATID != wr.CATID || !run.Since.Equal(wr.Since) || run.Before != wr.Before || run.FromLogStart != wr.FromLogStart {
					t.Errorf("process %d's wrong-part run %+v after %s, want %+v", process, run, c.name, wr)
				}
			}
			if c.kept {
				return
			}
			var plc, tag string
			var style int64
			testutil.MustNoErr(t, db.QueryRow(`SELECT plc_name, tag_name, style_id FROM reporting_points WHERE id = 11`).Scan(&plc, &tag, &style), "the point")
			var process int64
			testutil.MustNoErr(t, db.QueryRow(`SELECT process_id FROM styles WHERE id = ?`, style).Scan(&process), "the point's process")
			tx, err := db.Begin()
			testutil.MustNoErr(t, err, "begin")
			ref, err := stationlog.Append(tx, stationlog.KindReading, stationlog.Reading{Process: process, Point: 11, Style: style,
				CATID: "1001", Value: 3, Delta: 3, At: stationlog.Stamp(start.Add(2 * time.Minute))})
			testutil.MustNoErr(t, err, "a count after the re-point")
			_, err = counters.UpdateReportingPointCounted(tx, 11, plc, tag, 3, true, ref)
			testutil.MustNoErr(t, err, "the point's row")
			testutil.MustNoErr(t, tx.Commit(), "commit")
			got, err := db.LastCountedAt(process)
			testutil.MustNoErr(t, err, "the last count")
			if want := time.UnixMilli(start.Add(2 * time.Minute).UnixMilli()); !got.Equal(want) {
				t.Errorf("process %d's last count %v after a count since %s, want it: %v", process, got, c.name, want)
			}
		})
	}
}

// TestCountedReads_ARekeyedLogAnswersAsBefore: a re-key (stationlog.Rekey, the
// log's rows from a point on moved into the next era) moves the newest counted
// reading a point's row carries with its row, so the record's last count and
// the wrong-part run answer as before it; a reading below the point stays
// where it was, and so does the row that carries it.
func TestCountedReads_ARekeyedLogAnswersAsBefore(t *testing.T) {
	t.Parallel()
	db := boundRig(t)
	start := time.Now().Add(-time.Hour).UTC()
	boundRead(t, db, 12, 2, 50, 1, "2001", protocol.StrokeCharged, start)
	boundRead(t, db, 11, 1, 10, 1, "1001", protocol.StrokeCharged, start.Add(time.Minute))
	boundRead(t, db, 11, 1, 12, 2, "1002", protocol.StrokeWrongPart, start.Add(2*time.Minute))
	boundRead(t, db, 13, 1, 7, 1, "1002", protocol.StrokeWrongPart, start.Add(3*time.Minute))
	answers := func() string {
		var b strings.Builder
		for _, process := range []int64{1, 2} {
			last, err := db.LastCountedAt(process)
			testutil.MustNoErr(t, err, "the last count")
			run, err := db.LatestWrongPartRun(process)
			testutil.MustNoErr(t, err, "the wrong-part run")
			fmt.Fprintf(&b, "process %d: %s %+v\n", process, last.UTC().Format(time.RFC3339Nano), run)
		}
		return b.String()
	}
	carried := func() string {
		var out string
		testutil.MustNoErr(t, db.QueryRow(`SELECT group_concat(id || '@' || last_counted_era || '/' || last_counted_id, ' ')
			FROM (SELECT * FROM reporting_points ORDER BY id)`).Scan(&out), "the points' rows")
		return out
	}
	before := answers()
	if got, want := carried(), "11@1/5 12@1/1 13@1/7"; got != want {
		t.Fatalf("the points carry %s before the re-key, want %s", got, want)
	}
	moved, err := stationlog.Rekey(db.DB, 1, 3, 2)
	testutil.MustNoErr(t, err, "the re-key")
	if moved != 6 {
		t.Fatalf("the re-key moved %d rows, want 6", moved)
	}
	if got, want := carried(), "11@2/3 12@1/1 13@2/5"; got != want {
		t.Errorf("the points carry %s after the re-key, want %s (the rows from 3 on are era 2's from 1)", got, want)
	}
	if after := answers(); after != before {
		t.Errorf("the readers after the re-key:\n%swant as before it:\n%s", after, before)
	}
}
