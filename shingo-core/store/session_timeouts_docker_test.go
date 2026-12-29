//go:build docker

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// The DSN's timeouts are asserted as session values a real server enforces,
// not as substrings of the connection string: a setting that is set but not
// honoured reads as coverage. The tests go through testdb.Open, which calls
// store.OpenWithoutMigrate → openPgx → pgxConnConfig → dsn(), the production
// path. The Edge once ran for months with SQLite pragmas its driver ignored
// while every DSN-string test passed.

// TestSessionTimeouts_AreHonouredByPostgres reads the timeouts back out of
// a real server. current_setting is what the backend will actually enforce.
func TestSessionTimeouts_AreHonouredByPostgres(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	for _, tc := range []struct{ setting, want string }{
		{"lock_timeout", "3s"},
		{"statement_timeout", "30s"},
		{"idle_in_transaction_session_timeout", "10s"},
	} {
		var got string
		if err := db.QueryRow(`SELECT current_setting($1)`, tc.setting).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", tc.setting, err)
		}
		if got != tc.want {
			t.Errorf("%s = %q, want %q — the DSN carries it but the session does not",
				tc.setting, got, tc.want)
		}
	}
}

// TestSessionSettings_JITIsOff reads jit back out of a real server: off, so no
// statement of Core's is compiled on a guessed cost (pgxConnConfig).
func TestSessionSettings_JITIsOff(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	var got string
	testutil.MustNoErr(t, db.QueryRow(`SELECT current_setting('jit')`).Scan(&got), "read jit")
	if got != "off" {
		t.Errorf("jit = %q, want off: pgxConnConfig sets it but the session does not", got)
	}
}

// TestSessionTimeouts_LockWaitAbortsAsLockTimeout pins that a wait for a lock
// aborts at lock_timeout (55P03, within 1s to 15s) rather than at
// statement_timeout (57014, 30s). LOCK TABLE ... IN ACCESS EXCLUSIVE MODE takes
// the lock an ALTER TABLE takes, with no schema change to roll back. Asserting
// only "it failed" would pass with lock_timeout absent.
//
// Scar: with no lock_timeout, a waiter for ACCESS EXCLUSIVE on `orders` aborted
// after 29.9997793s as 57014 against a real Postgres 16: a migration at boot
// meeting an open transaction failed Core's start slowly, named no cause, and
// queued every other client of the shared database behind it meanwhile.
func TestSessionTimeouts_LockWaitAbortsAsLockTimeout(t *testing.T) {
	// Parallel. The table lock is on this test's own clone (testdb.Open), which
	// no other test opens, and the lock_timeout that ends the wait is the
	// server's; the elapsed bounds below (1 s and 15 s around 3 s) leave twelve
	// seconds for a loaded machine.
	t.Parallel()
	db := testdb.Open(t)
	ctx := context.Background()

	// A dedicated connection so the blocking transaction cannot be handed the
	// same backend as the waiter below.
	blocker, err := db.Conn(ctx)
	testutil.MustNoErr(t, err, "dedicated conn for blocker")
	defer blocker.Close()

	held, err := blocker.BeginTx(ctx, nil)
	testutil.MustNoErr(t, err, "begin blocker tx")
	defer held.Rollback()
	if _, err := held.ExecContext(ctx, `LOCK TABLE orders IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("blocker LOCK TABLE: %v", err)
	}

	waiter, err := db.Begin()
	testutil.MustNoErr(t, err, "begin waiter tx")
	defer waiter.Rollback()

	start := time.Now()
	_, err = waiter.Exec(`LOCK TABLE orders IN ACCESS EXCLUSIVE MODE`)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("waiter acquired ACCESS EXCLUSIVE while the blocker held it — "+
			"impossible unless the blocker's lock was released (elapsed %s)", elapsed)
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("waiter error is not a *pgconn.PgError: %T %v", err, err)
	}
	if pgErr.Code != "55P03" {
		t.Fatalf("waiter aborted with SQLSTATE %s (%q) after %s, want 55P03 lock_not_available.\n"+
			"57014 means statement_timeout fired instead, i.e. lock_timeout is not in force.",
			pgErr.Code, pgErr.Message, elapsed)
	}

	// Bounds, not an equality: the assertion is "it aborted at lock_timeout's
	// bound, not statement_timeout's". 1s floor catches a lock_timeout so short
	// it would abort ordinary contention; 15s ceiling is half of
	// statement_timeout, so nothing between the two can be confused.
	if elapsed < time.Second {
		t.Errorf("aborted after %s — under 1s, so lock_timeout is far shorter than intended", elapsed)
	}
	if elapsed > 15*time.Second {
		t.Errorf("aborted after %s — that is statement_timeout territory, not lock_timeout's", elapsed)
	}

	// The blockade is what the 3s is for: while the blocker holds ACCESS
	// EXCLUSIVE, a plain SELECT cannot run either, and fails at lock_timeout
	// with the same 55P03 rather than hanging for 30s.
	var blocked int64
	if err := db.QueryRow(`SELECT count(*) FROM orders`).Scan(&blocked); err == nil {
		t.Error("SELECT succeeded while ACCESS EXCLUSIVE was held — the blocker did not hold its lock")
	} else {
		var readErr *pgconn.PgError
		if !errors.As(err, &readErr) || readErr.Code != "55P03" {
			t.Errorf("blocked SELECT failed with %v, want 55P03 lock_not_available", err)
		}
	}

	// Released, the same read works. Nothing about the aborted waiter is
	// sticky: no schema changed, no transaction is left holding anything.
	testutil.MustNoErr(t, held.Rollback(), "release blocker")
	if err := db.QueryRow(`SELECT count(*) FROM orders`).Scan(&blocked); err != nil {
		t.Errorf("orders not readable after the blocker released: %v", err)
	}
}
