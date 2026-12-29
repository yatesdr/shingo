//go:build docker

package fault_test

import (
	"database/sql"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/fault"
	"shingocore/internal/testdb"
)

// TestOf_WhatThePostgresDriverAnswers pins the rule on the errors a real
// Postgres and the driver answer, each made inside a transaction as the log's
// apply and a door make theirs: a backend that is gone answers no SQLSTATE at
// all, so only the driver can say what it was. A session the server ended for
// standing idle in its transaction is found out at the next statement or at the
// commit, whichever comes first, and is the connection's fault: on Linux the
// driver reads Postgres's own last word (25P03), on Windows a broken socket.
func TestOf_WhatThePostgresDriverAnswers(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		testutil.MustNoErr(t, err, q)
	}
	exec(`CREATE TABLE fault_probe (id bigint PRIMARY KEY, n smallint CHECK (n < 100))`)
	exec(`INSERT INTO fault_probe VALUES (1, 1)`)
	exec(`CREATE FUNCTION fault_probe_refuses() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.id = 7 THEN RAISE EXCEPTION 'no sevens'; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER fault_probe_refuses BEFORE INSERT ON fault_probe FOR EACH ROW EXECUTE FUNCTION fault_probe_refuses()`)
	exec1 := func(q string) func(*sql.Tx) error {
		return func(tx *sql.Tx) error { _, err := tx.Exec(q); return err }
	}
	idled := func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO fault_probe VALUES (3, 1)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`SET LOCAL idle_in_transaction_session_timeout = 50`); err != nil {
			return err
		}
		time.Sleep(500 * time.Millisecond)
		return nil
	}
	for _, c := range []struct {
		name string
		do   func(*sql.Tx) error
		want fault.Whose
	}{
		{"a number that does not fit", exec1(`INSERT INTO fault_probe VALUES (2, 1e9)`), fault.Row},
		{"a key held already", exec1(`INSERT INTO fault_probe VALUES (1, 1)`), fault.Row},
		{"a check broken", exec1(`INSERT INTO fault_probe VALUES (2, 100)`), fault.Row},
		{"a trigger's refusal", exec1(`INSERT INTO fault_probe VALUES (7, 1)`), fault.Row},
		{"a value Go cannot take", func(tx *sql.Tx) error {
			var n int64
			return tx.QueryRow(`SELECT NULL::bigint`).Scan(&n)
		}, fault.Row},
		{"a column that is not there", exec1(`INSERT INTO fault_probe (id, gone) VALUES (2, 1)`), fault.Page},
		{"a transaction that may not write", func(tx *sql.Tx) error {
			if _, err := tx.Exec(`SET TRANSACTION READ ONLY`); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO fault_probe VALUES (2, 1)`)
			return err
		}, fault.Page},
		{"a statement that takes too long", func(tx *sql.Tx) error {
			if _, err := tx.Exec(`SET LOCAL statement_timeout = 20`); err != nil {
				return err
			}
			_, err := tx.Exec(`SELECT pg_sleep(5)`)
			return err
		}, fault.Connection},
		{"a wait for a lock that takes too long", func(tx *sql.Tx) error {
			other, err := db.Begin()
			if err != nil {
				return err
			}
			defer other.Rollback()
			for _, x := range []*sql.Tx{other, tx} {
				if _, err := x.Exec(`SET LOCAL lock_timeout = 50`); err != nil {
					return err
				}
				if _, err = x.Exec(`UPDATE fault_probe SET n = n WHERE id = 1`); err != nil {
					return err
				}
			}
			return nil
		}, fault.Connection},
		{"the server ended the idle session, at the next statement", func(tx *sql.Tx) error {
			if err := idled(tx); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO fault_probe VALUES (4, 1)`)
			return err
		}, fault.Connection},
		{"the server ended the idle session, at the statement after that", func(tx *sql.Tx) error {
			if err := idled(tx); err != nil {
				return err
			}
			_, first := tx.Exec(`INSERT INTO fault_probe VALUES (4, 1)`)
			_, err := tx.Exec(`INSERT INTO fault_probe VALUES (4, 1)`)
			t.Logf("the session ended: %v, then %v", first, err)
			return err
		}, fault.Connection},
		{"the server ended the idle session, at the commit", func(tx *sql.Tx) error {
			if err := idled(tx); err != nil {
				return err
			}
			return tx.Commit()
		}, fault.Connection},
		{"the backend ended", func(tx *sql.Tx) error {
			var pid int64
			if err := tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			exec(`SELECT pg_terminate_backend($1)`, pid)
			_, err := tx.Exec(`INSERT INTO fault_probe VALUES (2, 1)`)
			return err
		}, fault.Connection},
		{"the next statement on it", func(tx *sql.Tx) error {
			_, first := tx.Exec(`SELECT pg_terminate_backend(pg_backend_pid())`)
			_, err := tx.Exec(`INSERT INTO fault_probe VALUES (2, 1)`)
			t.Logf("the backend ended: %v, then %v", first, err)
			return err
		}, fault.Connection},
	} {
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, "begin")
		err = c.do(tx)
		t.Logf("%s: %T %v", c.name, err, err)
		if got := fault.Of(err); got != c.want {
			t.Errorf("%s: Of(%T %v) = %s, want %s", c.name, err, err, got, c.want)
		}
		if rerr := tx.Rollback(); rerr != nil {
			t.Logf("%s: rolled back: %v", c.name, rerr)
		}
	}
	var left int
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM fault_probe WHERE id > 1`).Scan(&left), "count the rows")
	if left != 0 {
		t.Errorf("%d rows of a transaction that failed are there", left)
	}
}
