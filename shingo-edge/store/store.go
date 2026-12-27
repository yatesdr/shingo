// Package store is the Edge's SQLite database. Open brings a file to this
// build's schema, or refuses it and changes nothing, and returns a *DB held to
// one connection, whose methods are the doors the engine, the services and the
// web layer read and write through. Each aggregate's queries live in a
// sub-package (store/orders, store/processes, ...) as functions over *sql.DB,
// and most *DB methods delegate to them.
package store

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DB is the Edge's SQLite database: a *sql.DB held to one connection
// (connectStore), and the file it was opened from.
//
// New persistence logic should go in a store/<aggregate> sub-package as a
// function over *sql.DB, and cross-aggregate orchestration in
// shingoedge/service: this receiver should take no new methods, and its
// delegates retire as their callers move to the sub-packages.
type DB struct {
	*sql.DB
	// path is the file this DB was opened from, so SnapshotTo can open a
	// connection of its own to it.
	path string

	// driftAtBoot is verifySchema's report (DriftAtBoot). Written once, before
	// the DB is handed out.
	driftAtBoot []string
}

// dsnFor is the DSN of a store's read-write connections (connectStore,
// SnapshotTo), so a counting store opens with production's pragmas. The
// start's read-only check and its journal roll-back open their own
// (openReadOnly, settleJournal). The foreign_keys pragma is absent on purpose:
// see Open.
func dsnFor(path string) string {
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path)
}

// Transaction runs fn in one SQLite transaction: it commits when fn returns
// nil and rolls back on an error or a panic, which it re-raises. fn should use
// tx alone: the pool's one connection (connectStore) is the transaction's
// until it ends, so a db call inside fn, a nested Transaction included, waits
// for it forever.
func (db *DB) Transaction(fn func(*sql.Tx) error) (err error) {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Open opens (or creates) a SQLite database as an Edge's start does: it
// decides on the file reading alone (checkFile; a refusal changes nothing),
// brings it to this build's schema, holds it to the baseline (verifySchema),
// and runs the one startup step (clearEndedOrderPointers).
//
// Its DSN (dsnFor) sets journal_mode WAL, for many small commits on an SD
// card, and busy_timeout 5000, so another process's reader waits on a lock
// instead of failing. foreign_keys stays off, SQLite's default: v60's rebuilds
// refuse to run with it on (v60Up), and turning it on is a decision, made by
// changing the want of the test that asserts each pragma's value.
// PIN: TestOpen_AppliesConnectionPragmas
func Open(path string) (*DB, error) {
	return openStore(path, connectSQLite)
}

// openStore is Open over a connector, so OpenCounting opens exactly as
// production does.
func openStore(path string, connect connector) (*DB, error) {
	if err := settleJournal(path, connect); err != nil {
		return nil, fmt.Errorf("open db: roll back the journal a crash left: %w", err)
	}
	cur, err := checkFile(path, connect)
	if err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	db, err := connectStore(path, connect)
	if err != nil {
		return nil, err
	}
	if err := db.migrate(cur == 0); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := db.verifySchema(); err != nil {
		db.Close()
		return nil, err
	}
	db.clearEndedOrderPointers()
	return db, nil
}

// connectStore opens path with the store's DSN, held to one connection.
func connectStore(path string, connect connector) (*DB, error) {
	sqlDB, err := connect(dsnFor(path))
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return &DB{DB: sqlDB, path: path}, nil
}

// OpenMigrated opens a database that is ALREADY at this build's schema and
// skips the decision, the migrations and the startup step. verifySchema still
// runs: it is the assert that every table and column this build ships is
// present, so a file that is not actually migrated fails loudly instead of
// behaving subtly wrong.
//
// For test fixtures copied from a pre-migrated template. Production opens must
// use Open.
func OpenMigrated(path string) (*DB, error) {
	db, err := connectStore(path, connectSQLite)
	if err != nil {
		return nil, err
	}
	if err := db.verifySchema(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// SnapshotTo writes a consistent copy of the database to dest (VACUUM INTO) on
// a connection of its own: the store's pool holds one connection
// (connectStore), and a whole-file copy on it would queue every station read
// behind it for as long as the copy takes. WAL lets the second connection read
// a consistent snapshot without blocking writers. A DB with no path copies on
// the shared connection; connectStore sets one on every DB it opens.
func (db *DB) SnapshotTo(dest string) error {
	if db.path == "" {
		_, err := db.Exec("VACUUM INTO '" + strings.ReplaceAll(dest, "'", "''") + "'")
		return err
	}
	side, err := sql.Open("sqlite", dsnFor(db.path))
	if err != nil {
		return fmt.Errorf("open snapshot connection: %w", err)
	}
	defer side.Close()
	side.SetMaxOpenConns(1)
	if _, err := side.Exec("VACUUM INTO '" + strings.ReplaceAll(dest, "'", "''") + "'"); err != nil {
		return fmt.Errorf("sqlite vacuum into: %w", err)
	}
	return nil
}

// CheckpointWAL runs PRAGMA wal_checkpoint(TRUNCATE) to flush the
// write-ahead log back into the main database file and reclaim
// disk space. Without periodic checkpoints the WAL can grow large
// under sustained writes on SD-card storage.
func (db *DB) CheckpointWAL() error {
	_, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// VacuumFreeFraction is the share of the file that must be free pages before
// VacuumIfFragmented rebuilds it. auto_vacuum is NONE (nothing sets it), so a
// DELETE returns pages to the freelist and the file keeps its size. The first
// purge of a long backlog frees a large share of the file and a steady-state
// pass a fraction of a percent; a threshold between the two fires once after
// such a purge and then stops, with no "done" flag to carry across restarts,
// and still catches a file that fragments later.
// PIN: TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt
const VacuumFreeFraction = 0.20

// VacuumIfFragmented rebuilds the database when free pages reach minFreeFraction of
// the file (callers pass VacuumFreeFraction) and stopped says that no line of the
// station is running (engine.LinesStopped), and reports whether it did. It reclaims
// the disk a DELETE only returned to SQLite's freelist. VACUUM copies the whole file:
// it needs free disk equal to the database's size, and holds the one connection
// throughout, so a tap or a stroke waits for all of it. A pass that finds a line
// running leaves the file for the next one: the free pages are used again meanwhile.
// It logs both, with the file's size and how long a rebuild took.
// PIN: TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt, TestLinesStopped_TheStoreIsRebuiltOnlyWithNoLineRunning
func (db *DB) VacuumIfFragmented(minFreeFraction float64, stopped func() (bool, error)) (bool, error) {
	var pageCount, freeCount, pageSize int64
	if err := db.QueryRow("PRAGMA page_count").Scan(&pageCount); err != nil {
		return false, fmt.Errorf("page_count: %w", err)
	}
	if err := db.QueryRow("PRAGMA freelist_count").Scan(&freeCount); err != nil {
		return false, fmt.Errorf("freelist_count: %w", err)
	}
	if pageCount <= 0 || float64(freeCount) < minFreeFraction*float64(pageCount) {
		return false, nil
	}
	if err := db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return false, fmt.Errorf("page_size: %w", err)
	}
	mb := func(pages int64) float64 { return float64(pages*pageSize) / 1e6 }
	if ok, err := stopped(); err != nil {
		return false, fmt.Errorf("is a line running: %w", err)
	} else if !ok {
		log.Printf("store: %.1f MB of the database's %.1f MB are free pages; not rebuilt, a line is running or its counter does not read",
			mb(freeCount), mb(pageCount))
		return false, nil
	}
	start := time.Now()
	// VACUUM cannot run inside a transaction; the pool's one connection
	// (connectStore) means no other statement of this process is mid-flight.
	if _, err := db.Exec("VACUUM"); err != nil {
		return false, fmt.Errorf("vacuum: %w", err)
	}
	// In WAL mode VACUUM writes the rebuilt file into the WAL, and the main
	// file keeps its size until a checkpoint moves it across: until then the
	// disk holds both.
	// PIN: TestVacuumIfFragmented_RebuildsOnlyWhenFreeSpaceEarnsIt
	if err := db.CheckpointWAL(); err != nil {
		return true, fmt.Errorf("checkpoint after vacuum: %w", err)
	}
	took, before := time.Since(start), pageCount
	if err := db.QueryRow("PRAGMA page_count").Scan(&pageCount); err != nil {
		return true, fmt.Errorf("page_count after vacuum: %w", err)
	}
	log.Printf("store: rebuilt the database in %s: %.1f MB before, %.1f MB after", took.Round(time.Millisecond), mb(before), mb(pageCount))
	return true, nil
}
