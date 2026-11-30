//go:build docker

package testdb

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/store"
)

// TestTemplateDB_HasAllSchema checks a clone of the template, re-opened
// through store.Open, against the migration list's head
// (store.LatestMigrationVersion) and the core tables every test leans on. The
// re-open applies any migration the template lacks before the head is read, so
// it does not catch a stale template (templateName says where one could come
// from); it walks the schema_migrations skip path every template-cloning
// process takes.
func TestTemplateDB_HasAllSchema(t *testing.T) {
	db, cfg := OpenWithConfig(t)

	migrated, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "re-open clone through the migrate path")
	defer migrated.Close()

	var maxVersion int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&maxVersion), "query schema_migrations")
	want := store.LatestMigrationVersion()
	if want == 0 {
		t.Fatal("store.LatestMigrationVersion() is 0 after a migrate run — the migration list published no head version")
	}
	if maxVersion != want {
		t.Errorf("template schema_migrations max version = %d, want %d (template build skipped a migration)", maxVersion, want)
	}

	// Core tables every test depends on. Not exhaustive — failure here
	// means the migration that creates this table never ran against the
	// template.
	coreTables := []string{
		"schema_migrations",
		"orders",
		"bins",
		"nodes",
		"payloads",
		"order_bins",
		"bin_uop_ledger",
		"lineside_buckets",
		"inventory_delta_dedup",
	}
	for _, tbl := range coreTables {
		var exists bool
		err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1)`, tbl).Scan(&exists)
		if err != nil {
			t.Fatalf("introspect %s: %v", tbl, err)
		}
		if !exists {
			t.Errorf("template missing table %q", tbl)
		}
	}
}

// TestTemplateDB_CloneIsFast asserts that the fastest of five clones from the
// template takes under a second: a regression is schema bloat in the template
// or lock serialization under concurrency. The minimum, not one sample,
// because load slows some clones and not the fastest, which is the true
// CREATE DATABASE ... TEMPLATE cost; the bound is generous for sustained load.
// The first Open warms the template and is not timed.
func TestTemplateDB_CloneIsFast(t *testing.T) {
	_ = Open(t) // warm the template — first Open pays one-time setup cost.

	const samples = 5
	var best time.Duration
	for i := range samples {
		start := time.Now()
		_ = Open(t)
		d := time.Since(start)
		if i == 0 || d < best {
			best = d
		}
	}

	const threshold = time.Second
	if best > threshold {
		t.Errorf("fastest of %d template clones took %v, threshold is %v — investigate schema bloat or lock serialization", samples, best, threshold)
	} else {
		t.Logf("fastest template clone (%d samples): %v (threshold %v)", samples, best, threshold)
	}
}

// TestTemplateDB_TerminateBackendRate fails if pg_terminate_backend fired on
// more than 5% of the drops so far: a pool, in production code or a test,
// still open when its test ended, so the drop had to end its session. It is a
// serial test, so it sees the drops of the serial tests that ran before it
// (this file sorts last); every parallel test in the package is still paused
// at its t.Parallel, and none of their drops is counted.
func TestTemplateDB_TerminateBackendRate(t *testing.T) {
	// Ensure at least one DB was created so the ratio is meaningful.
	_ = Open(t)

	created := TestDatabasesCreated()
	fired := TerminateBackendFired()
	if created == 0 {
		t.Skip("no test databases created — counters empty")
	}
	ratio := float64(fired) / float64(created)
	const threshold = 0.05
	if ratio > threshold {
		t.Errorf("pg_terminate_backend fired on %d / %d cleanups (%.1f%%), trigger threshold is %.1f%% — likely a connection leak in production code",
			fired, created, ratio*100, threshold*100)
	} else {
		t.Logf("pg_terminate_backend rate: %d / %d (%.2f%%, threshold %.1f%%)", fired, created, ratio*100, threshold*100)
	}
}

// TestTemplateDB_RanItsTests can only pass by running: its Open must clone a
// database. With Docker down, `t.Skipf` lets `go test` exit 0 with every
// docker test skipped and prints nothing per skip, so the exit code cannot
// tell green from nothing ran. The gate's docker step runs this package
// whenever it runs Core, and reads its log for the SHINGO-DOCKER-DOWN line.
//
// MUTATION: delete the Open() call; the count assertion fires.
func TestTemplateDB_RanItsTests(t *testing.T) {
	before := TestDatabasesCreated()
	db := Open(t)
	after := TestDatabasesCreated()
	if after <= before {
		t.Fatalf("TestDatabasesCreated did not advance (%d -> %d) — Open() cloned nothing, which is "+
			"the skip-everything shape: every docker test in this package skipped and the exit "+
			"code was still 0", before, after)
	}
	_ = db
}

// TestAdminConn_OnePoolPerProcess: every CREATE and DROP DATABASE this process
// issues goes through one pool on the server's "postgres" database, not a new
// *sql.DB and a fresh backend each. Cloning and dropping databases must leave
// the same pool, holding at most 8 idle backends (adminIdle).
//
// Scar: adminConn opened a pool per call, and one docker step paid 9,046 admin
// backends, one per create and one per drop, at 28.6 ms of Postgres CPU each.
func TestAdminConn_OnePoolPerProcess(t *testing.T) {
	_ = Open(t)
	a, err := adminConn()
	testutilMustNoErr(t, err)
	b, err := adminConn()
	testutilMustNoErr(t, err)
	if a != b {
		t.Fatal("adminConn returned two pools in one process: each CREATE or DROP opens a backend of its own")
	}
	for i := 0; i < 3; i++ {
		t.Run(fmt.Sprintf("clone %d", i), func(t *testing.T) { _ = Open(t) })
	}
	c, err := adminConn()
	testutilMustNoErr(t, err)
	if c != a {
		t.Fatal("the pool changed across clones and drops")
	}
	if idle := c.Stats().Idle; idle > 8 {
		t.Errorf("the admin pool holds %d idle backends, want at most 8 (adminIdle)", idle)
	}
}

func testutilMustNoErr(t *testing.T, err error) {
	t.Helper()
	testutil.MustNoErr(t, err, "")
}

// TestOpenSeeded_SeedsOncePerKeyAndEachCloneIsItsOwn: a key's Write runs once
// whether BuildSeeded or the first OpenSeeded builds it, its rows are in every
// clone, one clone's write is in no other, a second key writes its own template
// from the migrated one, and OpenSharedSeeded hands every holder of its key one
// database holding the seed's rows. SeededAge knows which templates are built.
func TestOpenSeeded_SeedsOncePerKeyAndEachCloneIsItsOwn(t *testing.T) {
	var mu sync.Mutex
	runs := map[string]int{}
	seed := func(key string) Seed {
		return Seed{Key: "selftest-seeded-" + key, Write: func(db *store.DB) error {
			mu.Lock()
			runs[key]++
			mu.Unlock()
			if _, err := db.Exec(`CREATE TABLE seeded_probe (v text)`); err != nil {
				return err
			}
			_, err := db.Exec(`INSERT INTO seeded_probe VALUES ($1)`, key)
			return err
		}}
	}
	holds := func(db *store.DB, want string) {
		t.Helper()
		var got string
		testutilMustNoErr(t, db.QueryRow(`SELECT string_agg(v, ',' ORDER BY v) FROM seeded_probe`).Scan(&got))
		if got != want {
			t.Errorf("the clone holds %q, want %q", got, want)
		}
	}

	a, b := seed("a"), seed("b")
	if _, ok := SeededAge(a); ok {
		t.Fatal("SeededAge says a template nobody built is built")
	}
	BuildSeeded(t, a)
	if age, ok := SeededAge(a); !ok || age < 0 {
		t.Fatalf("SeededAge after BuildSeeded = %v, %v; want built", age, ok)
	}
	first, _ := OpenSeeded(t, a)
	if _, err := first.Exec(`INSERT INTO seeded_probe VALUES ('z')`); err != nil {
		t.Fatalf("write to the first clone: %v", err)
	}
	second, _ := OpenSeeded(t, a)
	other, _ := OpenSeeded(t, b) // built here, by its first asker
	shared1, _ := OpenSharedSeeded(t, "selftest-seeded-shared", a)
	shared2, _ := OpenSharedSeeded(t, "selftest-seeded-shared", a)

	holds(first, "a,z")
	holds(second, "a")
	holds(other, "b")
	holds(shared1, "a")
	if shared1 != shared2 {
		t.Error("OpenSharedSeeded handed one key two databases")
	}
	if runs["a"] != 1 || runs["b"] != 1 {
		t.Errorf("seeds ran %v, want once a key", runs)
	}
}

// TestSeeded_ASerialSiblingEndsBeforeAParallelOneGoesOn pins the one fact a
// serial build test stands on (seeded.go's file comment): a subtest
// that calls t.Parallel goes on only after its parent's function has returned,
// so a serial sibling declared after it has already ended. Top-level tests are
// the subtests of one root test (testing.runTests, go1.25.6), so a serial
// top-level test ends before any parallel one goes on, likewise.
func TestSeeded_ASerialSiblingEndsBeforeAParallelOneGoesOn(t *testing.T) {
	t.Parallel()
	var serialEnded atomic.Bool
	t.Run("parallel, declared first", func(t *testing.T) {
		t.Parallel()
		if !serialEnded.Load() {
			t.Error("a parallel subtest went on before its serial sibling ended, so a package's " +
				"serial BuildSeeded test no longer builds before its parallel tests start")
		}
	})
	t.Run("serial, declared second", func(t *testing.T) {
		serialEnded.Store(true)
	})
}
