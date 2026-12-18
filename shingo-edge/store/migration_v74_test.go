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

// v74Fixture is a v73 file with three seats (ids 1, 2 and 5, the table's
// sequence at 9), each column holding a value of its own, the three v74 drops
// off their defaults.
func v74Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v74.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 73; v-- { // v74 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v73")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v73 file")
	defer raw.Close()
	for _, id := range []int64{1, 2, 5} {
		vals := []string{strconv.FormatInt(id, 10)}
		for i := 1; i < len(v73RuntimeColumns); i++ {
			vals = append(vals, strconv.FormatInt(id*100+int64(i), 10))
		}
		q := `INSERT INTO process_node_runtime_states (` + strings.Join(v73RuntimeColumns, ", ") + `) VALUES (` +
			strings.Join(vals, ", ") + `)`
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	_, err = raw.Exec(`UPDATE sqlite_sequence SET seq = 9 WHERE name = 'process_node_runtime_states'`)
	testutil.MustNoErr(t, err, "the sequence")
	return path
}

// seatsOver is every seat's cols, quoted, one line a seat in id order.
func seatsOver(t *testing.T, q interface {
	Query(string, ...any) (*sql.Rows, error)
}, cols []string) string {
	t.Helper()
	quoted := make([]string, len(cols))
	for i, c := range cols {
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

// v74Kept is the file's seats over the columns v74 keeps.
func v74Kept(t *testing.T, path string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	defer raw.Close()
	return seatsOver(t, raw, v74RuntimeColumns)
}

// TestV74_TheFencesColumnsGoAndEverySeatKeepsItsRow pins v74 on a v73 file:
// process_node_runtime_states loses adj_bin_id, adj_bin_epoch and
// adj_as_of_seq and keeps every row, each kept column's value by name (the
// dropped columns sat between kept ones), and its AUTOINCREMENT sequence; its
// stored text is v74's (no adj_* column, told_seq last); a second run changes
// nothing.
func TestV74_TheFencesColumnsGoAndEverySeatKeepsItsRow(t *testing.T) {
	t.Parallel()
	path := v74Fixture(t)
	before := v74Kept(t, path)
	if strings.Count(before, "\n") != 2 {
		t.Fatalf("the fixture holds seats %q, want three", before)
	}
	db, err := openAt(path, 74)
	testutil.MustNoErr(t, err, "v74 on the v73 file")
	defer db.Close()

	var cols []string
	rows, err := db.Query(`SELECT name FROM pragma_table_info('process_node_runtime_states') ORDER BY cid`)
	testutil.MustNoErr(t, err, "the seat's columns")
	for rows.Next() {
		var c string
		testutil.MustNoErr(t, rows.Scan(&c), "a column")
		cols = append(cols, c)
	}
	rows.Close()
	if got, want := strings.Join(cols, " "), strings.Join(v74RuntimeColumns, " "); got != want {
		t.Errorf("the seat's columns after v74:\n %s\nwant\n %s", got, want)
	}
	var text string
	testutil.MustNoErr(t, db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'process_node_runtime_states'`).Scan(&text), "its text")
	if strings.Contains(text, "adj_") || !strings.HasSuffix(text, "told_seq INTEGER\n)") {
		t.Errorf("the stored text is not v74's:\n%s", text)
	}
	if after := seatsOver(t, db, v74RuntimeColumns); after != before {
		t.Errorf("the seats after v74:\n%s\nwant as before it:\n%s", after, before)
	}

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v74Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if again := seatsOver(t, db, v74RuntimeColumns); again != before {
		t.Errorf("a second run changed the seats:\n%s", again)
	}
	res, err := db.Exec(`INSERT INTO process_node_runtime_states (process_node_id) VALUES (999)`)
	testutil.MustNoErr(t, err, "a new seat")
	if id, err := res.LastInsertId(); err != nil || id != 10 {
		t.Errorf("a new seat took id %d (%v), want 10: the copy must not reset the sequence to max(id)", id, err)
	}
}

// TestV74_TheDownStepPutsTheColumnsBack pins v74's down step: the three
// columns come back at their defaults, every seat keeping the columns v74
// keeps; v73's down step runs on what it left; and this build's start on it
// reaches a born database's shape with the seats intact (over the columns v75
// keeps: the start runs v75 too).
func TestV74_TheDownStepPutsTheColumnsBack(t *testing.T) {
	t.Parallel()
	path := v74Fixture(t)
	db, err := openAt(path, 74)
	testutil.MustNoErr(t, err, "v74 on the v73 file")
	kept := seatsOver(t, db, v75RuntimeColumns)
	db.Close()
	seats := v74Kept(t, path)

	testutil.MustNoErr(t, MigrateDown(path, 74), "migrate down 74")
	if got := v73Count(t, path, `SELECT MAX(version) FROM schema_migrations`); got != 73 {
		t.Errorf("head v%d after down 74, want v73", got)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states')
		WHERE name IN ('adj_bin_id', 'adj_bin_epoch', 'adj_as_of_seq')`); n != 3 {
		t.Errorf("%d of the three columns are back after down 74, want 3", n)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM process_node_runtime_states
		WHERE adj_bin_id IS NOT NULL OR adj_bin_epoch != 0 OR adj_as_of_seq != 0`); n != 0 {
		t.Errorf("%d seats hold a fence after down 74, want none: the columns come back at their defaults", n)
	}
	if got := v74Kept(t, path); got != seats {
		t.Errorf("the seats after down 74:\n%s\nwant\n%s", got, seats)
	}

	testutil.MustNoErr(t, MigrateDown(path, 73), "v73's down step on what down 74 left")
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 73 and 74")
	defer db.Close()
	if got := seatsOver(t, db, v75RuntimeColumns); got != kept {
		t.Errorf("the seats after down and up:\n%s\nwant\n%s", got, kept)
	}
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}

// TestV74_ARunAfterAColumnCameBackDropsItAgain: a file at v74 that a release
// before this one started may hold a fence column again; the next start runs
// v74 again (v74Verify), which drops it and keeps every seat.
func TestV74_ARunAfterAColumnCameBackDropsItAgain(t *testing.T) {
	t.Parallel()
	path := v74Fixture(t)
	db, err := openAt(path, 74)
	testutil.MustNoErr(t, err, "v74 on the v73 file")
	seats := seatsOver(t, db, v74RuntimeColumns)
	_, err = db.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN adj_as_of_seq INTEGER NOT NULL DEFAULT 0`)
	testutil.MustNoErr(t, err, "a column back")
	db.Close()

	db, err = openAt(path, 74)
	testutil.MustNoErr(t, err, "the next start")
	defer db.Close()
	if !v74Verify(db) {
		t.Error("v74's state is not there after the start")
	}
	if got := seatsOver(t, db, v74RuntimeColumns); got != seats {
		t.Errorf("the seats after v74 ran again:\n%s\nwant\n%s", got, seats)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM schema_migrations WHERE version = 74`); n != 1 {
		t.Errorf("v74 is recorded %d times, want once", n)
	}
}
