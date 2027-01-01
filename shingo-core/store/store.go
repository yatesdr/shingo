// Package store is Core's Postgres database: Open connects and migrates it,
// and DB's methods are the reads and writes the rest of Core makes. Each
// package under it owns one aggregate (store/bins, store/nodes, store/orders,
// ...), its row type and its SQL, and may not import a sibling (the
// store-sub-pkg-isolation depguard rule in .golangci.yml); what spans
// aggregates is here, and the SQL fragments they share are in
// store/internal/helpers.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingocore/config"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// DB wraps *sql.DB with application-level query methods. The *sql.DB is safe
// for concurrent use, set once at Open and never swapped: holders keep the
// *sql.DB itself, so a new database applies after a restart. New persistence
// logic should go in store/<aggregate>/ as a function on *sql.DB, and new
// cross-aggregate orchestration in shingocore/service/, rather than as new
// methods on this receiver.
type DB struct {
	*sql.DB
	// tells is where an order's station tell is queued (SetStationTells);
	// nil queues none. Atomic: test engines share one DB in parallel.
	tells atomic.Pointer[stationTells]
	// driftAtBoot is the drift report Open took after migrating (SchemaDrift):
	// written once, before Open returns, and read by the Core Health strip.
	driftAtBoot []string
	// logPageFaults is the page Core cannot apply (domain.LogPageFault) by
	// station and era (logPageKey), while it cannot: noted by ApplyLogPage, read
	// by the Core Health strip. A restart forgets it until the page comes again.
	logPageFaults sync.Map
}

// Timeout bounds for the Postgres driver, as session defaults in the startup
// packet so they bound every statement on any pool connection. Without them
// libpq waits forever on a bad host or a lock, and a lock is held as long as
// whoever holds it.
//
//	connect_timeout:   the initial TCP connect.
//	statement_timeout: each statement.
//	lock_timeout:      a wait for a lock, 3s, so a migration's ACCESS EXCLUSIVE
//	                   meeting an open transaction fails fast as 55P03 (naming
//	                   the cause) instead of queueing every other client of a
//	                   shared database behind it for 30s as 57014.
//	idle_in_transaction_session_timeout: the time an open transaction may run
//	                   nothing, 10s: past it Postgres ends the session, and what
//	                   it had locked is free (fault.Of: the connection's fault).
//
// 3s sits ten times under statement_timeout and above every lock this codebase
// holds, so nothing that commits today stops committing. No transaction of Core's
// should wait for anything but the database: not the fleet, a channel, a Go lock
// or a second connection of the pool. One cut at 10s is to be mended, not the limit.
// PIN: TestSessionTimeouts_LockWaitAbortsAsLockTimeout
// PIN: TestActs_ADoorThatHangsHoldsNoCount (messaging)
const (
	connectTimeoutSeconds   = 5
	statementTimeoutSeconds = 30
	lockTimeoutSeconds      = 3
	idleInTxTimeoutSeconds  = 10
)

// dsn is the connection string pgx parses, as libpq reads one: bare, a value
// loses its backslashes, ends at a space, and when empty is the next key's
// text. So every configured word is quoted, and reaches the server as the
// config holds it: config.Load and the Config page have dropped the whitespace
// around it (PostgresConfig.TrimWords).
// PIN: TestPgxConnConfig_ConfiguredWordsSurviveDSNParsing
func dsn(cfg *config.PostgresConfig) string {
	return fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=%s connect_timeout=%d statement_timeout=%d lock_timeout=%d idle_in_transaction_session_timeout=%d",
		dsnWord(cfg.Host), cfg.Port, dsnWord(cfg.Database), dsnWord(cfg.User), dsnWord(cfg.Password), dsnWord(cfg.SSLMode),
		connectTimeoutSeconds, statementTimeoutSeconds*1000, lockTimeoutSeconds*1000, idleInTxTimeoutSeconds*1000)
}

// dsnWord quotes one value of a key=value connection string.
func dsnWord(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// pgxConnConfig parses the DSN and pins two session settings. TimeZone is UTC:
// Postgres reads a zoneless timestamp literal in the session's TimeZone, which
// otherwise inherits the server's OS zone (the class of bug once behind
// bins.ConfirmManifest and messaging.PurgeOldOutbox); code should still bind
// time.Time. jit is off: Postgres compiles a statement whose estimated cost
// passes jit_above_cost, and on a table never analyzed (a kanbans table of six
// rows) the estimate is a guess: the keeper's loop read spent 3.7 s compiling
// to run in 12 ms, and the fleet concurrency reads had the same fault at a
// plant. Both are per-connection defaults, so other clients are unaffected.
// PIN: TestPgxConnConfig_PinsUTCTimeZone, TestSessionSettings_JITIsOff
func pgxConnConfig(cfg *config.PostgresConfig) (*pgx.ConnConfig, error) {
	connConfig, err := pgx.ParseConfig(dsn(cfg))
	if err != nil {
		return nil, err
	}
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	connConfig.RuntimeParams["timezone"] = "UTC"
	connConfig.RuntimeParams["jit"] = "off"
	return connConfig, nil
}

// openPgx opens a *sql.DB backed by pgx with the UTC session pin applied.
func openPgx(cfg *config.PostgresConfig) (*sql.DB, error) {
	connConfig, err := pgxConnConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	return sql.OpenDB(stdlib.GetConnector(*connConfig)), nil
}

// ResetDatabase empties the database so the next Open() starts fresh: schema
// public is dropped and recreated empty, owned by the user that ran the reset,
// with PUBLIC's USAGE as a new database's public schema has. The schema, not
// the tables: the baseline creates the schema's function and
// free-standing sequence (bin_types_family_of_one, bin_placement_seq) with a
// plain CREATE, so leftovers would fail every boot after. One statement, so a
// reset that cannot drop the schema changes nothing. Only the schema's owner may
// drop it (on PostgreSQL 15 and later, the database's owner); a user refused
// with 42501 falls back to dropping every object in it (resetPublicObjects).
// PIN: TestResetDatabase_ThenBootTwice
func ResetDatabase(cfg *config.DatabaseConfig) error {
	sqlDB, err := openPgx(&cfg.Postgres)
	if err != nil {
		return fmt.Errorf("connect for reset: %w", err)
	}
	defer sqlDB.Close()
	_, err = sqlDB.Exec(`DROP SCHEMA public CASCADE;
		CREATE SCHEMA public AUTHORIZATION CURRENT_USER;
		GRANT USAGE ON SCHEMA public TO PUBLIC`)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		if ferr := resetPublicObjects(sqlDB); ferr != nil {
			return fmt.Errorf("drop schema public was refused (%v), and dropping its objects failed: %w", err, ferr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("drop and recreate schema public: %w", err)
	}
	return nil
}

// resetPublicObjects drops every table, view, sequence and function in schema
// public, in one statement (so one transaction): the reset where the schema
// itself cannot be dropped. Names are read into arrays before the first drop,
// so a CASCADE that already took an object leaves only an IF EXISTS no-op.
// Partition children go with their parents.
// PIN: TestResetDatabase_ObjectFallbackThenBootTwice
func resetPublicObjects(db *sql.DB) error {
	_, err := db.Exec(`DO $$
DECLARE
	drops text[];
	d text;
BEGIN
	SELECT coalesce(array_agg(stmt ORDER BY ord), '{}') INTO drops FROM (
		SELECT 1 AS ord, format('DROP %s IF EXISTS %I.%I CASCADE',
		       CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'TABLE' END,
		       n.nspname, c.relname) AS stmt
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm')
		   AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid = c.oid)
		UNION ALL
		SELECT 2, format('DROP SEQUENCE IF EXISTS %I.%I CASCADE', n.nspname, c.relname)
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind = 'S'
		UNION ALL
		SELECT 3, format('DROP %s IF EXISTS %s CASCADE',
		       CASE p.prokind WHEN 'p' THEN 'PROCEDURE' WHEN 'a' THEN 'AGGREGATE' ELSE 'FUNCTION' END,
		       p.oid::regprocedure)
		  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'public'
	) s;
	FOREACH d IN ARRAY drops LOOP
		EXECUTE d;
	END LOOP;
END $$`)
	if err != nil {
		return fmt.Errorf("drop the objects in schema public: %w", err)
	}
	return nil
}

// OpenWithoutMigrate connects to the configured Postgres database and
// applies pool limits, but does NOT run migrations. Core's boot uses Open,
// which calls this and then migrates. The callers that must not migrate:
// CheckDatabase and MigrateDown (`shingocore migrate check` and `down`, which
// read or step a database before the build that would migrate it runs), Ping
// (the config page's connection test), cmd/soakstat (a report on a database
// it does not own), and testdb (which clones a migrated template instead of
// migrating per test). Lives next to Open so the two paths are obviously
// paired.
func OpenWithoutMigrate(cfg *config.DatabaseConfig) (*DB, error) {
	sqlDB, err := openPgx(&cfg.Postgres)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Connection pool limits — defaults if not set in config
	maxOpen := cfg.Postgres.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 25
	}
	maxIdle := cfg.Postgres.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 10
	}
	maxLife := cfg.Postgres.ConnMaxLifetime
	if maxLife <= 0 {
		maxLife = 5 * time.Minute
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(maxLife)

	return &DB{DB: sqlDB}, nil
}

func Open(cfg *config.DatabaseConfig) (*DB, error) {
	db, err := OpenWithoutMigrate(cfg)
	if err != nil {
		return nil, err
	}
	if err := db.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	drift, err := db.SchemaDrift()
	if err != nil {
		// The report refuses nothing, and a report it could not take is said once
		// and is not a reason to stop.
		drift = []string{"schema drift: not checked: " + err.Error()}
	}
	for _, line := range drift {
		log.Printf("store: %s", line)
	}
	db.driftAtBoot = drift
	return db, nil
}

// Ping opens a pool for cfg, pings it with a bounded deadline, and closes it.
// It never migrates and changes nothing: the config page's Test connection, and
// its save of a changed Database section, which refuses a database that does
// not answer and otherwise only writes the file. Nothing swaps a live pool: the
// lane lock and the ETA cache hold the *sql.DB they were built with, so a new
// database applies after a restart.
//
// The probe is bounded: a misconfigured host (typo, stale DNS, firewall)
// surfaces a fast error instead of wedging inside database/sql's pool wait,
// which connect_timeout in the DSN does not reach.
func Ping(cfg *config.DatabaseConfig) error {
	db, err := OpenWithoutMigrate(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), (connectTimeoutSeconds+2)*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping new db: %w", err)
	}
	return nil
}
