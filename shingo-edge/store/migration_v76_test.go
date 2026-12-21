package store

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v76Fixture is a v75 file holding three orders' notices, each column off its
// default.
func v76Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v76.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 75; v-- { // v76 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v75")
	}
	execAll(t, rawDB(t, path),
		`INSERT INTO bin_returns VALUES ('edge-1', 'SYN-B1', 'SYN-P1', 'returned', 'SYN-SMN-1', '', '2026-01-01T00:00:01Z')`,
		`INSERT INTO bin_returns VALUES ('edge-2', 'SYN-B2', 'SYN-P2', 'held', '', 'on robot SYN-AMR-1', '2026-01-01T00:00:02Z')`,
		`INSERT INTO bin_returns VALUES ('edge-3', '', '', 'returning', 'SYN-SMN-3', '', '2026-01-01T00:00:03Z')`)
	return path
}

// TestRebuildTable_RefusesWhatWouldLoseAValue pins rebuildTable's two
// refusals: a live column the new text does not declare, and foreign_keys on.
// Each fails it whole, the table as it was.
func TestRebuildTable_RefusesWhatWouldLoseAValue(t *testing.T) {
	t.Parallel()
	raw := rawDB(t, filepath.Join(t.TempDir(), "rebuild.db"))
	execAll(t, raw, `CREATE TABLE things (id INTEGER PRIMARY KEY, name TEXT, note TEXT)`,
		`CREATE INDEX idx_things_name ON things(name)`, `INSERT INTO things VALUES (1, 'SYN-A', 'kept')`)
	try := func(fk string) error {
		t.Helper()
		execAll(t, raw, `PRAGMA foreign_keys = `+fk)
		tx, err := raw.Begin()
		testutil.MustNoErr(t, err, "begin")
		defer tx.Rollback() //nolint:errcheck // the refusal is the result
		return rebuildTable(tx, "things", `CREATE TABLE things (id INTEGER PRIMARY KEY, name TEXT)`)
	}
	if err := try("OFF"); err == nil || !strings.Contains(err.Error(), "note") {
		t.Errorf("a rebuild that drops the note column: %v, want a refusal naming it", err)
	}
	if err := try("ON"); err == nil || !strings.Contains(err.Error(), "foreign_keys") {
		t.Errorf("a rebuild with foreign_keys on: %v, want a refusal", err)
	}
	execAll(t, raw, `PRAGMA foreign_keys = OFF`)
	got := queryLines(t, raw, `SELECT name || ' ' || sql FROM sqlite_master WHERE tbl_name = 'things' ORDER BY name`)
	want := []string{"idx_things_name CREATE INDEX idx_things_name ON things(name)",
		"things CREATE TABLE things (id INTEGER PRIMARY KEY, name TEXT, note TEXT)"}
	if !slices.Equal(got, want) || !slices.Equal(queryLines(t, raw, `SELECT * FROM things`), []string{"1 SYN-A kept"}) {
		t.Errorf("a refused rebuild left %q, want the table as it was", got)
	}
}

// v76Notices is every notice in the file, one line each, by order and bin.
func v76Notices(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return queryLines(t, db, `SELECT quote(order_uuid), quote(bin_label), quote(payload_code), quote(state),
		quote(destination), quote(reason), quote(updated_at) FROM bin_returns ORDER BY order_uuid, bin_label`)
}

// v76Key is bin_returns' key columns in key order.
func v76Key(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return queryLines(t, db, `SELECT name FROM pragma_table_info('bin_returns') WHERE pk > 0 ORDER BY pk`)
}

// TestV76_EveryNoticeStaysAndAnOrderHoldsOnePerBin pins v76 on a v75 file:
// bin_returns is keyed by (order_uuid, bin_label), every notice is kept with
// every value, its stored text is v76's, an order then takes a second bin's
// notice beside its first, and a second run changes nothing.
func TestV76_EveryNoticeStaysAndAnOrderHoldsOnePerBin(t *testing.T) {
	t.Parallel()
	path := v76Fixture(t)
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	before := v76Notices(t, raw)
	raw.Close()
	if len(before) != 3 {
		t.Fatalf("the fixture holds %q, want three notices", before)
	}

	db, err := openAt(path, 76)
	testutil.MustNoErr(t, err, "v76 on the v75 file")
	defer db.Close()
	if got := v76Key(t, db.DB); !slices.Equal(got, []string{"order_uuid", "bin_label"}) {
		t.Errorf("bin_returns' key after v76 = %q, want order_uuid, bin_label", got)
	}
	if got := v76Notices(t, db.DB); !slices.Equal(got, before) {
		t.Errorf("the notices after v76:\n%q\nwant as before it:\n%q", got, before)
	}
	var text string
	testutil.MustNoErr(t, db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'bin_returns'`).Scan(&text), "its text")
	if text != v76BinReturnsDDL {
		t.Errorf("the stored text is not v76's:\n%s", text)
	}

	_, err = db.Exec(`INSERT INTO bin_returns VALUES ('edge-1', 'SYN-B9', '', 'returning', 'SYN-SMN-9', '', '2026-01-01T00:00:09Z')`)
	testutil.MustNoErr(t, err, "a second bin's notice for edge-1")
	_, err = db.Exec(`INSERT INTO bin_returns VALUES ('edge-1', 'SYN-B9', '', 'returned', 'SYN-SMN-9', '', '2026-01-01T00:00:10Z')`)
	if err == nil {
		t.Error("a second notice for the same order and bin was taken as a row of its own")
	}
	after := v76Notices(t, db.DB)

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v76Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if again := v76Notices(t, db.DB); !slices.Equal(again, after) {
		t.Errorf("a second run changed the notices:\n%q\nwant\n%q", again, after)
	}
}

// TestV76_TheDownStepKeepsEachOrdersLatest pins v76's down step: an order with
// two bins' notices keeps the one updated last, the key is the order alone
// again, every other notice stays, and this build's start on it reaches a
// born database's shape with the notices it kept.
func TestV76_TheDownStepKeepsEachOrdersLatest(t *testing.T) {
	t.Parallel()
	path := v76Fixture(t)
	db, err := openAt(path, 76)
	testutil.MustNoErr(t, err, "v76 on the v75 file")
	for _, stmt := range []string{
		`INSERT INTO bin_returns VALUES ('edge-1', 'SYN-B0', '', 'held', '', 'set down at SYN-STG', '2026-01-01T00:00:05Z')`,
		`INSERT INTO bin_returns VALUES ('edge-2', 'SYN-B8', '', 'returning', 'SYN-SMN-8', '', '2026-01-01T00:00:00Z')`,
	} {
		_, err := db.Exec(stmt)
		testutil.MustNoErr(t, err, stmt)
	}
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 76), "migrate down 76")
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	if got := v76Key(t, raw); !slices.Equal(got, []string{"order_uuid"}) {
		t.Errorf("bin_returns' key after down 76 = %q, want order_uuid", got)
	}
	want := []string{
		`'edge-1' 'SYN-B0' '' 'held' '' 'set down at SYN-STG' '2026-01-01T00:00:05Z'`,
		`'edge-2' 'SYN-B2' 'SYN-P2' 'held' '' 'on robot SYN-AMR-1' '2026-01-01T00:00:02Z'`,
		`'edge-3' '' '' 'returning' 'SYN-SMN-3' '' '2026-01-01T00:00:03Z'`,
	}
	if got := v76Notices(t, raw); !slices.Equal(got, want) {
		t.Errorf("the notices after down 76:\n%q\nwant each order's latest:\n%q", got, want)
	}
	raw.Close()

	up, err := Open(path)
	testutil.MustNoErr(t, err, "this build after down 76")
	defer up.Close()
	if got := v76Notices(t, up.DB); !slices.Equal(got, want) {
		t.Errorf("the notices after down and up:\n%q\nwant\n%q", got, want)
	}
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}
