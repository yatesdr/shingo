package main

import (
	"database/sql"
	"fmt"
	"sort"
	"time"

	"shingo/protocol"
)

// The LINES table: each line's last PLC tick, where a line is a process with a
// counter on an Edge. The clock is the reading's own (its at, which the PLC
// manager stamps on its clock, the sim clock in a sim build), so every line on
// every Edge reads on one clock, and the end is the last tick on any line
// read. A tick is a reading row of the Edge's station log with a positive
// delta (measureEdgeWork says which rows). report.addEdges makes a stopped line a violation at the top of the
// report, since a tick count alone reads a stopped line as a running one. A
// line stopped when its last tick is more than strandedQuiet sim-minutes
// before the end.
// PIN: TestLineTicks_ALineThatStoppedIsAFinding

type lineTick struct {
	line  string // the process's name
	ticks int64
	last  time.Time
}

// stoppedLine is a line whose last tick came long before the end.
type stoppedLine struct {
	station, line string
	last          time.Time
	before        time.Duration
}

// readLineTicks reads each process's PLC ticks and its last one. A reading
// with no process (0, or its process gone) folds under its production
// counter's PLC name; one with neither under "". An Edge before v85 keeps the
// production counters in a table of their own (reporting_points).
func readLineTicks(db *sql.DB) ([]lineTick, error) {
	var merged bool
	if err := db.QueryRow(`SELECT COUNT(*) > 0 FROM pragma_table_info('line_counters') WHERE name = 'point'`).Scan(&merged); err != nil {
		return nil, err
	}
	made := `SELECT id AS point, plc_name FROM reporting_points`
	if merged {
		made = `SELECT point, plc_name FROM line_counters WHERE point IS NOT NULL`
	}
	rows, err := db.Query(`SELECT COALESCE(p.name, made.plc_name, ''), COUNT(*), MAX(json_extract(l.body, '$.at'))
		FROM station_log l
		LEFT JOIN (`+made+`) made ON made.point = json_extract(l.body, '$.point')
		LEFT JOIN processes p ON p.id = json_extract(l.body, '$.process')
		WHERE l.kind = ? AND json_extract(l.body, '$.delta') > 0
		GROUP BY 1 ORDER BY 1`, protocol.LogKindReading)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lineTick
	for rows.Next() {
		var l lineTick
		var at string
		if err := rows.Scan(&l.line, &l.ticks, &at); err != nil {
			return nil, err
		}
		if l.last, err = time.Parse(protocol.LogTimeLayout, at); err != nil {
			return nil, fmt.Errorf("line %q: its last reading's at: %w", l.line, err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// lineEnd is the last tick on any line read.
func lineEnd(edges []*edgeReading) time.Time {
	var end time.Time
	for _, e := range edges {
		if e == nil {
			continue
		}
		for _, l := range e.lines {
			if l.last.After(end) {
				end = l.last
			}
		}
	}
	return end
}

// stoppedLines is every line that stopped, the longest stopped first.
func stoppedLines(edges []*edgeReading) []stoppedLine {
	end := lineEnd(edges)
	var out []stoppedLine
	for _, e := range edges {
		if e == nil {
			continue
		}
		for _, l := range e.lines {
			if before := end.Sub(l.last); before > strandedQuiet*time.Minute {
				out = append(out, stoppedLine{station: e.station, line: l.line, last: l.last, before: before})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].before > out[j].before })
	return out
}

// stoppedText is a stopped line's one sentence, the finding and the violation.
func stoppedText(s stoppedLine) string {
	return fmt.Sprintf("LINE STOPPED: %s %s last ticked at %s, %.1f sim-min before the last tick on any line",
		s.station, s.line, s.last.Format("15:04:05"), s.before.Minutes())
}

// printLineTicks is the table under the stranded orders: every line, its ticks,
// its last tick and how long before the end it came.
func printLineTicks(edges []*edgeReading) {
	end := lineEnd(edges)
	if end.IsZero() {
		fmt.Println("LINES  n/a (no Edge database read, or no PLC ticks in it)")
		fmt.Println()
		return
	}
	fmt.Printf("LINES  last PLC tick per line (the counter's clock; the end is the last tick on any line, %s)\n", end.Format("15:04:05"))
	for _, e := range edges {
		if e == nil {
			continue
		}
		for _, l := range e.lines {
			before := end.Sub(l.last)
			mark := ""
			if before > strandedQuiet*time.Minute {
				mark = "  STOPPED"
			}
			fmt.Printf("        %-14s %-12s ticks %-6d last %s  %.1f sim-min before the end%s\n",
				e.station, l.line, l.ticks, l.last.Format("15:04:05"), before.Minutes(), mark)
		}
	}
	fmt.Println()
}
