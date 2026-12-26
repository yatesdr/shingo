// Package testdb is Core's docker test harness: one Postgres server per test
// process, a migrated template database built on it once, and a clone of the
// template for each test (Open) or each test file (OpenShared), with the
// fixtures, assertions and mock fleet backends the suites share.
//
// When $SHINGO_TEST_PG names a server, every package of the run shares it and
// one process builds the template under an advisory lock (ensureTemplate);
// scripts/gate.sh's docker and race steps and CI's docker shards start one
// ("The shared Postgres" in gate.sh says why). With it unset, as on a hand-run of
// one package, the process starts and owns a container (reaper.go).
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/go-connections/nat"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/config"
	"shingocore/internal/lockorder"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

const (
	// envSharedPG names a Postgres server, "host:port", that this process
	// uses instead of creating a container. scripts/gate.sh sets it for its
	// docker and race steps. Unset means "create your own container", which is
	// what a hand-run of one package does.
	//
	// The credentials are not configurable: the server carries the test/test
	// the container path creates, which openAdmin and every cfg built here
	// hand to pgx.
	envSharedPG = "SHINGO_TEST_PG"

	// envSharedTemplate overrides the template database name. gate.sh and CI
	// set it to a value unique per run or job, so a server that outlives a run
	// cannot serve a template built by an older tree. See templateName.
	envSharedTemplate = "SHINGO_TEST_PG_TEMPLATE"

	// templateDBName is the default name of the pre-migrated database every
	// test gets cloned from. It must be a valid Postgres identifier.
	templateDBName = "template_test"

	// envRequireDocker, when set (any value), turns "docker is down, skip the
	// integration tests" into a failure. The gate's docker and race steps set
	// it: a run in which every docker test skipped exits 0, and its exit code
	// cannot tell that from green. Unset, as on a hand-run of one package, a
	// developer without Docker gets the skip and a useful unit run.
	// Scar: testdb-docker-down-green-step
	envRequireDocker = "SHINGO_TEST_REQUIRE_DOCKER"
)

// dockerDownReported keeps the down-sentinel to one line per process: every
// docker-tagged test in the package funnels through the same two arms below, and
// a package with a hundred of them should not print a hundred identical lines.
var dockerDownReported atomic.Bool

// dockerDownSentinel is the exact line noteDockerDown prints, a function so the
// pure test reads the string the runtime emits rather than a copy. The prefix
// is a contract: scripts/gate.sh greps `^SHINGO-DOCKER-DOWN` in its docker and
// race logs, and a drifted prefix blinds that check.
// PIN: TestRequireDockerSentinelShape
func dockerDownSentinel(err error) string {
	return fmt.Sprintf("SHINGO-DOCKER-DOWN: skipping integration tests: %v", err)
}

// noteDockerDown prints the sentinel the gate greps for, once per process
// (dockerDownReported). `go test` over packages shows a passing package's output
// only with -v, which the gate runs with. By hand without it, a package whose
// every docker test skipped prints "ok" and no more; set envRequireDocker and the
// first one fails instead.
func noteDockerDown(t testing.TB, err error) {
	if dockerDownReported.CompareAndSwap(false, true) {
		fmt.Fprintln(os.Stderr, dockerDownSentinel(err))
	}
}

// templateName is the migrated template's name: $SHINGO_TEST_PG_TEMPLATE
// sanitized, else templateDBName. No path in use can reuse a stale template:
// an own container starts empty, and gate.sh and CI pass a name unique to the
// run. The gap is a server exported by hand and kept up across branches,
// where the fixed name lets a tree with a new migration clone a template built
// without it, and no test catches that: TestTemplateDB_HasAllSchema re-opens
// its clone through store.Open, which applies what the template lacks. The
// name is not keyed on store.LatestMigrationVersion(): a name per version
// would rebuild every template on every migration bump.
func templateName() string {
	if n := os.Getenv(envSharedTemplate); n != "" {
		return sanitizeIdent(n, templateDBName)
	}
	return templateDBName
}

// ownContainerHint is the note a connect or CREATE DATABASE failure carries on
// the own-container path. There its likely cause is contention, not code: a bare
// `go test -tags docker ./...` gives every package its own Postgres, a dozen
// start at once, and the losers report "failed SASL auth: timeout" or a context
// deadline, which reads like a code failure. It is "" when $SHINGO_TEST_PG is
// set: against a shared server the failure is real.
// Scar: testdb-own-container-contention-hint
func ownContainerHint() string {
	if os.Getenv(envSharedPG) != "" {
		return ""
	}
	return "\n\nNOTE: this process started its own Postgres container because " + envSharedPG +
		" is unset. Running the whole module that way gives EVERY package its own server, and " +
		"under that load connect timeouts are expected and non-deterministic — they are not a " +
		"finding about the code. Use `bash scripts/gate.sh docker`, which points every package at " +
		"one shared server and caps package parallelism. A single package by hand is fine as-is."
}

// sanitizeIdent forces s into something safe to splice, unquoted, into `CREATE
// DATABASE %s`: lower case, letters, digits and underscores, "t_" before a
// leading digit, at most 63 bytes; fallback when s is empty. The name arrives
// from $SHINGO_TEST_PG_TEMPLATE, and it is sanitized rather than refused
// because a renamed template is harmless (it only has to be a stable, unique
// handle) and a name Postgres cannot create fails every test.
// PIN: TestSanitizeIdent_MakesNamesUsableInCreateDatabase
func sanitizeIdent(s, fallback string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32) // Postgres folds unquoted identifiers to lower
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if out == "" {
		return fallback
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "t_" + out
	}
	// Postgres truncates identifiers at 63 bytes; truncating here keeps the
	// name we ask for identical to the one we later look up in pg_database.
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

// The server this process uses, set once by startContainer: its own
// container's or the shared one's address. containerID is "" on the shared
// path; on the container path it lets a test read the reap labels back off the
// container this process created (reaper.go).
var (
	containerOnce sync.Once
	containerHost string
	containerPort int
	containerID   string
	containerErr  error
)

// ContainerID returns the Docker ID of the container this process started, or
// "" before startContainer has run and on the shared-server path, where it
// starts none. TestSharedContainer_CarriesReapLabels reads the labels off it.
func ContainerID() string { return containerID }

// templateOnce gates the migrated template's build in this process
// (setupTemplate); across processes on a shared server, ensureTemplate's
// advisory lock does.
var (
	templateOnce sync.Once
	templateErr  error
)

// The clone and drop counters: testDBsCreated counts the databases cloned
// from a template (Open's, OpenShared's and the seeded ones), and
// terminateFired the drops that hit "database is being accessed by other
// users" and fell back to pg_terminate_backend, a connection-leak sign.
var (
	testDBsCreated int64
	terminateFired int64
)

// TestDatabasesCreated returns the number of databases cloned so far in this
// process.
func TestDatabasesCreated() int64 { return atomic.LoadInt64(&testDBsCreated) }

// TerminateBackendFired returns the number of drops that fell back to
// pg_terminate_backend. TestTemplateDB_TerminateBackendRate fails past 5% of
// TestDatabasesCreated: a pool, in a test or the code under it, still open at
// the drop.
func TerminateBackendFired() int64 { return atomic.LoadInt64(&terminateFired) }

// startContainer sets this process's server, once (containerOnce): the shared
// one $SHINGO_TEST_PG names (useSharedServer), or a postgres:16-alpine
// container of its own after reaping other processes' orphans. A container
// start is tried 3 times, for a run error or a host or mapped port that is not
// ready (port 0); a failure is left in containerErr.
func startContainer() {
	// testcontainers can panic under load, and sync.Once still marks itself
	// done: later callers would then find no error and no host. The panic is
	// kept in containerErr, then re-raised for the test that hit it.
	defer func() {
		if r := recover(); r != nil {
			if containerErr == nil {
				containerErr = fmt.Errorf("startContainer panic: %v", r)
			}
			panic(r)
		}
	}()
	const attempts = 3
	ctx := context.Background()

	// A server was handed to us: no container to create, reap or own, so
	// containerID stays empty and nothing here can terminate the shared one.
	if addr := os.Getenv(envSharedPG); addr != "" {
		containerErr = useSharedServer(ctx, addr)
		return
	}

	// Clear other processes' abandoned containers BEFORE creating ours, so
	// this process can never be a candidate for its own reap. Best effort:
	// see reaper.go.
	reapOrphansBestEffort()

	var lastErr error
	for i := 0; i < attempts; i++ {
		container, err := postgres.Run(ctx, "postgres:16-alpine",
			postgres.WithDatabase("postgres"),
			postgres.WithUsername("test"),
			postgres.WithPassword("test"),
			// Declare, at creation time, when this container's creator is
			// provably gone. Stamped per attempt so a retry re-derives it
			// from the current clock rather than inheriting a stale one.
			testcontainers.CustomizeRequest(testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Labels: containerLabels(time.Now()),
				},
			}),
			// Wait for the ready log and the mapped host port both: under heavy
			// parallelism a log-only wait can return before the host-side port
			// forwards, and MappedPort then answers 0.
			testcontainers.WithWaitStrategy(
				wait.ForAll(
					wait.ForLog("database system is ready to accept connections").
						WithOccurrence(2).
						WithStartupTimeout(60*time.Second),
					wait.ForListeningPort(nat.Port("5432/tcp")).
						WithStartupTimeout(60*time.Second),
				),
			),
		)
		if err != nil {
			lastErr = fmt.Errorf("postgres.Run: %w", err)
			continue
		}
		host, hostErr := container.Host(ctx)
		port, portErr := container.MappedPort(ctx, "5432")
		if hostErr == nil && portErr == nil && host != "" && port.Int() != 0 {
			containerHost = host
			containerPort = port.Int()
			containerID = container.GetContainerID()
			return
		}
		lastErr = fmt.Errorf("container host/port not ready (hostErr=%v host=%q portErr=%v portVal=%d)", hostErr, host, portErr, port.Int())
		_ = container.Terminate(ctx)
	}
	containerErr = fmt.Errorf("start container after %d attempts: %w", attempts, lastErr)
}

// useSharedServer points this process at the running Postgres $SHINGO_TEST_PG
// names and waits up to 30 s for it to answer. gate.sh waits on pg_isready
// first, so there the first ping answers; the wait covers a server exported by
// hand that is still coming up, which would otherwise fail every package with
// a connection refused that reads like a code failure. A bad address or a
// server that never answers is an error, with no fall back to a container: a
// fall back would hide a misconfigured server behind a slow suite.
func useSharedServer(ctx context.Context, addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s=%q is not host:port: %w", envSharedPG, addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return fmt.Errorf("%s=%q has an unusable port", envSharedPG, addr)
	}
	containerHost, containerPort = host, port

	admin, err := openAdmin()
	if err != nil {
		return fmt.Errorf("connect shared postgres at %s: %w", addr, err)
	}
	defer admin.Close()

	deadline := time.Now().Add(30 * time.Second)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = admin.PingContext(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			containerHost, containerPort = "", 0
			return fmt.Errorf("shared postgres at %s never answered: %w", addr, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// createSlot bounds how many CREATE DATABASE ... TEMPLATE clones one process
// runs at once (openClone's and buildSeeded's; OpenShared's and OpenEmpty's
// creates do not take it). A clone is written through the WAL, and an unbounded
// burst on a shared server runs it out of CPU: the next connection's SCRAM
// handshake then times out ("failed SASL auth: timeout"), and the test fails
// downstream of a database that never opened. Four because the gate runs at most
// four packages at once (gate.sh's docker_p): about 16 clones at a time.
// It is a burst limit, not a queue.
// Scar: testdb-clone-burst-sasl-timeout
var createSlot = make(chan struct{}, 4)

// adminIdle is how many idle backends the admin pool keeps: twice createSlot,
// for the clones it bounds and the drops beside them.
const adminIdle = 8

var (
	adminMu   lockcheck.Mutex[lockorder.TestAdmin]
	adminPool *sql.DB
	adminAddr string
)

// adminConn returns the process's one pool on the server's "postgres"
// database, for CREATE and DROP DATABASE and a seeded template's flags; callers
// do not close it. A changed server address gets a new pool, the old one closed.
// PIN: TestAdminConn_OnePoolPerProcess
func adminConn() (*sql.DB, error) {
	adminMu.Lock()
	defer adminMu.Unlock()
	addr := fmt.Sprintf("%s:%d", containerHost, containerPort)
	if adminPool != nil && adminAddr == addr {
		return adminPool, nil
	}
	if adminPool != nil {
		_ = adminPool.Close()
	}
	db, err := openAdmin()
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(adminIdle)
	adminPool, adminAddr = db, addr
	return db, nil
}

// openAdmin opens a new pool on the "postgres" database, for a caller that
// owns and closes it: ensureTemplate holds a session-level advisory lock on its
// connection, which should not go back into the shared pool; useSharedServer
// pings with it.
func openAdmin() (*sql.DB, error) {
	return sql.Open("pgx", fmt.Sprintf(
		"host=%s port=%d dbname=postgres user=test password=test sslmode=disable",
		containerHost, containerPort))
}

// setupTemplate makes templateName() exist and be a Postgres template, so that
// CREATE DATABASE ... TEMPLATE calls clone it and skip migrations.
func setupTemplate() {
	if containerErr != nil {
		templateErr = containerErr
		return
	}
	if err := ensureTemplate(); err != nil {
		templateErr = err
	}
}

// ensureTemplate builds the template unless it is already there, once across
// every process on the server: templateOnce makes it once per process, and a
// Postgres advisory lock on the server being shared makes it once per server.
// The lock is held on a pinned connection, because advisory locks are
// session-scoped and a pooled *sql.DB call can unlock on another session,
// silently holding nothing. A process that loses the race blocks in
// pg_advisory_lock until the winner is done, then finds the template ready.
func ensureTemplate() error {
	if containerHost == "" || containerPort == 0 {
		return fmt.Errorf("server vars not set: host=%q port=%d (startContainer didn't populate)", containerHost, containerPort)
	}
	admin, err := openAdmin()
	if err != nil {
		return fmt.Errorf("connect admin for template build: %w", err)
	}
	defer admin.Close()

	ctx := context.Background()
	conn, err := admin.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin admin session for template build: %w", err)
	}
	defer conn.Close()

	name := templateName()
	key := advisoryKey(name)
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		return fmt.Errorf("acquire template build lock: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, key) }()

	ready, err := templateReady(ctx, conn, name)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}
	return buildTemplate(ctx, conn, name)
}

// advisoryKey turns a template name into the bigint pg_advisory_lock wants,
// hashed in Go rather than by Postgres's hashtext(), an undocumented internal
// whose value is not promised stable across major versions: a key that changed
// under a lock would stop it excluding anything.
func advisoryKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("shingo.testdb.template:"))
	_, _ = h.Write([]byte(name))
	return int64(h.Sum64())
}

// fnvHash is the shared database name's digest of its sharing key, so two keys
// that sanitize would collapse stay distinct in the name.
func fnvHash(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// templateReady reports whether name exists and is a finished template.
// datistemplate is the readiness flag: buildTemplate sets it only after the
// migrations have run and the rename has published the database, so a
// half-migrated database does not answer true, as it would to a plain "does
// the name exist".
func templateReady(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var ready bool
	err := conn.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1 AND datistemplate)`,
		name).Scan(&ready)
	if err != nil {
		return false, fmt.Errorf("check template %s: %w", name, err)
	}
	return ready, nil
}

// buildTemplate builds the schema into a staging database through store.Open
// (the baseline, then the migrations above it), renames it to name and makes
// it a template. The caller holds the advisory lock for name. It builds, then
// renames, because a process killed mid-build (Ctrl-C, a test timeout, the
// OOM killer) leaves a partial schema: under the real name that is a plain
// database every later clone of the template fails on, while under the
// staging name nothing looks for it, and the rename is the one step that
// publishes the build.
func buildTemplate(ctx context.Context, conn *sql.Conn, name string) error {
	staging := fmt.Sprintf("%s_building_%d", name, os.Getpid())
	if err := dropDatabase(ctx, conn, staging); err != nil {
		return fmt.Errorf("clear stale staging db: %w", err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE %s", staging)); err != nil {
		return fmt.Errorf("create staging database: %w", err)
	}

	// Through the production Open path, so the template is built by the code a
	// plant runs rather than by a copy of its SQL.
	tmplDB, err := store.Open(&config.DatabaseConfig{
		Postgres: config.PostgresConfig{
			Host:     containerHost,
			Port:     containerPort,
			Database: staging,
			User:     "test",
			Password: "test",
			SSLMode:  "disable",
		},
	})
	if err != nil {
		return fmt.Errorf("open + migrate template: %w", err)
	}
	tmplDB.Close()

	// Pool close above is best-effort; RENAME refuses while any session is
	// attached, so evict explicitly rather than racing the pool's teardown.
	if err := terminateBackends(ctx, conn, staging); err != nil {
		return err
	}

	// A previous run may have died between rename and the IS_TEMPLATE flip,
	// leaving a plain database under the real name. templateReady said no, so
	// whatever is sitting there is not a usable template — clear it.
	if err := dropDatabase(ctx, conn, name); err != nil {
		return fmt.Errorf("clear unusable database %s: %w", name, err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", staging, name)); err != nil {
		return fmt.Errorf("publish template as %s: %w", name, err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s WITH IS_TEMPLATE = true", name)); err != nil {
		return fmt.Errorf("mark template: %w", err)
	}
	// ALLOW_CONNECTIONS = false lets many processes clone this template at
	// once: CREATE DATABASE ... TEMPLATE refuses while any session is connected
	// to the source, and a template nobody can connect to has none.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s WITH ALLOW_CONNECTIONS = false", name)); err != nil {
		return fmt.Errorf("disallow template connections: %w", err)
	}
	return nil
}

// dropDatabase removes name if it is there, clearing the template flags first
// so a template drops as readily as a plain database.
func dropDatabase(ctx context.Context, conn *sql.Conn, name string) error {
	// Both ALTERs fail on a database that does not exist, which is the common
	// case and not an error worth propagating — the DROP below is the step
	// whose failure means something.
	_, _ = conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s WITH IS_TEMPLATE = false", name))
	_, _ = conn.ExecContext(ctx, fmt.Sprintf("ALTER DATABASE %s WITH ALLOW_CONNECTIONS = true", name))
	if err := terminateBackends(ctx, conn, name); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", name)); err != nil {
		return fmt.Errorf("drop %s: %w", name, err)
	}
	return nil
}

// terminateBackends evicts every session attached to name except this one.
func terminateBackends(ctx context.Context, conn *sql.Conn, name string) error {
	if _, err := conn.ExecContext(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`,
		name); err != nil {
		return fmt.Errorf("terminate backends on %s: %w", name, err)
	}
	return nil
}

// Open returns a *store.DB on a database of t's own, cloned from the migrated
// template (nextTestDBName names it). At t's end the end-of-test sweeps run on
// it (openClone), then it is closed and dropped. With Docker down the test is
// skipped, or failed under $SHINGO_TEST_REQUIRE_DOCKER. It takes testing.TB so
// a benchmark can clone the template too.
func Open(t testing.TB) *store.DB {
	db, _ := OpenWithConfig(t)
	return db
}

// OpenWithConfig is Open plus the config that reaches the same database, for a
// test that opens a connection of its own on it: a statement counter
// (store.OpenCounting), a second store, or a data migration's store.Open after
// seeding the old shape, which runs the migrations the database does not record
// and re-applies one whose verify finds its state absent.
func OpenWithConfig(t testing.TB) (*store.DB, *config.DatabaseConfig) {
	t.Helper()
	ensureServer(t, true)
	return openClone(t, templateName())
}

// ensureServer brings this process's Postgres up (its own container, or the
// gate's shared server) and, with template, the migrated template; or skips
// the test when Docker is down (fails it under SHINGO_TEST_REQUIRE_DOCKER).
// Open, OpenEmpty, OpenSeeded and BuildSeeded start with it; openShared
// repeats its steps inline.
func ensureServer(t testing.TB, template bool) {
	t.Helper()

	// Guard against Docker panics from testcontainers
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprint(r)
			if strings.Contains(strings.ToLower(msg), "docker") {
				noteDockerDown(t, fmt.Errorf("%s", msg))
				if os.Getenv(envRequireDocker) != "" {
					t.Fatalf("SHINGO-DOCKER-DOWN (required): %s", msg)
				}
				t.Skipf("skipping integration test: %s", msg)
			}
			panic(r)
		}
	}()

	containerOnce.Do(startContainer)
	if containerErr != nil {
		if strings.Contains(strings.ToLower(containerErr.Error()), "docker") {
			noteDockerDown(t, containerErr)
			if os.Getenv(envRequireDocker) != "" {
				t.Fatalf("SHINGO-DOCKER-DOWN (required): start postgres container: %v", containerErr)
			}
			t.Skipf("skipping integration test: %v", containerErr)
		}
		t.Fatalf("start postgres container: %v", containerErr)
	}

	if !template {
		return
	}
	templateOnce.Do(setupTemplate)
	if templateErr != nil {
		t.Fatalf("setup template database: %v", templateErr)
	}
}

// openClone clones template (the migrated one, or a seeded one: seeded.go)
// into a database of its own for t, opened without migrating, with the drop
// and the end-of-test sweep registered.
func openClone(t testing.TB, template string) (*store.DB, *config.DatabaseConfig) {
	t.Helper()

	// One name per open (nextTestDBName): the pid, because every package
	// clones into one shared server; the process's counter, because sanitize
	// cuts the test name to 40 characters and subtests share the cut.
	// PIN: TestTestDBName_TwoSubtestsSharingTheirFirstFortyCharactersGetTwoNames
	// PIN: TestTestDBName_OneProcessNeverRepeatsAName
	dbName := nextTestDBName(t.Name())

	// Bounded by createSlot, the clone being the expensive part.
	createSlot <- struct{}{}
	admin, err := adminConn()
	if err != nil {
		<-createSlot
		t.Fatalf("open admin connection: %v", err)
	}
	_, createErr := admin.Exec(fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", dbName, template))
	<-createSlot
	if createErr != nil {
		t.Fatalf("create test database %s from template: %v%s", dbName, createErr, ownContainerHint())
	}
	atomic.AddInt64(&testDBsCreated, 1)

	cfg := &config.DatabaseConfig{
		Postgres: config.PostgresConfig{
			Host:     containerHost,
			Port:     containerPort,
			Database: dbName,
			User:     "test",
			Password: "test",
			SSLMode:  "disable",
		},
	}
	db, err := store.OpenWithoutMigrate(cfg)
	if err != nil {
		t.Fatalf("open test db %s: %v%s", dbName, err, ownContainerHint())
	}

	t.Cleanup(func() {
		db.Close()
		// Best-effort drop. One refused because sessions are still attached
		// terminates them, retries, and is counted (TerminateBackendFired).
		cleanup, err := adminConn()
		if err != nil {
			return
		}
		_, dropErr := cleanup.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
		if dropErr == nil {
			return
		}
		if strings.Contains(strings.ToLower(dropErr.Error()), "is being accessed") {
			cleanup.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
			cleanup.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
			atomic.AddInt64(&terminateFired, 1)
		}
	})

	// The end-of-test sweeps (docs/dev-env/engine-test-harness.md, "The
	// end-of-test sweeps"), registered after the drop so they run before it.
	// Skipped for a test that failed, one that opted out (DisableWedgeSweep),
	// and a database that cannot answer: a handle the test closed, or a column
	// the probe reads that it broke.
	t.Cleanup(func() {
		if t.Failed() || wedgeSweepDisabled(t) {
			return
		}
		if db.DB.Ping() != nil {
			return
		}
		// The probe tells a database that cannot answer from one with no
		// finding (sweepProbeSQL says which columns it reads).
		if _, err := db.DB.Exec(sweepProbeSQL); err != nil {
			return
		}
		AssertNoPointerWedge(t, db)
		// What an order holds against what its status claims, behind the same
		// probe and the same opt-out.
		AssertArmorMatchesStatus(t, db)
		// No row into `queued` without its code, behind its own probe.
		if _, err := db.DB.Exec(`SELECT id, order_id, status, code FROM order_history LIMIT 1`); err == nil {
			AssertQueuedCarriesACause(t, db)
		}
	})
	return db, cfg
}

// OpenEmpty creates a database with nothing in it on the test server and
// returns the config that reaches it; the database is dropped at cleanup. It
// is for the tests of what store.Open does to a database it has not touched:
// the baseline a new database is born on, the refusals, the reset. Every other
// opener clones the migrated template. The caller opens and closes its own
// connections; any still open at cleanup are terminated before the drop.
func OpenEmpty(t testing.TB) *config.DatabaseConfig {
	t.Helper()
	ensureServer(t, false)
	dbName := nextTestDBName(t.Name())
	admin, err := adminConn()
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	if _, err := admin.Exec(fmt.Sprintf("CREATE DATABASE %s", dbName)); err != nil {
		t.Fatalf("create empty database %s: %v%s", dbName, err, ownContainerHint())
	}
	t.Cleanup(func() {
		cleanup, err := adminConn()
		if err != nil {
			return
		}
		cleanup.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
		cleanup.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
	})
	return &config.DatabaseConfig{Postgres: config.PostgresConfig{
		Host: containerHost, Port: containerPort, Database: dbName,
		User: "test", Password: "test", SSLMode: "disable",
	}}
}

// MigrateDownThrough runs `migrate down` on the database cfg names for every
// version from the newest it records down to version, newest first, as the
// rollback recipe install-core.sh prints does: a down step runs only on a
// database whose newest version is its own (store.MigrateDown). It stops at
// the first refusal and returns it, naming the version.
func MigrateDownThrough(cfg *config.DatabaseConfig, version int) error {
	db, err := store.OpenWithoutMigrate(cfg)
	if err != nil {
		return err
	}
	var head int
	err = db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&head)
	db.Close()
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	for v := head; v >= version; v-- {
		if err := store.MigrateDown(cfg, v); err != nil {
			return err
		}
	}
	return nil
}

// wedgeSweepOff records the tests opted out of the end-of-test sweeps
// (DisableWedgeSweep), by test name.
var (
	wedgeSweepMu  lockcheck.Mutex[lockorder.TestWedgeSweep]
	wedgeSweepOff = map[string]bool{}
)

// DisableWedgeSweep opts t out of Open's end-of-test sweeps, and fails t
// without a reason. It is for a test whose order rows are not a plant state:
// its subject is a detector, it arranges a broken state for a repair to fix,
// it writes probe values or arguments rather than a scenario, or it stops
// before the caller that would finish the state. Any other sweep failure is a
// finding, a write that cleared one ownership book and not another. Call it
// before Open: it registers a cleanup that clears the flag, and cleanups run
// last-in first-out, so one called after Open clears the flag before the
// sweep reads it and opts out of nothing. Nothing enforces the order.
func DisableWedgeSweep(t testing.TB, why string) {
	t.Helper()
	if why == "" {
		t.Fatal("DisableWedgeSweep needs a reason: the opt-out is only for a test that builds the wedge deliberately")
	}
	wedgeSweepMu.Lock()
	wedgeSweepOff[t.Name()] = true
	wedgeSweepMu.Unlock()
	t.Cleanup(func() {
		wedgeSweepMu.Lock()
		delete(wedgeSweepOff, t.Name())
		wedgeSweepMu.Unlock()
	})
}

// KnownPointerWedge quarantines a test whose end state is a real sweep finding
// that production code has not fixed: it logs the finding and opts t out of
// the sweeps (DisableWedgeSweep), and fails t without one. It is apart from
// DisableWedgeSweep because "this row is not a plant state" and "the plant does
// this and it is wrong" read the same as a skip, and the second is a defect:
// each call is greppable, names its finding, and is an item of work.
func KnownPointerWedge(t testing.TB, finding string) {
	t.Helper()
	if finding == "" {
		t.Fatal("KnownPointerWedge needs the finding: a quarantine nobody can name is a skip")
	}
	t.Logf("KNOWN POINTER WEDGE (quarantined, not fixed): %s", finding)
	DisableWedgeSweep(t, finding)
}

func wedgeSweepDisabled(t testing.TB) bool {
	wedgeSweepMu.Lock()
	defer wedgeSweepMu.Unlock()
	return wedgeSweepOff[t.Name()]
}

// sharedDBs and its sibling maps are OpenShared's registry, by key: one clone
// per key per process, every test passing the key on the same *store.DB, and
// the entry retired and its database dropped when the last test holding it
// ends (releaseShared).
var (
	sharedMu    lockcheck.Mutex[lockorder.TestShared]
	sharedDBs   = map[string]*store.DB{}
	sharedNames = map[string]string{} // key -> database name, for the drop
	sharedCfgs  = map[string]*config.DatabaseConfig{}
	sharedRefs  = map[string]int{} // key -> live tests holding it
)

// OpenShared returns a *store.DB shared by every test that passes the same
// key: the first call for a key clones the template, every later one, parallel
// tests included, gets the same database, and the last test holding the key
// to end closes and drops it (releaseShared). No end-of-test sweep runs on it.
// The key should be the test file's (FileKey); a hand-written one must be
// stable, not derived from t.Name(). A test's fixture rows stay for the file's
// other tests, so each test names its fixtures with a prefix of its own, and a
// shared file holds no schema mutation, mid-test db.Close or assertion over
// unscoped state (dispatch's TestSharedFilesCarryNoSchemaMutation holds the
// first two in dispatch's files).
func OpenShared(t testing.TB, key string) *store.DB {
	db, _ := OpenSharedWithConfig(t, key)
	return db
}

// OpenSharedWithConfig is OpenShared plus the config reaching the same
// database, for the uses OpenWithConfig names.
func OpenSharedWithConfig(t testing.TB, key string) (*store.DB, *config.DatabaseConfig) {
	t.Helper()
	return openShared(t, key, templateName(), nil)
}

// openShared is OpenSharedWithConfig's body, cloning template (the migrated
// one, or a seeded one: OpenSharedSeeded). build, when it is set, runs after
// the server and the migrated template are up and before sharedMu is taken,
// so a seeded template's build holds up no other key's open.
func openShared(t testing.TB, key, template string, build func()) (*store.DB, *config.DatabaseConfig) {
	t.Helper()

	// Docker-panic guard, same shape as ensureServer's.
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprint(r)
			if strings.Contains(strings.ToLower(msg), "docker") {
				noteDockerDown(t, fmt.Errorf("%s", msg))
				if os.Getenv(envRequireDocker) != "" {
					t.Fatalf("SHINGO-DOCKER-DOWN (required): %s", msg)
				}
				t.Skipf("skipping integration test: %s", msg)
			}
			panic(r)
		}
	}()

	sharedMu.Lock()
	if db, ok := sharedDBs[key]; ok {
		cfg := sharedCfgs[key] // read under the lock; the maps are written by releaseShared and sibling opens
		sharedRefs[key]++
		sharedMu.Unlock()
		t.Cleanup(func() { releaseShared(key) })
		return db, cfg
	}
	sharedMu.Unlock()

	// ensureServer's steps (server, then migrated template), then one clone
	// per key with a refcounted lifetime instead of a drop per test.
	containerOnce.Do(startContainer)
	if containerErr != nil {
		if strings.Contains(strings.ToLower(containerErr.Error()), "docker") {
			noteDockerDown(t, containerErr)
			if os.Getenv(envRequireDocker) != "" {
				t.Fatalf("SHINGO-DOCKER-DOWN (required): start postgres container: %v", containerErr)
			}
			t.Skipf("skipping integration test: %v", containerErr)
		}
		t.Fatalf("start postgres container: %v", containerErr)
	}
	templateOnce.Do(setupTemplate)
	if templateErr != nil {
		t.Fatalf("setup template database: %v", templateErr)
	}
	if build != nil {
		build()
	}

	// Re-check under the lock after the once-gates: a sibling test may have
	// cloned this key while we were waiting on the template.
	sharedMu.Lock()
	if db, ok := sharedDBs[key]; ok {
		cfg := sharedCfgs[key] // under the lock, same as the fast path above
		sharedRefs[key]++
		sharedMu.Unlock()
		t.Cleanup(func() { releaseShared(key) })
		return db, cfg
	}

	// The file's base name, not its path: sanitize keeps 40 characters, and
	// test files' absolute paths share their first 40, so two keys would clone
	// one name (42P04). The fnv hash of the whole key keeps names apart.
	dbName := fmt.Sprintf("shared_%s_%x_p%d", sanitize(filepath.Base(key)), fnvHash(key), os.Getpid())
	admin, err := adminConn()
	if err != nil {
		sharedMu.Unlock()
		t.Fatalf("open admin connection: %v", err)
	}
	if _, err := admin.Exec(fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", dbName, template)); err != nil {
		sharedMu.Unlock()
		t.Fatalf("create shared database %s: %v%s", dbName, err, ownContainerHint())
	}
	atomic.AddInt64(&testDBsCreated, 1)

	cfg := &config.DatabaseConfig{
		Postgres: config.PostgresConfig{
			Host:     containerHost,
			Port:     containerPort,
			Database: dbName,
			User:     "test",
			Password: "test",
			SSLMode:  "disable",
		},
	}
	db, err := store.OpenWithoutMigrate(cfg)
	if err != nil {
		sharedMu.Unlock()
		t.Fatalf("open shared db %s: %v%s", dbName, err, ownContainerHint())
	}
	sharedDBs[key] = db
	sharedNames[key] = dbName
	sharedCfgs[key] = cfg
	sharedRefs[key] = 1
	t.Cleanup(func() { releaseShared(key) })
	sharedMu.Unlock()
	return db, cfg
}

// releaseShared decrements the key's refcount; the caller that takes it to
// zero closes and drops the shared database. openShared registers it per test,
// so the drop lands when the last test holding the key ends, with no hook after
// the run.
func releaseShared(key string) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	n := sharedRefs[key]
	if n > 1 {
		sharedRefs[key] = n - 1
		return
	}
	delete(sharedRefs, key)
	db := sharedDBs[key]
	name := sharedNames[key]
	delete(sharedDBs, key)
	delete(sharedNames, key)
	delete(sharedCfgs, key)
	if db != nil {
		db.Close()
	}
	if name == "" {
		return
	}
	admin, err := adminConn()
	if err != nil {
		return
	}
	if _, err := admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", name)); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "is being accessed") {
			admin.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
			admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", name))
			atomic.AddInt64(&terminateFired, 1)
		}
	}
}

// FileKey returns the sharing key for the caller's test file — the absolute
// file path of the first _test.go frame above this package. Stable per file,
// unique across files: exactly the key OpenShared wants. Wrappers like
// dispatch's testDBShared call this and hand the result to OpenShared.
func FileKey(t testing.TB) string {
	t.Helper()
	for skip := 2; skip < 8; skip++ {
		_, file, _, ok := runtime.Caller(skip)
		if !ok {
			break
		}
		if !strings.HasSuffix(file, "_test.go") {
			continue
		}
		if !strings.Contains(file, "internal/testdb/") {
			return file
		}
	}
	// Not called from a test file (a helper one frame below the test, or a
	// benchmark). Fall back to the immediate caller's file so sharing still
	// keys on something stable.
	_, file, _, _ := runtime.Caller(1)
	return file
}

func sanitize(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// testDBSeq numbers this process's test databases (nextTestDBName). It counts
// up, so no two Opens in one process get one name. It starts at a random point
// below a million, so a database left by a dead process, whose pid the OS has
// given to another test process on the same server, is still unlikely to share
// a name with one this process makes.
var testDBSeq = func() *atomic.Uint64 {
	var n atomic.Uint64
	n.Store(uint64(rand.Intn(1_000_000)))
	return &n
}()

// nextTestDBName is the name of the database Open creates for the test named
// testName: testDBName with this process's pid and its next number.
func nextTestDBName(testName string) string {
	return testDBName(testName, os.Getpid(), testDBSeq.Add(1))
}

// pgIdentMax is Postgres's identifier limit: it silently truncates a longer
// one, so two names that differ only past it would be one database.
const pgIdentMax = 63

// testDBName is test_<sanitize(testName)>_p<pid>_<seq>, inside pgIdentMax by
// construction: the suffix that makes the name unique is never cut, and the
// test name gives up room for it when pid and seq run long (sanitize's 40 fit
// beside a 7-digit pid and an 8-digit seq). sanitize's character rules hold
// throughout: lower-case letters, digits and underscores.
func testDBName(testName string, pid int, seq uint64) string {
	suffix := "_p" + strconv.Itoa(pid) + "_" + strconv.FormatUint(seq, 10)
	name := sanitize(testName)
	if room := pgIdentMax - len("test_") - len(suffix); len(name) > room {
		name = name[:max(room, 0)]
	}
	return "test_" + name + suffix
}

// StandardData holds the common entities created by SetupStandardData.
type StandardData struct {
	StorageNode *nodes.Node
	LineNode    *nodes.Node
	Payload     *payloads.Payload
	BinType     *bins.BinType
}

// SetupStandardData creates the minimal fixture shared by most tests:
// one storage node (STORAGE-A1, zone A), one line node (LINE1-IN),
// one payload (PART-A), and one bin type (DEFAULT).
//
// IDEMPOTENT: every entity is get-or-create by its natural key. Tests that
// share one database (OpenShared) call this concurrently, and two
// SetupStandardData calls against one DB must not fight over nodes_name_key,
// payloads_code_key or bin_types_code_key. The get-or-create on a shared DB
// returns the existing row, so the returned StandardData is identical for
// every caller on that DB — same IDs, no drift.
func SetupStandardData(t *testing.T, db *store.DB) *StandardData {
	t.Helper()
	// STORAGE-A1 is STOR-typed because storageDropoffOf (isStorageDropoff)
	// reads an unparented node as a storage slot only when it is STOR. The
	// migrations ship only LANE and NGRP (STOR is plant config, seeddev's
	// ensureNodeType), so STOR is made if absent. LINE1-IN stays untyped: a
	// line node is not a storage destination.
	storType, err := db.GetNodeTypeByCode("STOR")
	if err != nil {
		storType = &nodes.NodeType{Code: "STOR", Name: "Storage Slot", IsSynthetic: false}
		if err := db.CreateNodeType(storType); err != nil {
			// Lost a create race on a shared DB — take the winner's row.
			if existing, rerr := db.GetNodeTypeByCode("STOR"); rerr == nil {
				storType = existing
			} else {
				t.Fatalf("create STOR node type: %v", err)
			}
		}
	}
	// Get-or-create each entity. A missed SELECT followed by a racing INSERT
	// is fine here too: these run on the same shared DB, so the loser of the
	// race re-reads and gets the winner's row.
	storageNode := getOrCreateNode(t, db, "STORAGE-A1", func(existing *nodes.Node) {
		existing.Zone = "A"
		existing.Enabled = true
		existing.NodeTypeID = &storType.ID
	})
	lineNode := getOrCreateNode(t, db, "LINE1-IN", func(existing *nodes.Node) {
		existing.Enabled = true
	})
	bp := getOrCreatePayload(t, db, "PART-A", func(existing *payloads.Payload) {
		existing.Description = "Steel bracket tote"
		existing.UOPCapacity = 1000
	})
	bt := getOrCreateBinType(t, db, "DEFAULT", func(existing *bins.BinType) {
		existing.Description = "Default test bin type"
	})
	return &StandardData{
		StorageNode: storageNode,
		LineNode:    lineNode,
		Payload:     bp,
		BinType:     bt,
	}
}

// SetupTestData is SetupStandardData as the dispatch and engine suites read it:
// the storage node, the line node and the payload.
func SetupTestData(t *testing.T, db *store.DB) (storageNode *nodes.Node, lineNode *nodes.Node, bp *payloads.Payload) {
	t.Helper()
	sd := SetupStandardData(t, db)
	return sd.StorageNode, sd.LineNode, sd.Payload
}

// getOrCreateNode reads a node by name, creating it with applyToNew applied
// when absent. When present, applyToNew is NOT applied — the first creator's
// shape wins and later callers see the same row.
func getOrCreateNode(t *testing.T, db *store.DB, name string, applyToNew func(n *nodes.Node)) *nodes.Node {
	t.Helper()
	if existing, err := db.GetNodeByName(name); err == nil {
		return existing
	}
	n := &nodes.Node{Name: name}
	applyToNew(n)
	if err := db.CreateNode(n); err != nil {
		// Lost a create race on a shared DB: re-read the winner's row.
		if existing, rerr := db.GetNodeByName(name); rerr == nil {
			return existing
		}
		t.Fatalf("create node %s: %v", name, err)
	}
	return n
}

func getOrCreatePayload(t *testing.T, db *store.DB, code string, applyToNew func(p *payloads.Payload)) *payloads.Payload {
	t.Helper()
	if existing, err := db.GetPayloadByCode(code); err == nil {
		return existing
	}
	p := &payloads.Payload{Code: code}
	applyToNew(p)
	if err := db.CreatePayload(p); err != nil {
		if existing, rerr := db.GetPayloadByCode(code); rerr == nil {
			return existing
		}
		t.Fatalf("create payload %s: %v", code, err)
	}
	return p
}

func getOrCreateBinType(t *testing.T, db *store.DB, code string, applyToNew func(bt *bins.BinType)) *bins.BinType {
	t.Helper()
	if existing, err := db.GetBinTypeByCode(code); err == nil {
		return existing
	}
	bt := &bins.BinType{Code: code}
	applyToNew(bt)
	if err := db.CreateBinType(bt); err != nil {
		if existing, rerr := db.GetBinTypeByCode(code); rerr == nil {
			return existing
		}
		t.Fatalf("create bin type %s: %v", code, err)
	}
	return bt
}

// CreateBinAtNode creates a bin at the given node with a confirmed manifest matching
// the payload code. It ensures the DEFAULT bin type exists (idempotent). Returns the
// fully-loaded bin from the database.
func CreateBinAtNode(t *testing.T, db *store.DB, payloadCode string, nodeID int64, label string) *bins.Bin {
	t.Helper()
	// Ensure DEFAULT bin type exists. One statement, not check-then-insert: two
	// concurrent calls against one database (a file's tests on an OpenShared
	// database, or a test's goroutines) would both miss the SELECT, both INSERT,
	// and one would die on bin_types_code_key.
	if _, err := db.Exec(`INSERT INTO bin_types (code, description) VALUES ('DEFAULT', 'Default test bin type')
		ON CONFLICT (code) DO NOTHING`); err != nil {
		t.Fatalf("ensure default bin type: %v", err)
	}
	bt, err := db.GetBinTypeByCode("DEFAULT")
	if err != nil {
		t.Fatalf("read default bin type: %v", err)
	}
	bin := &bins.Bin{BinTypeID: bt.ID, Label: label, NodeID: &nodeID, Status: "available"}
	if err := db.CreateBin(bin); err != nil {
		t.Fatalf("create bin %s: %v", label, err)
	}
	if err := db.SetBinManifest(bin.ID, `{"items":[]}`, payloadCode, 100); err != nil {
		t.Fatalf("set manifest for bin %s: %v", label, err)
	}
	if err := db.ConfirmBinManifest(bin.ID, ""); err != nil {
		t.Fatalf("confirm manifest for bin %s: %v", label, err)
	}
	got, err := db.GetBin(bin.ID)
	if err != nil {
		t.Fatalf("get bin %s after setup: %v", label, err)
	}
	return got
}

// OpenEpisode stands an open demand episode of kind on Core, keyed by key, as
// the Edge's episode message leaves it (store.DB.UpsertDemandOrigin), and
// returns its origin id. A leg attached to it is that episode's: a steady
// swap's (protocol.EpisodeKindCell), a changeover's
// (protocol.EpisodeKindChangeover).
func OpenEpisode(t *testing.T, db *store.DB, kind, key string) string {
	t.Helper()
	id := uuid.NewString()
	if err := db.UpsertDemandOrigin(store.DemandOrigin{OriginID: id, Revision: 1, EpisodeKey: key, Kind: kind,
		StationUID: "line-1", OpenedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("open a %s episode %s: %v", kind, key, err)
	}
	return id
}

// orderSeq keeps CreateOrder's EdgeUUIDs unique within a test process.
var orderSeq atomic.Int64

// CreateOrder inserts a minimal real order and returns it. Tests that reserve or
// claim a bin need a real order row — reservations.order_id and bins.claimed_by
// both FK to orders(id), so hardcoded/bogus order ids fail. Status defaults to
// queued; pass opts to override fields, e.g.
//
//	testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "delivered" })
func CreateOrder(t *testing.T, db *store.DB, opts ...func(*orders.Order)) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID:   fmt.Sprintf("testorder-%d", orderSeq.Add(1)),
		StationUID: "test",
		OrderType:  "retrieve",
		Status:     "queued",
		Quantity:   1,
	}
	for _, opt := range opts {
		opt(o)
	}
	// `dispatched` means the fleet has the job, and the row names it
	// (orders_dispatched_names_its_job). The INSERT binds no vendor id, so a
	// `dispatched` fixture is born `pending` and moved with its job in one
	// statement, as the fleet's yes writes it. An order Core is still asking for
	// rests pending or queued with an ask (AskingFor).
	status, job, asked := o.Status, o.VendorOrderID, o.AskedVendorOrderID
	if status == protocol.StatusDispatched {
		if job == "" {
			t.Fatalf("testdb.CreateOrder: a `dispatched` fixture names the job the fleet has (VendorOrderID, " +
				"FleetHas); an order Core is still asking for rests pending or queued with an ask (AskingFor)")
		}
		o.Status = protocol.StatusPending
	}
	if err := db.CreateOrder(o); err != nil {
		t.Fatalf("testdb.CreateOrder: %v", err)
	}
	if status == protocol.StatusDispatched {
		if _, err := db.DB.Exec(`UPDATE orders SET status=$2, vendor_order_id=$3,
			vendor_state=CASE WHEN vendor_state='' THEN 'CREATED' ELSE vendor_state END WHERE id=$1`,
			o.ID, string(status), job); err != nil {
			t.Fatalf("testdb.CreateOrder: the fleet's job %s: %v", job, err)
		}
		o.Status = status
	}
	if asked != "" {
		SeedAsk(t, db, o.ID, o.Status, asked)
	}
	return o
}

// FleetHas is a CreateOrder option: an order the fleet has, `dispatched` and
// naming its job.
func FleetHas(job string) func(*orders.Order) {
	return func(o *orders.Order) {
		o.Status = protocol.StatusDispatched
		o.VendorOrderID = job
	}
}

// AskingFor is a CreateOrder option: an order Core is asking the fleet for,
// resting in status (pending or queued) with its ask naming job. The fixture's
// ask is left open on purpose, so the end-of-test open-ask clause lets it be.
func AskingFor(status protocol.Status, job string) func(*orders.Order) {
	return func(o *orders.Order) {
		o.Status = status
		o.AskedVendorOrderID = job
	}
}

// SeedDispatched writes an existing order `dispatched` naming the fleet's job,
// in one statement (orders_dispatched_names_its_job).
func SeedDispatched(t *testing.T, db *store.DB, orderID int64, job string) {
	t.Helper()
	if _, err := db.DB.Exec(`UPDATE orders SET status='dispatched', vendor_order_id=$2,
		vendor_state=CASE WHEN vendor_state='' THEN 'CREATED' ELSE vendor_state END, error_detail='', updated_at=NOW()
		WHERE id=$1`, orderID, job); err != nil {
		t.Fatalf("testdb.SeedDispatched(order=%d, %s): %v", orderID, job, err)
	}
}

// SeedAsk writes an existing order resting in status with an open ask naming
// job: Core asking the fleet for it, as the hand leaves it. The fixture's ask
// is left open on purpose (ExpectAskLeftOpen).
func SeedAsk(t *testing.T, db *store.DB, orderID int64, status protocol.Status, job string) {
	t.Helper()
	if _, err := db.DB.Exec(`UPDATE orders SET status=$2, asked_vendor_order_id=$3, updated_at=NOW() WHERE id=$1`,
		orderID, string(status), job); err != nil {
		t.Fatalf("testdb.SeedAsk(order=%d, %s, %s): %v", orderID, status, job, err)
	}
	ExpectAskLeftOpen(t, "a fixture writes an ask to stand for a create in flight")
}

// ClaimBinForTest reserves, claims and confirms binID for orderID: Acquire (a
// pending reservation), db.ClaimBin, Confirm, the steps
// service.BinManifestService.ClaimForDispatch runs (dispatch itself holds soft
// and claims at ConfirmClaimTx). The claim primitives carry a demoted-CAS guard
// (a pending reservation for this order and bin must exist), so a bare
// db.ClaimBin fails "bin is locked, already claimed, or does not exist". For a
// test that needs a bin claimed by a real order (CreateOrder).
func ClaimBinForTest(t *testing.T, db *store.DB, binID, orderID int64) {
	t.Helper()
	// laneOwner = orderID: an order with no compound parent owns its own lane
	// rows. A fixture that needs a child's exemption calls reservations.Acquire
	// with the parent, as production does (BinManifestService.laneOwnerOf).
	if err := reservations.Acquire(db, orderID, orderID, binID, "test"); err != nil {
		t.Fatalf("testdb.ClaimBinForTest Acquire(bin=%d order=%d): %v", binID, orderID, err)
	}
	if err := db.ClaimBin(binID, orderID); err != nil {
		t.Fatalf("testdb.ClaimBinForTest ClaimBin(bin=%d order=%d): %v", binID, orderID, err)
	}
	if err := reservations.Confirm(db, orderID, binID); err != nil {
		t.Fatalf("testdb.ClaimBinForTest Confirm(bin=%d order=%d): %v", binID, orderID, err)
	}
}

// ClaimSlotForTest sets nodes.claimed_by directly, a raw write that skips the
// slot claim's demoted-CAS guard (nodes.ClaimSlotTx), for a test that only
// needs a slot claimed by an order, with no reservation behind it. The
// production path is reserve (reservations.AcquireSlot), then
// db.ConfirmSlotClaim; a test that needs the coupled slot reservation too takes
// that path. orderID must name a real order (CreateOrder).
func ClaimSlotForTest(t *testing.T, db *store.DB, nodeID, orderID int64) {
	t.Helper()
	if _, err := db.DB.Exec(`UPDATE nodes SET claimed_by=$1, updated_at=NOW() WHERE id=$2`, orderID, nodeID); err != nil {
		t.Fatalf("testdb.ClaimSlotForTest(node=%d order=%d): %v", nodeID, orderID, err)
	}
}

// ReserveBin acquires a pending reservation for orderID on binID and nothing
// else — for tests that then exercise a GUARDED claim primitive directly
// (svc.ClearAndClaim / SyncUOPAndClaim / db.ClaimBin), which need a pending
// reservation to exist but perform the claim themselves. orderID must reference
// a real order (see CreateOrder).
func ReserveBin(t *testing.T, db *store.DB, orderID, binID int64) {
	t.Helper()
	if err := reservations.Acquire(db, orderID, orderID, binID, "test"); err != nil {
		t.Fatalf("testdb.ReserveBin Acquire(bin=%d order=%d): %v", binID, orderID, err)
	}
}

// SeedOrderStatus forces an order to an arbitrary status via a raw write: no
// transition check, no history row, no tell, no event. It is for a fixture
// that needs a status no lifecycle call gives it from where the test holds
// the order: one already in a terminal state (failed/cancelled/skipped/
// confirmed) to exercise reconciliation/recovery/matrix logic, or a status a
// pure read is fed that the lifecycle reaches only through steps the test
// does not model (queued to staged takes a fleet's yes). It is NOT a stand-in
// for the real lifecycle in behavior tests: a legal transition goes through
// dispatch.LifecycleService, and a terminal one through TerminalizeOrder,
// which also releases claims + reservations.
func SeedOrderStatus(t *testing.T, db *store.DB, orderID int64, status, detail string) {
	t.Helper()
	if status == string(protocol.StatusDispatched) {
		t.Fatalf("testdb.SeedOrderStatus: `dispatched` names the fleet's job; use SeedDispatched (the fleet has it) or SeedAsk (Core is asking)")
	}
	if _, err := db.DB.Exec(`UPDATE orders SET status=$1, error_detail=$2, updated_at=NOW() WHERE id=$3`,
		status, detail, orderID); err != nil {
		t.Fatalf("testdb.SeedOrderStatus(order=%d, %s): %v", orderID, status, err)
	}
}

// Envelope returns a standard test envelope (Edge → Core, station "line-1").
func Envelope() *protocol.Envelope {
	return &protocol.Envelope{
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"},
		Dst: protocol.Address{Role: protocol.RoleCore},
	}
}

// ClaimBinInDugLaneForTest is ClaimBinForTest for the one state
// reservations.Acquire's dig arm refuses: a bin hard-claimed by a foreign order
// inside a lane another order's dig holds. The state is still reachable (a
// mouth row has no unique index, so a dig lock and a foreign claim committing
// in overlapping transactions can miss each other), and the stale-dig arms
// handle it, so their tests build it here: the pending row is written directly,
// past the dig arm, then claimed and confirmed. It is for a test whose subject
// is the dug-lane collision; anywhere else, ClaimBinForTest failing on
// ErrLaneDugByAnother means the fixture builds a state the plant prevents.
func ClaimBinInDugLaneForTest(t *testing.T, db *store.DB, binID, orderID int64) {
	t.Helper()
	// PENDING, then claim, then confirm — the same three steps ClaimBinForTest
	// runs. Only the first is bypassed: the claim primitives carry a demoted-CAS
	// guard that requires a PENDING reservation for this order+bin, so inserting a
	// confirmed row directly fails the claim with "bin is locked, already claimed,
	// or does not exist".
	if _, err := db.DB.Exec(
		`INSERT INTO reservations (order_id, resource_kind, bin_id, state, reserved_by, created_at)
		 VALUES ($1, 'bin', $2, 'pending', 'test-dug-lane-bypass', $3)`,
		orderID, binID, clock.Now().UTC()); err != nil {
		t.Fatalf("testdb.ClaimBinInDugLaneForTest reserve(bin=%d order=%d): %v", binID, orderID, err)
	}
	if err := db.ClaimBin(binID, orderID); err != nil {
		t.Fatalf("testdb.ClaimBinInDugLaneForTest ClaimBin(bin=%d order=%d): %v", binID, orderID, err)
	}
	if err := reservations.Confirm(db, orderID, binID); err != nil {
		t.Fatalf("testdb.ClaimBinInDugLaneForTest Confirm(bin=%d order=%d): %v", binID, orderID, err)
	}
}
