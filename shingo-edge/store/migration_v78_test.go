package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v78Fixture is a v77 file holding a changeover with one station task.
func v78Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v78.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 77; v-- { // v78 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v77")
	}
	execAll(t, rawDB(t, path),
		`INSERT INTO processes (id, name) VALUES (1, 'SYN-LINE')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'SYN-STYLE')`,
		`INSERT INTO operator_stations (id, process_id, code, name) VALUES (1, 1, 'SYN-OP', 'SYN screen')`,
		`INSERT INTO process_changeovers (id, process_id, to_style_id, state) VALUES (1, 1, 1, 'completed')`,
		`INSERT INTO changeover_station_tasks (process_changeover_id, operator_station_id, state) VALUES (1, 1, 'switched')`)
	return path
}

// v78Objects is every stored statement in the file, by name.
func v78Objects(t *testing.T, path string) []string {
	t.Helper()
	return queryLines(t, rawDB(t, path), `SELECT name || ': ' || sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY name`)
}

// v78Without is objects without the table v78 drops and its index.
func v78Without(objects []string) []string {
	return slices.DeleteFunc(slices.Clone(objects), func(s string) bool {
		return strings.HasPrefix(s, "changeover_station_tasks: ") || strings.HasPrefix(s, "idx_cst_changeover_id: ")
	})
}

// TestV78_TheStationTasksGoAndADownPutsThemBackEmpty pins v78 on a v77 file:
// the table and its index go and every other stored statement stays; its
// down step puts both back as v77 had them, empty; and this build's start
// on that drops them again, reaching a born database's shape.
func TestV78_TheStationTasksGoAndADownPutsThemBackEmpty(t *testing.T) {
	t.Parallel()
	path := v78Fixture(t)
	before := v78Objects(t, path)
	if len(v78Without(before)) != len(before)-2 {
		t.Fatalf("the v77 file does not hold the table and its index: %q", before)
	}

	db, err := openAt(path, 78)
	testutil.MustNoErr(t, err, "v78 on the v77 file")
	db.Close()
	if got := v78Objects(t, path); !slices.Equal(got, v78Without(before)) {
		t.Errorf("the stored statements after v78:\n%q\nwant v77's without the table and its index:\n%q", got, v78Without(before))
	}

	testutil.MustNoErr(t, MigrateDown(path, 78), "migrate down 78")
	if got := v78Objects(t, path); !slices.Equal(got, before) {
		t.Errorf("the stored statements after down 78:\n%q\nwant v77's:\n%q", got, before)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM changeover_station_tasks`); n != 0 {
		t.Errorf("down 78 put back %d rows, want the table empty", n)
	}

	up, err := Open(path)
	testutil.MustNoErr(t, err, "this build after down 78")
	up.Close()
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}

// TestV78_ARunAfterTheTableCameBackDropsItAgain: a release before this one
// that opens the file may make the table again; v78's Verify then fails and
// the next start drops it, rows and all.
func TestV78_ARunAfterTheTableCameBackDropsItAgain(t *testing.T) {
	t.Parallel()
	path := v78Fixture(t)
	db, err := openAt(path, 78)
	testutil.MustNoErr(t, err, "v78 on the v77 file")
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v78Down(tx), "the table made again")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	execAll(t, db.DB, `INSERT INTO changeover_station_tasks (process_changeover_id, operator_station_id) VALUES (1, 1)`)
	if v78Verify(db) {
		t.Fatal("v78Verify holds with the table back")
	}
	db.Close()

	db, err = openAt(path, 78)
	testutil.MustNoErr(t, err, "the next start")
	defer db.Close()
	if !v78Verify(db) || v73Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_cst_changeover_id'`) != 0 {
		t.Error("the next start left the table or its index")
	}
}
