package store

import (
	"fmt"
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v85File is a file of the schema before v85 with rows in it.
func v85File(t *testing.T, rows ...string) string {
	t.Helper()
	path := bornAt(t, 84)
	execAll(t, rawDB(t, path), rows...)
	return path
}

// v85Lines is two counted lines and one switched off. Points 3 and 7 and
// station counters 3 and 7 share their numbers, and rows deleted since left
// both sequences above their tables: the points' at 12, the stations' at 9.
var v85Lines = []string{
	`INSERT INTO processes (id, name, active_style_id, counter_plc_name, counter_tag_name, counter_enabled) VALUES
		(1, 'SYN-A', 11, 'SYN-PLC-A', 'A.CNT', 1), (2, 'SYN-B', 21, 'SYN-PLC-B', 'B.CNT', 1),
		(3, 'SYN-OFF', 31, 'SYN-PLC-B', 'OFF.CNT', 0), (4, 'SYN-NONE', NULL, '', '', 0)`,
	`INSERT INTO styles (id, process_id, name) VALUES (11, 1, 'A1'), (21, 2, 'B1'), (31, 3, 'OFF1')`,
	`INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_poll_at, last_part_at, enabled,
			warlink_managed, last_counted_era, last_counted_id) VALUES
		(3, 21, 'SYN-PLC-B', 'B.CNT', 9120, '2026-01-02 10:00:00', '2026-01-02 09:59:00', 1, 1, 1, 41),
		(7, 11, 'SYN-PLC-A', 'A.CNT', 412, '2026-01-02 10:00:01', '2026-01-02 10:00:01', 1, 0, 1, 40),
		(8, 31, 'SYN-PLC-B', 'OFF.CNT', 55, '2026-01-01 04:00:00', NULL, 0, 0, NULL, NULL)`,
	`INSERT INTO line_counters (id, process_id, label, plc_name, tag_name, last_count, last_poll_at, warlink_managed,
			tag_name_2, last_count_2, last_poll_at_2, warlink_managed_2, deepest_run_out) VALUES
		(3, 1, 'load', 'SYN-PLC-A', 'Sta010.CNT', 77, '2026-01-02 10:00:02', 1, '', 0, NULL, 0, 6),
		(7, 2, '', 'SYN-PLC-C', 'Sta020.L', 5, NULL, 0, 'Sta020.R', 9, '2026-01-02 10:00:03', 1, 0)`,
	`INSERT INTO process_nodes (id, process_id, code, name, core_node_name, line_counter_id) VALUES
		(1, 1, 'N1', 'N1', 'SYN-N1', 3), (2, 1, 'N2', 'N2', 'SYN-N2', NULL),
		(3, 2, 'N3', 'N3', 'SYN-N3', 7), (4, 2, 'N4', 'N4', 'SYN-N4', NULL), (5, 3, 'N5', 'N5', 'SYN-N5', NULL)`,
	`INSERT OR REPLACE INTO sqlite_sequence (rowid, name, seq)
		SELECT rowid, name, CASE name WHEN 'reporting_points' THEN 12 ELSE 9 END FROM sqlite_sequence
		 WHERE name IN ('reporting_points', 'line_counters')`,
}

// v85Counters is every counter of the file, a line each under the number the
// log knows it by, with all it has read, and every position with the PLC and
// tag it is counted at: read off the two tables before v85, off the one after.
func v85Counters(t *testing.T, path string) (counters, positions []string) {
	t.Helper()
	db := rawDB(t, path)
	defer db.Close()
	const readings = `last_count, COALESCE(last_poll_at, 'unread'), COALESCE(last_part_at, 'no part'), warlink_managed,
		COALESCE(last_counted_era || '/' || last_counted_id, 'none')`
	points := `SELECT 'point', id, plc_name, tag_name, ` + readings + ` FROM reporting_points`
	stations := `SELECT 'counter', id, process_id, label, plc_name, tag_name, last_count, COALESCE(last_poll_at, 'unread'), warlink_managed,
		tag_name_2, last_count_2, COALESCE(last_poll_at_2, 'unread'), warlink_managed_2, deepest_run_out FROM line_counters`
	at := `SELECT n.id, COALESCE(lc.plc_name, p.counter_plc_name), COALESCE(lc.tag_name || '+' || lc.tag_name_2, p.counter_tag_name)
		FROM process_nodes n JOIN processes p ON p.id = n.process_id LEFT JOIN line_counters lc ON lc.id = n.line_counter_id ORDER BY n.id`
	if v73Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('line_counters') WHERE name = 'point'`) == 1 {
		points = `SELECT 'point', point, plc_name, tag_name, ` + readings + ` FROM line_counters WHERE point IS NOT NULL`
		stations += ` WHERE point IS NULL`
		at = `SELECT n.id, COALESCE(lc.plc_name, c.plc_name), COALESCE(lc.tag_name || '+' || lc.tag_name_2, c.tag_name)
			FROM process_nodes n LEFT JOIN line_counters lc ON lc.id = n.line_counter_id
			LEFT JOIN line_counters c ON c.process_id = n.process_id AND c.point IS NOT NULL ORDER BY n.id`
	}
	return append(queryLines(t, db, points+` ORDER BY 2`), queryLines(t, db, stations+` ORDER BY 2`)...), queryLines(t, db, at)
}

// v85At opens the file at version v and closes it.
func v85At(t *testing.T, path string, v int) {
	t.Helper()
	db, err := openAt(path, v)
	testutil.MustNoErr(t, err, fmt.Sprintf("migrate to %d", v))
	testutil.MustNoErr(t, db.Close(), "close")
}

// TestV85_EveryCounterKeepsItsNumberAndItsReadings: v85 puts the production
// counters in the stations' table. Every counter keeps the number the log
// knows it by, its count, polls, last part, publishing and newest counted
// reading, and every position is counted at the PLC and tag it was, where the
// two kinds' numbers collide; so do the down step and a second way up. The
// shape is a born database's.
func TestV85_EveryCounterKeepsItsNumberAndItsReadings(t *testing.T) {
	t.Parallel()
	path := v85File(t, v85Lines...)
	counters, positions := v85Counters(t, path)
	if len(counters) != 5 || len(positions) != 5 {
		t.Fatalf("no input: the file has %d counters and %d positions", len(counters), len(positions))
	}
	same := func(when string) {
		t.Helper()
		c, p := v85Counters(t, path)
		if !slices.Equal(c, counters) {
			t.Errorf("%s the counters are\n  %q\nwant\n  %q", when, c, counters)
		}
		if !slices.Equal(p, positions) {
			t.Errorf("%s the positions are counted at\n  %q\nwant\n  %q", when, p, positions)
		}
	}
	v85At(t, path, 85)
	same("after v85")
	tables := []string{"line_counters", "processes"}
	if missing, differs := schema.Compare(v73Cut(schema.ParseShape(schema.Baseline), tables...),
		v73Shape(t, path, tables...)); len(missing)+len(differs) > 0 {
		t.Errorf("v85 does not reach a born database's shape: missing %q, differs %q", missing, differs)
	}
	v85At(t, path, 85)
	same("after a second start")
	testutil.MustNoErr(t, MigrateDown(path, 85), "migrate down 85")
	same("after down 85")
	if on := v73Count(t, path, `SELECT COUNT(*) FROM reporting_points rp JOIN processes p ON p.active_style_id = rp.style_id
		WHERE rp.enabled = p.counter_enabled`); on != 3 {
		t.Errorf("after down 85, %d of the 3 points are on their process's running style and as its switch says", on)
	}
	v85At(t, path, 85)
	same("up again")
}

// TestV85_ANewCounterTakesNoOldNumber: a counter made after v85, of either
// kind, and one made after its down step, takes a number above every one
// either table gave out, a counter's deleted since among them, so no log row
// of a deleted counter reads as its.
func TestV85_ANewCounterTakesNoOldNumber(t *testing.T) {
	t.Parallel()
	path := v85File(t, v85Lines...)
	v85At(t, path, 85)
	db, err := Open(path)
	testutil.MustNoErr(t, err, "open")
	made, err := db.CreateLineCounter(1, "", "SYN-PLC-A", "Sta030.CNT", "")
	testutil.MustNoErr(t, err, "a station counter")
	testutil.MustNoErr(t, db.SetProcessCounter(4, "SYN-PLC-D", "D.CNT", true, "", false), "a production counter")
	c, err := db.ProductionCounter(4)
	testutil.MustNoErr(t, err, "the production counter")
	testutil.MustNoErr(t, db.DeleteProcess(4), "delete the newest counter's process")
	db.Close()
	if made <= 12 || c.Point <= 12 || c.Point == made {
		t.Errorf("the new counters are station %d and point %d, want two numbers above 12", made, c.Point)
	}
	for v := latestVersion(); v >= 85; v-- {
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down")
	}
	raw := rawDB(t, path)
	execAll(t, raw, `INSERT INTO reporting_points (style_id, plc_name, tag_name) VALUES (31, 'SYN-PLC-B', 'NEW.CNT')`)
	if n := v73Count(t, path, `SELECT MAX(id) FROM reporting_points`); n <= max(made, c.Point) {
		t.Errorf("a point made after the down step is %d, want one above %d", n, max(made, c.Point))
	}
}

// TestV85_AFileThatWasNotInStep: the states a build before v85 can leave. A
// point the poll did not read though its process counts (switched off, or left
// on another process's style) is unread, so its first read charges nothing
// instead of all since; so is the counter of a process that has no point yet.
// The poll's own counter keeps its reading, with its process's running style
// cleared too. A process that names no tag keeps its PLC. A second process on
// one tag loses the tag, not its start. A point no process counts on goes. The
// down step and a second way up keep all of it, a counter whose process has no
// running style included.
func TestV85_AFileThatWasNotInStep(t *testing.T) {
	t.Parallel()
	path := v85File(t,
		`INSERT INTO processes (id, name, active_style_id, counter_plc_name, counter_tag_name, counter_enabled) VALUES
			(1, 'POINT-OFF', 11, 'SYN-PLC', 'A', 1), (2, 'STYLE-ELSEWHERE', 21, 'SYN-PLC', 'B', 1),
			(3, 'NO-POINT', NULL, 'SYN-PLC', 'C', 1), (4, 'CLEARED', NULL, 'SYN-PLC', 'D', 1),
			(5, 'NO-TAG', 51, 'SYN-PLC', '', 1), (6, 'SECOND', 61, 'SYN-PLC', 'D', 1)`,
		`INSERT INTO styles (id, process_id, name) VALUES (11, 1, 'S1'), (21, 2, 'S2'), (41, 4, 'S4'), (51, 5, 'S5'), (61, 6, 'S6')`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_poll_at, enabled, warlink_managed) VALUES
			(1, 11, 'SYN-PLC', 'A', 100, '2026-01-01 00:00:00', 0, 1), (2, 11, 'SYN-PLC', 'B', 200, '2026-01-01 00:00:00', 1, 0),
			(4, 41, 'SYN-PLC', 'D', 400, '2026-01-01 00:00:00', 1, 0), (9, 11, 'SYN-PLC', 'GHOST', 900, '2026-01-01 00:00:00', 1, 0)`)
	v85At(t, path, 85)
	db := rawDB(t, path)
	const counters = `SELECT p.name, c.point, c.plc_name, '<' || c.tag_name || '>', c.last_count, COALESCE(c.last_poll_at, 'unread'), c.warlink_managed
		FROM processes p LEFT JOIN line_counters c ON c.process_id = p.id AND c.point IS NOT NULL ORDER BY p.id`
	got := queryLines(t, db, counters)
	want := []string{
		"POINT-OFF 1 SYN-PLC <A> 0 unread 1",
		"STYLE-ELSEWHERE 2 SYN-PLC <B> 0 unread 0",
		"NO-POINT 13 SYN-PLC <C> 0 unread 0",
		"CLEARED 4 SYN-PLC <D> 400 2026-01-01 00:00:00 0",
		"NO-TAG 14 SYN-PLC <> 0 unread 0",
		"SECOND 15 SYN-PLC <> 0 unread 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the production counters are\n  %q\nwant\n  %q", got, want)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM line_counters`); n != 6 {
		t.Errorf("the file has %d counters, want the 6 processes' own", n)
	}
	testutil.MustNoErr(t, db.Close(), "close")
	testutil.MustNoErr(t, MigrateDown(path, 85), "migrate down 85")
	v85At(t, path, 85)
	// The last two name no tag, so no reading has their number: they take new ones.
	if again := queryLines(t, rawDB(t, path), counters); len(again) != 6 || !slices.Equal(again[:4], want[:4]) {
		t.Errorf("after the down step and a second way up the production counters are\n  %q\nwant\n  %q", again, want)
	}
}

// TestV85_TheCountersOutlastTheOldTables: the release a refused start sends a
// person to makes the tables it misses and the process's two columns again, empty,
// in that release's own shape. This build's next start takes them away and
// every counter is as v85 left it, but for one that release was given, which
// is taken as new, its number no other's.
func TestV85_TheCountersOutlastTheOldTables(t *testing.T) {
	t.Parallel()
	path := v85File(t, v85Lines...)
	v85At(t, path, 85)
	counters, positions := v85Counters(t, path)
	execAll(t, rawDB(t, path),
		`CREATE TABLE reporting_points (id INTEGER PRIMARY KEY AUTOINCREMENT, style_id INTEGER NOT NULL, plc_name TEXT NOT NULL,
			tag_name TEXT NOT NULL, last_count INTEGER NOT NULL DEFAULT 0, last_poll_at TEXT, last_part_at TEXT,
			enabled INTEGER NOT NULL DEFAULT 1, warlink_managed INTEGER NOT NULL DEFAULT 0, UNIQUE(plc_name, tag_name))`,
		`CREATE TABLE counter_snapshots (id INTEGER PRIMARY KEY AUTOINCREMENT, reporting_point_id INTEGER NOT NULL, count_value INTEGER NOT NULL,
			delta INTEGER NOT NULL DEFAULT 0, anomaly TEXT, operator_confirmed INTEGER NOT NULL DEFAULT 0, recorded_at TEXT NOT NULL,
			recorded_ms INTEGER, process_id INTEGER, style_id INTEGER, catid TEXT NOT NULL DEFAULT '')`,
		`ALTER TABLE processes ADD COLUMN counter_plc_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE processes ADD COLUMN counter_tag_name TEXT NOT NULL DEFAULT ''`,
		`INSERT INTO styles (id, process_id, name) VALUES (41, 4, 'S4')`,
		`UPDATE processes SET active_style_id = 41, counter_plc_name = 'SYN-PLC-D', counter_tag_name = 'D.CNT', counter_enabled = 1 WHERE id = 4`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_poll_at) VALUES (3, 41, 'SYN-PLC-D', 'D.CNT', 6, '2026-01-03 00:00:00')`)
	v85At(t, path, 85)
	got, at := v85Counters(t, path)
	made := v73Count(t, path, `SELECT point FROM line_counters WHERE process_id = 4`)
	if made <= 12 {
		t.Errorf("the counter that release was given is point %d, want a number above 12", made)
	}
	got = slices.DeleteFunc(got, func(line string) bool {
		return line == fmt.Sprintf("point %d SYN-PLC-D D.CNT 6 2026-01-03 00:00:00 no part 0 none", made)
	})
	if !slices.Equal(got, counters) || !slices.Equal(at, positions) {
		t.Errorf("after the old release and back the counters are\n  %q\nwant\n  %q\npositions\n  %q\nwant\n  %q", got, counters, at, positions)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'reporting_points'`); n != 0 {
		t.Error("reporting_points is still there")
	}
}
