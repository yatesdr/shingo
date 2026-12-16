package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"shingo/protocol/migrate"
	"shingo/protocol/testutil"
)

// The versioned runner on the Edge (protocol/migrate, above RetiredChain).
// What a start does with the files it is handed is boot_schema_pins_test.go's.

// openAt runs this build's migrations up to version on the file at path, and
// none above it, as Open's runner does: a test of migration N reads the state
// N leaves, which a later one may drop (v73 drops the old stream's tables).
func openAt(path string, version int) (*DB, error) {
	db, err := connectStore(path, connectSQLite)
	if err != nil {
		return nil, err
	}
	var ms []migrate.Migration
	for _, m := range edgeMigrations() {
		if m.Version <= version {
			ms = append(ms, m)
		}
	}
	if err := db.runVersioned(ms); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate to v%d: %w", version, err)
	}
	return db, nil
}

// Apply-once: a version above the retired chain runs exactly once across two
// runVersioned invocations — the runner's exists-check is the gate, not the
// body's own idempotency (the body below would happily run again).
func TestRunVersionedAppliesExactlyOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "once.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "migrate")
	defer db.Close()

	// The synthetic migration takes the next free version, so it is new to
	// this DB whatever the real list holds.
	calls := 0
	next := latestVersion() + 1
	list := []migrate.Migration{{
		Version: next,
		Name:    "test_marker",
		Fn: func(tx *sql.Tx) error {
			calls++
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS versioned_marker (id INTEGER PRIMARY KEY)`)
			return err
		},
	}}

	testutil.MustNoErr(t, db.runVersioned(list), "first runVersioned")
	if calls != 1 {
		t.Fatalf("body ran %d times on first call, want 1", calls)
	}

	// Second call: exists-check must skip. A re-run here would mean the gate
	// was the body's idempotency, not the runner's.
	testutil.MustNoErr(t, db.runVersioned(list), "second runVersioned")
	if calls != 1 {
		t.Fatalf("body ran %d times across two calls, want 1 — the runner's exists-check is the gate", calls)
	}

	// Earlier rows intact: the synthetic version applied without disturbing
	// the baseline or the real list.
	want := RetiredChain + len(edgeMigrations()) + 1
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil || rows != want {
		t.Fatalf("schema_migrations rows = (%d, %v), want %d (baseline + the list + the synthetic one)", rows, err, want)
	}
}

// lastWithoutDown is the one Edge migration with no down step: v60 deleted
// columns and tables, and a delete has no undo.
const lastWithoutDown = 60

// TestEdgeMigrations_Shape pins the list by structure, not by numbers:
// versions strictly increasing, the first above the retired chain (the
// baseline records 1..RetiredChain), LatestVersion is the last entry, and
// every entry above lastWithoutDown has its down step, as every one of Core's
// does (TestMigrationList_Shape): a start refuses a database newer than its
// build, so `shingoedge migrate down N` is the way back to the release before.
// And, as Core's, the versions run on from the retired chain with no gap: the
// rollback install-edge.sh prints runs one `migrate down` per version between
// the one a deploy found and the one it reached (deploy/rollback-slot.sh).
func TestEdgeMigrations_Shape(t *testing.T) {
	ms := edgeMigrations()
	if err := migrate.CheckOrder(ms); err != nil {
		t.Error(err)
	}
	for i, m := range ms {
		if want := RetiredChain + 1 + i; m.Version != want {
			t.Errorf("Edge migration %d of the list is v%d, want v%d: the versions above the retired chain run on "+
				"with no gap, since the rollback install-edge.sh prints runs one `migrate down` per version. Number it v%d.",
				i+1, m.Version, want, want)
		}
		if m.Version > lastWithoutDown && m.Down == nil {
			t.Errorf("Edge migration v%d (%s) has no down step: give its entry Down, the step that puts the shape "+
				"before it back, so `shingoedge migrate down %d` and the rollback install-edge.sh prints can undo it",
				m.Version, m.Name, m.Version)
		}
	}
	if len(ms) == 0 {
		return
	}
	if ms[0].Version <= RetiredChain {
		t.Errorf("first Edge migration is v%d, want above the retired chain v%d", ms[0].Version, RetiredChain)
	}
	if got, last := migrate.LatestVersion(ms), ms[len(ms)-1].Version; got != last {
		t.Errorf("LatestVersion = %d, want the last entry's %d", got, last)
	}
}

// TestRunVersioned_AFailedReRunKeepsTheVersionRecorded pins the runner's
// self-heal on SQLite: a version recorded as applied whose post-condition then
// fails is re-run, and a re-run that fails leaves the version recorded, since
// the stale row is deleted inside the re-run's transaction (migrate.Run). Core
// runs the same runner on Postgres
// (TestMigrate_AFailedReRunKeepsTheVersionRecorded).
//
// Scar: the stale row was deleted in a statement of its own first, so a failed
// re-run left an applied version unrecorded.
func TestRunVersioned_AFailedReRunKeepsTheVersionRecorded(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "rerun.db"))
	testutil.MustNoErr(t, err, "migrate")
	defer db.Close()

	next := latestVersion() + 1
	healthy := true
	list := []migrate.Migration{{
		Version: next,
		Name:    "test_rerun",
		Fn: func(tx *sql.Tx) error {
			if !healthy {
				return errors.New("the re-run fails")
			}
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS rerun_marker (id INTEGER PRIMARY KEY)`)
			return err
		},
		Verify: func(migrate.Querier) bool { return healthy },
	}}
	recorded := func() bool {
		t.Helper()
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, next).Scan(&n), "read schema_migrations")
		return n == 1
	}

	testutil.MustNoErr(t, db.runVersioned(list), "first runVersioned")
	if !recorded() {
		t.Fatalf("v%d is not recorded after it applied", next)
	}
	healthy = false
	if err := db.runVersioned(list); err == nil {
		t.Fatal("the re-run failed but runVersioned returned no error")
	}
	if !recorded() {
		t.Errorf("v%d is no longer recorded after its re-run failed: the stale row was deleted outside the "+
			"re-run's transaction, so migrate check and migrate down lose a version that was applied", next)
	}
}

// TestDown_TheNewestOnlyAndAFailureChangesNothing pins the shared runner's way
// back on SQLite (migrate.Down, `migrate down N` on both sides): a version the
// list does not carry, or one with no down step, is refused; only the newest
// recorded version comes down; a down step that fails leaves the version
// recorded and its shape as it was; one that succeeds takes the shape and the
// row together. Core runs the same rule on Postgres
// (TestMigrateDown_RunsOnlyTheNewest).
func TestDown_TheNewestOnlyAndAFailureChangesNothing(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "down.db"))
	testutil.MustNoErr(t, err, "migrate")
	defer db.Close()

	head := latestVersion()
	next := head + 1
	fails := true
	marker := migrate.Migration{
		Version: next,
		Name:    "test_down",
		Fn: func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS down_marker (id INTEGER PRIMARY KEY)`)
			return err
		},
		Down: func(tx *sql.Tx) error {
			if _, err := tx.Exec(`DROP TABLE down_marker`); err != nil {
				return err
			}
			if fails {
				return errors.New("the down step fails after its DROP")
			}
			return nil
		},
	}
	list := append(edgeMigrations(), marker)
	testutil.MustNoErr(t, db.runVersioned(list), "runVersioned")
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	state := func() string {
		t.Helper()
		return fmt.Sprintf("v%d recorded %d, down_marker %d", next,
			count(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, next),
			count(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'down_marker'`))
	}
	applied := state()

	noDown := marker
	noDown.Down = nil
	below := migrate.Migration{Version: head, Name: "test_below", Fn: marker.Fn, Down: func(*sql.Tx) error { return nil }}
	for _, c := range []struct {
		name    string
		version int
		list    []migrate.Migration
		want    string
	}{
		{"a version the list does not carry", next + 1, list, "carries no migration"},
		{"a version with no down step", next, []migrate.Migration{noDown}, "has no down step"},
		{"a version below the newest", head, []migrate.Migration{below, marker}, fmt.Sprintf("the newest version recorded is v%d", next)},
		{"a down step that fails", next, list, "the down step fails"},
	} {
		err := migrate.Down(db.DB, migrate.SQLite, c.version, c.list)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: down %d = %v, want a refusal containing %q", c.name, c.version, err, c.want)
		}
		if now := state(); now != applied {
			t.Errorf("%s changed the database: %s, want %s", c.name, now, applied)
		}
	}

	fails = false
	if err := migrate.Down(db.DB, migrate.SQLite, next, list); err != nil {
		t.Fatalf("down %d: %v", next, err)
	}
	if now, want := state(), fmt.Sprintf("v%d recorded 0, down_marker 0", next); now != want {
		t.Errorf("after down %d: %s, want %s", next, now, want)
	}
	if got := db.AppliedSchemaVersion(); got != head {
		t.Errorf("newest recorded after down %d is v%d, want v%d", next, got, head)
	}
}
