package testdb

// seeded.go: templates one step past the migrated one. A Seed names a fixture
// that seeds a whole plant, seconds a test, whose rows are written once a
// process into a template of the process's own and cloned for each test, as
// Open clones the migrated one; only rows are shared, each clone on its own
// handle. A package builds its seeds with BuildSeeded from a serial top-level
// test, which ends before any parallel one passes t.Parallel, so the build is
// paid before the leaves (TestSeeded_ASerialSiblingEndsBeforeAParallelOneGoesOn);
// not from TestMain, whose work is outside the test log. A test asking for a
// seed nobody built builds it. A template lives as long as its server; its name
// carries the pid, and a process given a dead one's pid drops that leftover.

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingocore/config"
	"shingocore/store"
)

// Seed is one seeded template: Write fills a migrated database, and Key names
// what it writes. Two Seeds with one Key are one template, whichever Write runs,
// so a Key must change whenever the rows its Write writes would.
type Seed struct {
	Key   string
	Write func(*store.DB) error
}

// seededTemplate is one Key's template in this process, built once; the build's
// error and time are kept for every later caller.
type seededTemplate struct {
	name    string
	once    sync.Once
	err     error
	builtAt time.Time
	built   atomic.Bool // set after builtAt, so a reader that sees it sees builtAt
}

var (
	// seededMu guards the two maps and nothing else: a build runs with it
	// released. A plain mutex, not a lockcheck one, because a lockcheck rank is
	// declared in internal/lockorder, which product code imports; this lock is
	// a leaf and calls nothing that locks while it is held.
	seededMu    sync.Mutex
	seededAll   = map[string]*seededTemplate{} // Key -> its template
	seededNames = map[string]string{}          // template name -> Key
)

// seededFor is s's template in this process, registered on first sight and not
// yet built. Two keys whose names would collide are an error, not one template.
func seededFor(s Seed) (*seededTemplate, error) {
	seededMu.Lock()
	defer seededMu.Unlock()
	if st := seededAll[s.Key]; st != nil {
		return st, nil
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(s.Key))
	name := fmt.Sprintf("seeded_p%d_%016x", os.Getpid(), h.Sum64())
	if other, taken := seededNames[name]; taken {
		return nil, fmt.Errorf("the seeds %q and %q would share the template name %s", other, s.Key, name)
	}
	st := &seededTemplate{name: name}
	seededAll[s.Key] = st
	seededNames[name] = s.Key
	return st, nil
}

// build builds st from s's Write the first time it is asked, and returns that
// build's error to every caller.
func (st *seededTemplate) build(s Seed) error {
	st.once.Do(func() {
		// Set before the build runs, so a Write that panics or calls Goexit
		// leaves every later caller a reason and not a missing template.
		st.err = fmt.Errorf("the build of %s did not return", st.name)
		st.err = buildSeeded(st.name, s.Write)
		if st.err == nil {
			st.builtAt = time.Now()
			st.built.Store(true)
		}
	})
	return st.err
}

// BuildSeeded builds the template of every seed not built yet, side by side, and
// fails t if any did not build. For a package's serial build test (the file
// comment says why serial).
func BuildSeeded(t testing.TB, seeds ...Seed) {
	t.Helper()
	ensureServer(t, true)
	errs := make([]error, len(seeds))
	var wg sync.WaitGroup
	for i, s := range seeds {
		st, err := seededFor(s)
		if err != nil {
			errs[i] = err
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = st.build(s)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("seeded template for %q: %v", seeds[i].Key, err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// OpenSeeded is OpenWithConfig on a clone of s's template instead of the
// migrated one: a database of t's own holding the rows s.Write wrote, dropped at
// t's end, with the end-of-test sweep. The rows' times are the template's, not
// the clone's, so a test that reads an age against now sees the template's age
// added to it (SeededAge).
func OpenSeeded(t testing.TB, s Seed) (*store.DB, *config.DatabaseConfig) {
	t.Helper()
	ensureServer(t, true)
	return openClone(t, seededName(t, s))
}

// OpenSharedSeeded is OpenSharedWithConfig on a clone of s's template: one
// database for every test that passes key, holding s's rows, dropped when the
// last of them ends.
func OpenSharedSeeded(t testing.TB, key string, s Seed) (*store.DB, *config.DatabaseConfig) {
	t.Helper()
	st, err := seededFor(s)
	if err != nil {
		t.Fatalf("seeded template for %q: %v", s.Key, err)
	}
	return openShared(t, key, st.name, func() { seededName(t, s) })
}

// SeededAge is how long ago s's template was built in this process, and false
// if it is not built.
func SeededAge(s Seed) (time.Duration, bool) {
	seededMu.Lock()
	st := seededAll[s.Key]
	seededMu.Unlock()
	if st == nil || !st.built.Load() {
		return 0, false
	}
	return time.Since(st.builtAt), true
}

// seededName is the name of s's template, built if no one has built it; it fails
// t if the build failed.
func seededName(t testing.TB, s Seed) string {
	t.Helper()
	st, err := seededFor(s)
	if err == nil {
		err = st.build(s)
	}
	if err != nil {
		t.Fatalf("seeded template for %q: %v", s.Key, err)
	}
	return st.name
}

// buildSeeded makes name a template: a clone of the migrated template, written
// by write, then closed to connections, so any number of tests can clone it at
// once (buildTemplate's two flags, for buildTemplate's reason).
func buildSeeded(name string, write func(*store.DB) error) error {
	admin, err := adminConn()
	if err != nil {
		return fmt.Errorf("connect admin: %w", err)
	}
	ctx := context.Background()
	conn, err := admin.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin an admin session: %w", err)
	}
	defer conn.Close()

	if err := dropDatabase(ctx, conn, name); err != nil {
		return fmt.Errorf("clear a leftover %s: %w", name, err)
	}
	createSlot <- struct{}{}
	_, err = conn.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, templateName()))
	<-createSlot
	if err != nil {
		return fmt.Errorf("create %s: %w%s", name, err, ownContainerHint())
	}
	db, err := store.OpenWithoutMigrate(&config.DatabaseConfig{Postgres: config.PostgresConfig{
		Host: containerHost, Port: containerPort, Database: name,
		User: "test", Password: "test", SSLMode: "disable",
	}})
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	err = write(db)
	db.Close()
	if err != nil {
		return fmt.Errorf("write the seed: %w", err)
	}
	if err := terminateBackends(ctx, conn, name); err != nil {
		return err
	}
	for _, flag := range []string{"IS_TEMPLATE = true", "ALLOW_CONNECTIONS = false"} {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s WITH %s", name, flag)); err != nil {
			return fmt.Errorf("set %s on %s: %w", flag, name, err)
		}
	}
	return nil
}
