package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpen_AppliesConnectionPragmas pins the pragmas Open's DSN sets by their
// values on the open store, never by the DSN's text: journal_mode WAL,
// busy_timeout 5000, and foreign_keys off.
//
// Scar: the DSN carried mattn/go-sqlite3's spelling (`_journal_mode=WAL`,
// `_busy_timeout=5000`, `_foreign_keys=on`), which modernc.org/sqlite drops
// without a word: every Edge ran on a rollback journal, with no busy timeout
// and no foreign keys, while the code read otherwise. Enforcement, tried on a
// plant's file, refused writes over stale clauses (v60 repairs them), a NO
// ACTION key on style deletes (now CASCADE) and orphan rows (v64 sweeps them).
func TestOpen_AppliesConnectionPragmas(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "edge.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want wal (DSN pragma syntax is driver-specific and fails silently when wrong)", journalMode)
	}

	var busyTimeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("read busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}

	// foreign_keys is asserted off, by value, and this want is the switch: the
	// flip is a one-word DSN edit (TestOpen_ForeignKeyEnforcementIsOneDSNWordAway)
	// that review cannot see and a plant would meet as failing writes, so
	// changing the want is the decision, and its message travels with it.
	var foreignKeys int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if foreignKeys != 0 {
		t.Errorf("foreign_keys = %d, want 0 until RUNBOOK-0.5-edge-fk-repair's data plan has been "+
			"RUN at each plant and every Edge has passed v60, whose rebuilds refuse to run with "+
			"enforcement on. The code-side gates (counter_snapshots CASCADE, the dangling clauses) "+
			"are closed; what is left is the orphan rows on the plants' disks, which no commit "+
			"can fix.", foreignKeys)
	}
}

// TestOpen_ForeignKeyEnforcementIsOneDSNWordAway pins which DSN spelling sets
// foreign_keys on modernc.org/sqlite, by the pragma's value: `_pragma=` does,
// mattn/go-sqlite3's `_foreign_keys=on` is accepted and ignored, and nothing
// set is off. When the want in TestOpen_AppliesConnectionPragmas changes, the
// DSN edit that goes with it is the one that works.
func TestOpen_ForeignKeyEnforcementIsOneDSNWordAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edge.db")

	for _, tc := range []struct {
		name string
		dsn  string
		want int
	}{
		{"modernc _pragma spelling — the one that works",
			"file:" + path + "?_pragma=foreign_keys(1)", 1},
		{"mattn _foreign_keys spelling — accepted and IGNORED",
			"file:" + path + "?_foreign_keys=on", 0},
		{"nothing set — today, and SQLite's default",
			"file:" + path, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := sql.Open("sqlite", tc.dsn)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer raw.Close()
			var got int
			if err := raw.QueryRow("PRAGMA foreign_keys").Scan(&got); err != nil {
				t.Fatalf("read foreign_keys: %v", err)
			}
			if got != tc.want {
				t.Errorf("foreign_keys = %d, want %d for DSN %q", got, tc.want, tc.dsn)
			}
		})
	}
}

// TestOpen_ForeignKeyPragmaInsideTransactionIsANoOp pins why the pragma
// belongs on the DSN and not in a post-open Exec: PRAGMA foreign_keys is a
// no-op inside a transaction, and it is per connection, so on a pooled *sql.DB
// it would reach whichever connection served the Exec. The store's pool of one
// (connectStore) hides the second today, so the test pins the mechanism.
func TestOpen_ForeignKeyPragmaInsideTransactionIsANoOp(t *testing.T) {
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "edge.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer raw.Close()

	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("exec pragma in tx: %v", err)
	}
	var inTx int
	if err := tx.QueryRow("PRAGMA foreign_keys").Scan(&inTx); err != nil {
		t.Fatalf("read in tx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if inTx != 0 {
		t.Errorf("PRAGMA foreign_keys = ON inside a transaction took (reads %d) — "+
			"if the driver's behaviour has changed, the argument in store.Open for "+
			"setting this on the DSN needs rechecking, not this test relaxing", inTx)
	}
}
