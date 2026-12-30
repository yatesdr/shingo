package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestLineTicks_ALineThatStoppedIsAFinding: a line whose last PLC tick is more
// than strandedQuiet before the run's last tick anywhere stopped, and the
// stopped lines come longest stopped first.
//
// Scar: a sim run's line 2 stopped before the end with nothing coming for it,
// and the report printed its tick count beside the others as a line that kept
// running.
func TestLineTicks_ALineThatStoppedIsAFinding(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 10, 12, 6, 15, 0, 0, time.UTC)
	edges := []*edgeReading{
		{station: "edge1.line1", lines: []lineTick{{line: "PRESS-1", ticks: 354, last: end}, {line: "WELD-3", ticks: 448, last: end.Add(-20 * time.Minute)}}},
		{station: "edge2.line1", lines: []lineTick{{line: "LINE-2", ticks: 140, last: end.Add(-83 * time.Minute)}}},
	}
	got := stoppedLines(edges)
	if len(got) != 2 || got[0].line != "LINE-2" || got[1].line != "WELD-3" {
		t.Fatalf("stopped lines %+v; want LINE-2 then WELD-3, longest stopped first", got)
	}
	if got[0].before != 83*time.Minute {
		t.Errorf("LINE-2 stopped %v before the end, want 83m", got[0].before)
	}
}

// TestLineTicks_ReadFromTheStationLogsReadings: a line's ticks are the Edge's
// station-log readings with a positive delta, in every era (the readings
// history's too), each named by its process, else its production counter's PLC;
// a station counter's reading is a tick of its process. The last tick is the
// newest such reading's at; a zero-delta reading and a row of another kind are
// no tick. An Edge before v85 answers the same off its reporting_points.
func TestLineTicks_ReadFromTheStationLogsReadings(t *testing.T) {
	t.Parallel()
	at := func(min int) time.Time { return time.Date(2026, 12, 12, 6, min, 0, 0, time.UTC) }
	row := func(era, id int64, kind, body string, min int) string {
		return fmt.Sprintf(`(%d, %d, '%s', '{%s, "at": "%s"}')`, era, id, kind, body, at(min).Format(protocol.LogTimeLayout))
	}
	for name, made := range map[string][]string{
		"one table of counters": {
			`CREATE TABLE line_counters (id INTEGER PRIMARY KEY, plc_name TEXT, point INTEGER)`,
			`INSERT INTO line_counters (id, plc_name, point) VALUES (7, 'PLC-STATION', NULL), (8, 'PLC-1', 1), (9, 'PLC-7', 7)`,
		},
		"an Edge before v85": {
			`CREATE TABLE line_counters (id INTEGER PRIMARY KEY, plc_name TEXT)`,
			`CREATE TABLE reporting_points (id INTEGER PRIMARY KEY, plc_name TEXT)`,
			`INSERT INTO line_counters (id, plc_name) VALUES (7, 'PLC-STATION')`,
			`INSERT INTO reporting_points (id, plc_name) VALUES (1, 'PLC-1'), (7, 'PLC-7')`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "shingoedge.db"))
			testutil.MustNoErr(t, err, "open the Edge's database")
			defer db.Close()
			for _, s := range append([]string{
				`CREATE TABLE station_log (era INTEGER NOT NULL, id INTEGER NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL,
					PRIMARY KEY (era, id)) WITHOUT ROWID`,
				`CREATE TABLE processes (id INTEGER PRIMARY KEY, name TEXT)`,
				`INSERT INTO processes (id, name) VALUES (1, 'PRESS-1'), (2, 'WELD-3')`,
				`INSERT INTO station_log (era, id, kind, body) VALUES ` + strings.Join([]string{
					row(protocol.LogEraReadingsHistory, 3, "reading", `"process": 1, "point": 1, "delta": 1`, 1),
					row(1, 1, "reading", `"process": 1, "point": 1, "delta": 2`, 5),
					row(1, 2, "reading", `"process": 1, "point": 1, "delta": 0`, 9),
					row(1, 3, "draw", `"process": 1, "delta": 4`, 9),
					row(1, 4, "reading", `"process": 2, "counter": 5, "delta": 3`, 4),
					row(1, 5, "reading", `"process": 0, "point": 7, "delta": 1`, 2),
				}, ", "),
			}, made...) {
				_, err := db.Exec(s)
				testutil.MustNoErr(t, err, s)
			}
			lines, err := readLineTicks(db)
			testutil.MustNoErr(t, err, "readLineTicks")
			var got []string
			for _, l := range lines {
				got = append(got, fmt.Sprintf("%s %d %s", l.line, l.ticks, l.last.Format("15:04")))
			}
			if want := "PLC-7 1 06:02; PRESS-1 2 06:05; WELD-3 1 06:04"; strings.Join(got, "; ") != want {
				t.Errorf("lines %q, want %q: a line's ticks are its readings with a positive delta, in every era, "+
					"named by the process else the production counter's PLC, its last the newest one's at (readLineTicks)",
					strings.Join(got, "; "), want)
			}
		})
	}
}
