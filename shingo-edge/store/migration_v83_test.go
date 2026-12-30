package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// bornAt is a born database taken down to version's schema.
func bornAt(t *testing.T, version int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "born.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > version; v-- {
		testutil.MustNoErr(t, MigrateDown(path, v), fmt.Sprintf("migrate down %d", v))
	}
	return path
}

// v83File is a file of v0.24.2's schema (v74), the oldest v83 has to take,
// with rows in it.
func v83File(t *testing.T, rows ...string) string {
	t.Helper()
	path := bornAt(t, 74)
	execAll(t, rawDB(t, path), rows...)
	return path
}

// v83LiveLog is a line whose point 11 counted twice since the log began: the
// run's start row, its two readings and a seat's row, in era 1.
var v83LiveLog = []string{
	`INSERT INTO processes (id, name) VALUES (1, 'SYN-LINE')`,
	`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'SYN-STYLE')`,
	`INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_counted_era, last_counted_id)
		VALUES (11, 1, 'SYN-PLC', 'A', 21, 1, 3)`,
	`INSERT INTO station_log (era, id, kind, body) VALUES
		(1, 1, 'start', '{"mark":"m1","at":"2026-12-10T06:00:00.000000000Z"}'),
		(1, 2, 'reading', '{"process":1,"point":11,"style":1,"value":20,"delta":1,"at":"2026-12-10T06:01:00.000000000Z"}'),
		(1, 3, 'reading', '{"process":1,"point":11,"style":1,"value":21,"delta":1,"at":"2026-12-10T06:02:00.000000000Z"}'),
		(1, 4, 'stop', '{"seat":7}')`,
}

// v83History is what v71 left the same line: four readings from before the
// log, the stream of them sent down to row 7, and point 12, which has not
// counted since, still naming the newest of its own.
var v83History = []string{
	`INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_counted_era, last_counted_id)
		VALUES (12, 1, 'SYN-PLC', 'B', 5, -1, 8)`,
	`INSERT INTO station_log (era, id, kind, body) VALUES
		(-1, 5, 'reading', '{"process":1,"point":11,"style":1,"value":17,"delta":1,"at":"2026-12-09T06:00:00.000000000Z"}'),
		(-1, 6, 'reading', '{"process":1,"point":11,"style":1,"value":18,"delta":1,"at":"2026-12-09T06:01:00.000000000Z"}'),
		(-1, 7, 'reading', '{"process":1,"point":11,"style":1,"value":19,"delta":1,"at":"2026-12-09T06:02:00.000000000Z"}'),
		(-1, 8, 'reading', '{"process":1,"point":12,"style":1,"value":5,"delta":1,"at":"2026-12-09T06:03:00.000000000Z"}')`,
	`INSERT INTO station_log_history_sent (id, through) VALUES (1, 7)`,
}

// v83Log is the log's rows and each point's newest counted reading, as text.
func v83Log(t *testing.T, path string) (rows, points []string) {
	t.Helper()
	db := rawDB(t, path)
	return queryLines(t, db, `SELECT era || '/' || id || ' ' || kind || ' ' || body FROM station_log ORDER BY era, id`),
		queryLines(t, db, `SELECT id || ' ' || COALESCE(last_counted_era || '/' || last_counted_id, 'none') || ' ' || last_count
			FROM reporting_points ORDER BY id`)
}

// v83Streams is how many tables of the readings history's stream the file has.
func v83Streams(t *testing.T, path string) int64 {
	t.Helper()
	return v73Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'station_log_history_sent'`)
}

// v83IsBornShape fails unless the file has a born database's shape, taken down
// to v83.
func v83IsBornShape(t *testing.T, path, when string) {
	t.Helper()
	if missing, differs := schema.Compare(v73Shape(t, bornAt(t, 83)), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("%s is not a born database's shape: missing %q, differs %q", when, missing, differs)
	}
}

// TestV83_TheReadingsHistoryGoesWithItsStream pins v83 on a v0.24.2 file whose
// readings history is part sent: this build's start leaves no row of it and no
// table of its stream, every live row as it was, and no point naming a reading
// that went. The next start changes nothing.
func TestV83_TheReadingsHistoryGoesWithItsStream(t *testing.T) {
	t.Parallel()
	path := v83File(t, append(slices.Clone(v83LiveLog), v83History...)...)
	before, _ := v83Log(t, path)
	live := before[4:] // the history's four sort first

	for _, start := range []string{"the upgrade", "the next start"} {
		db, err := openAt(path, 83)
		testutil.MustNoErr(t, err, start)
		db.Close()
		rows, points := v83Log(t, path)
		if !slices.Equal(rows, live) {
			t.Errorf("%s left the log\n%q\nwant the live rows alone, as they were:\n%q", start, rows, live)
		}
		if want := []string{"11 1/3 21", "12 none 5"}; !slices.Equal(points, want) {
			t.Errorf("%s left the points' newest counted readings %q, want %q", start, points, want)
		}
		if v83Streams(t, path) != 0 {
			t.Errorf("%s left station_log_history_sent", start)
		}
		v83IsBornShape(t, path, start)
	}
}

// TestV83_AStationBornOnTheLogKeepsItsRows: a station with no readings
// history (it never had counter_snapshots, or its history has aged out) keeps
// every row and every point's newest counted reading; only the stream's empty
// table goes.
func TestV83_AStationBornOnTheLogKeepsItsRows(t *testing.T) {
	t.Parallel()
	path := v83File(t, v83LiveLog...)
	rows, points := v83Log(t, path)
	db, err := openAt(path, 83)
	testutil.MustNoErr(t, err, "this build's start")
	db.Close()
	gotRows, gotPoints := v83Log(t, path)
	if !slices.Equal(gotRows, rows) || !slices.Equal(gotPoints, points) {
		t.Errorf("the log and the points after the start:\n%q %q\nwant them as they were:\n%q %q", gotRows, gotPoints, rows, points)
	}
	if v83Streams(t, path) != 0 {
		t.Error("the start left station_log_history_sent")
	}
}

// TestV83_TheDownStepLeavesWhatTheReleaseBeforeReads: `migrate down 83` puts
// v82's shape back, the stream's table empty, which the release before reads
// as no history to send, and the unread columns at their defaults, and changes
// no other value. This build's start on that reaches a born database's shape
// again.
func TestV83_TheDownStepLeavesWhatTheReleaseBeforeReads(t *testing.T) {
	t.Parallel()
	path := v83File(t, slices.Concat(v83LiveLog, v83History, v83WithUnread)...)
	before, err := openAt(path, 82)
	testutil.MustNoErr(t, err, "v82 on the file")
	before.Close()
	was := v73Shape(t, path)
	db, err := openAt(path, 83)
	testutil.MustNoErr(t, err, "v83 on that")
	db.Close()
	rows, points := v83Log(t, path)
	unread := v83UnreadRows(t, path)

	testutil.MustNoErr(t, MigrateDown(path, 83), "migrate down 83")
	if missing, differs := schema.Compare(was, v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down 83 does not put v82's shape back: missing %q, differs %q", missing, differs)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM station_log_history_sent`); n != 0 {
		t.Errorf("down 83 put back %d rows of the stream, want none", n)
	}
	if gotRows, gotPoints := v83Log(t, path); !slices.Equal(gotRows, rows) || !slices.Equal(gotPoints, points) {
		t.Errorf("down 83 changed the log or the points:\n%q %q\nwant\n%q %q", gotRows, gotPoints, rows, points)
	}
	if got := v83UnreadRows(t, path); !slices.Equal(got, unread) {
		t.Errorf("down 83 left the rows\n%q\nwant them as they were:\n%q", got, unread)
	}
	db, err = openAt(path, 83)
	testutil.MustNoErr(t, err, "this build after down 83")
	db.Close()
	v83IsBornShape(t, path, "down and up again")
}

// TestV83_ARunAfterTheHistoryCameBackDeletesItAgain: v83's Verify fails on a
// file that holds a row below the log's first era or the stream's table (a
// copy of an older file's rows put in it), and the next start clears both.
func TestV83_ARunAfterTheHistoryCameBackDeletesItAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, stmt string }{
		{"a row", `INSERT INTO station_log (era, id, kind, body) VALUES (-1, 5, 'reading', '{}')`},
		{"the table", `CREATE TABLE station_log_history_sent (id INTEGER PRIMARY KEY CHECK (id = 1), through INTEGER NOT NULL)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := v83File(t, v83LiveLog...)
			db, err := openAt(path, 83)
			testutil.MustNoErr(t, err, "this build's start")
			execAll(t, db.DB, c.stmt)
			if v83Verify(db) {
				t.Errorf("v83Verify holds with %s back", c.name)
			}
			db.Close()
			db, err = openAt(path, 83)
			testutil.MustNoErr(t, err, "the next start")
			defer db.Close()
			if !v83Verify(db) {
				t.Errorf("the next start left %s", c.name)
			}
		})
	}
}

// v83WithUnread is a row in each table that loses a column v83 drops, with some
// of the dropped columns written.
var v83WithUnread = []string{
	`INSERT INTO process_groups (id, name, sort_order) VALUES (1, 'SYN-GROUP', 3)`,
	`INSERT INTO scene_geometry_meta (id, revision) VALUES (1, 'r1')`,
	`INSERT INTO sourcing_state (process_id, style_id, status, reason) VALUES ('SYN-LINE', 'SYN-STYLE', 'red', 'none')`,
	`INSERT INTO core_loaders (loader_key, role, name, hold_loaded, dwell_minutes) VALUES ('loader:1', 'loader', 'SYN-LOADER', 1, 7)`,
	`INSERT INTO style_node_claims_quarantine (id, style_id, core_node_name, release_node, inbound_source_node, mode, quarantined_at,
		quarantined_reason, quarantined_sync_loader_count, quarantined_sync_loader_keys)
		VALUES (5, 1, 'SYN-NODE', 'SYN-REL', 'SYN-SRC', 'k', '2026-12-01T00:00:00Z', 'why', 1, '["loader:1"]')`,
}

// v83UnreadLeft names the columns v83 drops that the file still has.
func v83UnreadLeft(t *testing.T, path string) []string {
	t.Helper()
	return queryLines(t, rawDB(t, path), `SELECT m.name || '.' || c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND (
			(m.name = 'process_groups' AND c.name = 'sort_order')
			OR (m.name IN ('scene_geometry_meta', 'sourcing_state', 'core_loaders') AND c.name = 'synced_at')
			OR (m.name = 'style_node_claims_quarantine' AND c.name IN ('release_node', 'inbound_source_node',
				'inbound_source_node_group', 'outbound_source_node', 'outbound_source_node_group', 'outbound_source')))
		ORDER BY 1`)
}

// v83UnreadRows is each of v83WithUnread's rows over columns that stay.
func v83UnreadRows(t *testing.T, path string) []string {
	t.Helper()
	db := rawDB(t, path)
	var out []string
	for _, q := range []string{
		`SELECT id || ' ' || name FROM process_groups`,
		`SELECT id || ' ' || revision FROM scene_geometry_meta`,
		`SELECT process_id || ' ' || style_id || ' ' || status || ' ' || missing || ' ' || reason FROM sourcing_state`,
		`SELECT loader_key || ' ' || role || ' ' || name || ' ' || hold_loaded || ' ' || dwell_minutes FROM core_loaders`,
		`SELECT id || ' ' || core_node_name || ' ' || mode || ' ' || quarantined_reason FROM style_node_claims_quarantine`,
	} {
		out = append(out, queryLines(t, db, q)...)
	}
	return out
}

// TestV83_TheUnreadColumnsGoAndEveryRowStays: the ten columns nothing on the
// station reads go from a v0.24.2 file, each row beside them as it was,
// the archive of the loaders' claims among them. The next start changes
// nothing, and a column that came back goes again.
func TestV83_TheUnreadColumnsGoAndEveryRowStays(t *testing.T) {
	t.Parallel()
	path := v83File(t, v83WithUnread...)
	rows := v83UnreadRows(t, path)
	if had := v83UnreadLeft(t, path); len(had) != 10 || len(rows) != len(v83WithUnread) {
		t.Fatalf("the v0.24.2 file has %d of the columns and %d of the rows: the pin has no input", len(had), len(rows))
	}
	for _, start := range []string{"the upgrade", "the next start", "the start after a column came back"} {
		if start == "the start after a column came back" {
			execAll(t, rawDB(t, path), `ALTER TABLE process_groups ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`)
		}
		db, err := openAt(path, 83)
		testutil.MustNoErr(t, err, start)
		db.Close()
		if left := v83UnreadLeft(t, path); len(left) > 0 {
			t.Errorf("%s left %q", start, left)
		}
		if got := v83UnreadRows(t, path); !slices.Equal(got, rows) {
			t.Errorf("%s left the rows\n%q\nwant them as they were:\n%q", start, got, rows)
		}
		v83IsBornShape(t, path, start)
	}
}

// TestV83_EveryOrderStaysWithNoDelivery: each order of a v0.24.2 file keeps
// every value and reads no delivery, a delivered one with its bin among them;
// and the down step takes the column off and leaves every other value.
func TestV83_EveryOrderStaysWithNoDelivery(t *testing.T) {
	t.Parallel()
	path := v83File(t,
		`INSERT INTO orders (id, uuid, order_type, status, bin_id, core_version) VALUES
			(1, 'u-1', 'retrieve', 'in_transit', NULL, 3), (2, 'u-2', 'retrieve', 'delivered', 7, 4)`)
	before, err := openAt(path, 82)
	testutil.MustNoErr(t, err, "v82 on the file")
	before.Close()
	// Every order over v82's columns, by name.
	var each string
	raw := rawDB(t, path)
	testutil.MustNoErr(t, raw.QueryRow(`SELECT group_concat(quote(name) || ' || ''='' || quote(' || name || ')', ' || '' '' || ')
		FROM (SELECT name FROM pragma_table_info('orders') ORDER BY name)`).Scan(&each), "the columns")
	all := `SELECT ` + each + ` FROM orders ORDER BY id`
	was := queryLines(t, raw, all)

	db, err := openAt(path, 83)
	testutil.MustNoErr(t, err, "v83 on that")
	defer db.Close()
	if got := queryLines(t, db.DB, all); !slices.Equal(got, was) {
		t.Errorf("the orders after the upgrade:\n%q\nwant\n%q", got, was)
	}
	for _, id := range []int64{1, 2} {
		o, err := db.GetOrder(id)
		testutil.MustNoErr(t, err, "read the order")
		if o.DeliveredDest != nil {
			t.Errorf("order %d reads a delivery at %q, want none", id, *o.DeliveredDest)
		}
	}
	execAll(t, db.DB, `UPDATE orders SET delivered_dest = 'SYN-SEAT' WHERE id = 2`)
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 83), "migrate down 83")
	if got := queryLines(t, rawDB(t, path), all); !slices.Equal(got, was) {
		t.Errorf("the orders after down 83:\n%q\nwant\n%q", got, was)
	}
}
