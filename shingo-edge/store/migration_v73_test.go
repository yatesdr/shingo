package store

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v73V72Objects is what the generated baseline at v72 held of the objects v73
// drops or rebuilds, comments taken out: the shape its down step must put
// back.
const v73V72Objects = `CREATE TABLE counter_snapshots (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    reporting_point_id INTEGER NOT NULL REFERENCES reporting_points(id) ON DELETE CASCADE,
    count_value        INTEGER NOT NULL,
    delta              INTEGER NOT NULL DEFAULT 0,
    anomaly            TEXT,
    operator_confirmed INTEGER NOT NULL DEFAULT 0,
    recorded_at        TEXT NOT NULL DEFAULT (datetime('now')),
    recorded_ms        INTEGER,
    process_id         INTEGER,
    style_id           INTEGER,
    catid              TEXT NOT NULL DEFAULT ''
);

CREATE TABLE production_tick_cursor (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    last_id    INTEGER NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX idx_counter_snapshots_anomaly ON counter_snapshots(anomaly, operator_confirmed)
    WHERE anomaly IS NOT NULL AND operator_confirmed = 0;

CREATE TABLE process_node_runtime_states (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    process_node_id    INTEGER NOT NULL UNIQUE REFERENCES process_nodes(id) ON DELETE CASCADE,
    active_claim_id    INTEGER REFERENCES style_node_claims(id) ON DELETE SET NULL,
    active_bin_id      INTEGER,
    active_bin_epoch   INTEGER NOT NULL DEFAULT 0,
    last_bin_id        INTEGER,
    last_bin_epoch     INTEGER NOT NULL DEFAULT 0,
    released_bin_id    INTEGER,
    released_count     INTEGER NOT NULL DEFAULT 0,
    released_at        TEXT,
    adj_bin_id         INTEGER,
    adj_bin_epoch      INTEGER NOT NULL DEFAULT 0,
    adj_as_of_seq      INTEGER NOT NULL DEFAULT 0,
    lineside_payload_code TEXT NOT NULL DEFAULT '',
    lineside_payload_known INTEGER NOT NULL DEFAULT 0,
    lineside_source TEXT NOT NULL DEFAULT '',
    lineside_at TEXT NOT NULL DEFAULT '',
    remaining_uop_cached INTEGER NOT NULL DEFAULT 0,
    pending_uop_delta  INTEGER NOT NULL DEFAULT 0,
    active_order_id    INTEGER REFERENCES orders(id) ON DELETE SET NULL,
    staged_order_id    INTEGER REFERENCES orders(id) ON DELETE SET NULL,
    active_pull        INTEGER NOT NULL DEFAULT 1,
    updated_at         TEXT NOT NULL DEFAULT (datetime('now')),
    keep_staged_resumed_at TEXT NOT NULL DEFAULT '',
    pending_uop_payload TEXT NOT NULL DEFAULT '',
    released_empty INTEGER NOT NULL DEFAULT 0,
    placed_seq INTEGER,
    hold_stopped INTEGER NOT NULL DEFAULT 0,
    reorder_hold TEXT NOT NULL DEFAULT '',
    reorder_hold_at TEXT NOT NULL DEFAULT '',
    reorder_hold_note TEXT NOT NULL DEFAULT '',
    reorder_go_at TEXT NOT NULL DEFAULT ''
, told_seq INTEGER);

CREATE TABLE catid_holds (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    process_id      INTEGER NOT NULL,
    catid           TEXT    NOT NULL,
    process_node_id INTEGER NOT NULL DEFAULT 0,
    payload_code    TEXT    NOT NULL DEFAULT '',
    reason          TEXT    NOT NULL,
    qty             INTEGER NOT NULL,
    strokes         INTEGER NOT NULL,
    first_tick_at   TEXT    NOT NULL,
    last_tick_at    TEXT    NOT NULL,
    resolved_at     TEXT,
    resolution      TEXT    NOT NULL DEFAULT '',
    resolved_by     TEXT    NOT NULL DEFAULT ''
, last_bin_id INTEGER NOT NULL DEFAULT 0, last_declared INTEGER NOT NULL DEFAULT 0, last_left_at TEXT NOT NULL DEFAULT '');

CREATE UNIQUE INDEX idx_catid_holds_open
    ON catid_holds(process_id, catid, process_node_id, payload_code, last_bin_id, last_left_at) WHERE resolved_at IS NULL;`

// v73Fixture is a v72 file with three seats (ids 1, 2 and 5, the table's
// sequence at 9: rows 3, 4 and above were deleted), each column v73 keeps
// holding a value of its own and each it drops one off its default; and a row
// in each table v73 drops.
func v73Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v73.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 72; v-- { // v73 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v72")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v72 file")
	defer raw.Close()
	for _, id := range []int64{1, 2, 5} {
		cols := append(append([]string(nil), v73RuntimeColumns...),
			"released_bin_id", "released_count", "released_at", "released_empty")
		vals := []string{strconv.FormatInt(id, 10)}
		for i := 1; i < len(v73RuntimeColumns); i++ {
			vals = append(vals, strconv.FormatInt(id*100+int64(i), 10))
		}
		vals = append(vals, "41", "7", "'2026-01-01 00:00:00'", "1")
		q := `INSERT INTO process_node_runtime_states (` + strings.Join(cols, ", ") + `) VALUES (` + strings.Join(vals, ", ") + `)`
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	for _, q := range []string{
		`UPDATE sqlite_sequence SET seq = 9 WHERE name = 'process_node_runtime_states'`,
		`INSERT INTO counter_snapshots (reporting_point_id, count_value, delta, recorded_ms) VALUES (11, 5, 1, 1700000000000)`,
		`INSERT INTO production_tick_cursor (id, last_id) VALUES (1, 1)`,
		`INSERT INTO catid_holds (process_id, catid, process_node_id, payload_code, reason, qty, strokes,
			first_tick_at, last_tick_at, resolved_at, resolution, resolved_by) VALUES
			(1, '1001', 5, 'PART-A', 'no_bin', 3, 3, 't', 't', '2026-01-01', 'dropped', 'edge:upgrade')`,
	} {
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	return path
}

// v73Seats is every seat's kept columns, quoted, one line a seat in id order.
func v73Seats(t *testing.T, q interface {
	Query(string, ...any) (*sql.Rows, error)
}) string {
	t.Helper()
	quoted := make([]string, len(v73RuntimeColumns))
	for i, c := range v73RuntimeColumns {
		quoted[i] = "quote(" + c + ")"
	}
	rows, err := q.Query(`SELECT ` + strings.Join(quoted, " || ',' || ") + ` FROM process_node_runtime_states ORDER BY id`)
	testutil.MustNoErr(t, err, "the seats")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "a seat")
		out = append(out, s)
	}
	testutil.MustNoErr(t, rows.Err(), "the seats")
	return strings.Join(out, "\n")
}

// v73Count is one integer the file at path answers.
func v73Count(t *testing.T, path, q string) int64 {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	defer raw.Close()
	var n sql.NullInt64
	testutil.MustNoErr(t, raw.QueryRow(q).Scan(&n), q)
	return n.Int64
}

// v73Shape is the shape of the file at path, read off its stored CREATE
// statements, cut to the objects of tables (all when tables is empty).
func v73Shape(t *testing.T, path string, tables ...string) schema.Shape {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	defer raw.Close()
	rows, err := raw.Query(`SELECT sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' AND sql IS NOT NULL`)
	testutil.MustNoErr(t, err, "read sqlite_master")
	defer rows.Close()
	var stmts []string
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "a statement")
		stmts = append(stmts, s+";")
	}
	testutil.MustNoErr(t, rows.Err(), "read sqlite_master")
	return v73Cut(schema.ParseShape(strings.Join(stmts, "\n")), tables...)
}

// v73Cut keeps the objects of tables: each table, its columns and
// constraints, and the indexes on it.
func v73Cut(s schema.Shape, tables ...string) schema.Shape {
	if len(tables) == 0 {
		return s
	}
	out := schema.Shape{}
	for key, def := range s {
		kind, name, _ := strings.Cut(key, " ")
		owner, _, _ := strings.Cut(name, ".")
		if kind == "index" {
			words := strings.Fields(def)
			for i, w := range words {
				if w == "on" && i+1 < len(words) {
					owner = words[i+1]
					break
				}
			}
		}
		for _, table := range tables {
			if owner == table {
				out[key] = def
			}
		}
	}
	return out
}

var v73Changed = []string{"counter_snapshots", "production_tick_cursor", "catid_holds", "process_node_runtime_states"}

// TestV73_TheOldStreamsTablesGoAndEverySeatKeepsItsRow pins v73 on a v72
// file: counter_snapshots, production_tick_cursor and catid_holds go with
// their indexes; process_node_runtime_states loses released_bin_id,
// released_count, released_at and released_empty, and keeps every row, each
// kept column's value by name (the dropped columns sat between kept ones), and
// its AUTOINCREMENT sequence, so a deleted row's id is not handed out again;
// its stored text is this build's (no released_* column, told_seq inside the
// parentheses); a second run changes nothing.
func TestV73_TheOldStreamsTablesGoAndEverySeatKeepsItsRow(t *testing.T) {
	t.Parallel()
	path := v73Fixture(t)
	before := func() string {
		raw, err := sql.Open("sqlite", path)
		testutil.MustNoErr(t, err, "open the v72 file")
		defer raw.Close()
		return v73Seats(t, raw)
	}()
	if strings.Count(before, "\n") != 2 {
		t.Fatalf("the fixture holds seats %q, want three", before)
	}
	db, err := openAt(path, 73)
	testutil.MustNoErr(t, err, "v73 on the v72 file")
	defer db.Close()

	for _, d := range v73Tables {
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN (?, ?)`, d.table, d.index).Scan(&n), d.table)
		if n != 0 {
			t.Errorf("%s or its index is still there after v73", d.table)
		}
	}
	var cols []string
	rows, err := db.Query(`SELECT name FROM pragma_table_info('process_node_runtime_states') ORDER BY cid`)
	testutil.MustNoErr(t, err, "the seat's columns")
	for rows.Next() {
		var c string
		testutil.MustNoErr(t, rows.Scan(&c), "a column")
		cols = append(cols, c)
	}
	rows.Close()
	if got, want := strings.Join(cols, " "), strings.Join(v73RuntimeColumns, " "); got != want {
		t.Errorf("the seat's columns after v73:\n %s\nwant\n %s", got, want)
	}
	var text string
	testutil.MustNoErr(t, db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'process_node_runtime_states'`).Scan(&text), "its text")
	if strings.Contains(text, "released_") || !strings.HasSuffix(text, "told_seq INTEGER\n)") {
		t.Errorf("the stored text is not this build's:\n%s", text)
	}
	if after := v73Seats(t, db); after != before {
		t.Errorf("the seats after v73:\n%s\nwant as before it:\n%s", after, before)
	}

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v73Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if again := v73Seats(t, db); again != before {
		t.Errorf("a second run changed the seats:\n%s", again)
	}
	var seq int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = 'process_node_runtime_states'`).Scan(&seq), "its sequence")
	res, err := db.Exec(`INSERT INTO process_node_runtime_states (process_node_id) VALUES (999)`)
	testutil.MustNoErr(t, err, "a new seat")
	id, err := res.LastInsertId()
	testutil.MustNoErr(t, err, "its id")
	if seq != 9 || id != 10 {
		t.Errorf("the sequence is %d and a new seat took id %d, want 9 and 10: the copy must not reset it to max(id)", seq, id)
	}
}

// TestV73_TheDownStepPutsTheShapeBack pins v73's down step: the three tables
// and their indexes, and the four columns, come back in the shape the v72
// baseline held them (v73V72Objects), empty and at their defaults, every seat
// keeping its kept columns; v72's down step runs on what it left; and this
// build's start on it reaches a born database's shape with the seats intact
// (over the columns v75 keeps: the start runs v74 and v75 too).
func TestV73_TheDownStepPutsTheShapeBack(t *testing.T) {
	t.Parallel()
	path := v73Fixture(t)
	db, err := openAt(path, 73)
	testutil.MustNoErr(t, err, "v73 on the v72 file")
	seats, kept := v73Seats(t, db), seatsOver(t, db, v75RuntimeColumns)
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 73), "migrate down 73")
	if got := v73Count(t, path, `SELECT MAX(version) FROM schema_migrations`); got != 72 {
		t.Errorf("head v%d after down 73, want v72", got)
	}
	want := v73Cut(schema.ParseShape(v73V72Objects), v73Changed...)
	if missing, differs := schema.Compare(want, v73Shape(t, path, v73Changed...)); len(missing)+len(differs) > 0 {
		t.Errorf("down 73 is not v72's shape: missing %q, differs %q", missing, differs)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM counter_snapshots`,
		`SELECT COUNT(*) FROM production_tick_cursor`,
		`SELECT COUNT(*) FROM catid_holds`,
		`SELECT COUNT(*) FROM process_node_runtime_states WHERE released_bin_id IS NOT NULL OR released_count != 0
			OR released_at IS NOT NULL OR released_empty != 0`,
	} {
		if n := v73Count(t, path, q); n != 0 {
			t.Errorf("%s = %d after down 73, want 0", q, n)
		}
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v72 file")
	if got := v73Seats(t, raw); got != seats {
		t.Errorf("the seats after down 73:\n%s\nwant\n%s", got, seats)
	}
	raw.Close()

	testutil.MustNoErr(t, MigrateDown(path, 72), "v72's down step on what down 73 left")
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 72 and 73")
	defer db.Close()
	// This build's start runs v74 and v75 too, which drop the fence's columns
	// and the hold's.
	if got := seatsOver(t, db, v75RuntimeColumns); got != kept {
		t.Errorf("the seats after down and up:\n%s\nwant\n%s", got, kept)
	}
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}

// TestV73_ARunAfterTheTablesCameBackDropsThemAgain: a file at v73 that a
// release before this one started may hold the old stream's tables or seat
// columns again; the chain's next run to v73 runs v73 again (v73Verify), which
// drops them and keeps every seat. A seat column this build does not know
// fails that run whole, naming the column, and changes nothing.
func TestV73_ARunAfterTheTablesCameBackDropsThemAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		unknown bool
	}{{"the tables and a column back", false}, {"a column this build does not know", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := v73Fixture(t)
			db, err := openAt(path, 73)
			testutil.MustNoErr(t, err, "v73 on the v72 file")
			seats := v73Seats(t, db)
			stmts := []string{
				`CREATE TABLE catid_holds (id INTEGER PRIMARY KEY AUTOINCREMENT, process_id INTEGER NOT NULL)`,
				`ALTER TABLE process_node_runtime_states ADD COLUMN released_count INTEGER NOT NULL DEFAULT 0`,
			}
			if c.unknown {
				stmts = append(stmts, `ALTER TABLE process_node_runtime_states ADD COLUMN zz_later INTEGER`)
			}
			for _, q := range stmts {
				_, err := db.Exec(q)
				testutil.MustNoErr(t, err, q)
			}
			db.Close()

			db, err = openAt(path, 73)
			if c.unknown {
				if err == nil || !strings.Contains(err.Error(), "zz_later") {
					t.Fatalf("a start on a seat column this build does not know = %v, want a failure naming it", err)
				}
				if n := v73Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'catid_holds'`) +
					v73Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states')
						WHERE name IN ('released_count', 'zz_later')`); n != 3 {
					t.Errorf("the failed run changed the file: %d of catid_holds and the two columns left, want 3", n)
				}
				return
			}
			testutil.MustNoErr(t, err, "v73's next start")
			defer db.Close()
			if !v73Verify(db) {
				t.Error("v73's state is not there after the start")
			}
			if got := v73Seats(t, db); got != seats {
				t.Errorf("the seats after v73 ran again:\n%s\nwant\n%s", got, seats)
			}
			if n := v73Count(t, path, `SELECT COUNT(*) FROM schema_migrations WHERE version = 73`); n != 1 {
				t.Errorf("v73 is recorded %d times, want once", n)
			}
		})
	}
}
