package fault_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"shingocore/internal/fault"
)

// TestOf_EachFault pins whose fault each error is, wrapped as a caller wraps
// it. The SQLSTATEs are one of each class the rule names and the ones its
// classes would misplace; TestOf_WhatThePostgresDriverAnswers asks the driver
// for the errors themselves.
func TestOf_EachFault(t *testing.T) {
	t.Parallel()
	pg := func(code string) error { return &pgconn.PgError{Code: code, Message: "as Postgres said it"} }
	_, unread := new(struct{ N int }), json.Unmarshal([]byte(`{"N":"x"}`), new(struct{ N int }))
	for _, c := range []struct {
		name string
		err  error
		want fault.Whose
	}{
		{"no error", nil, fault.None},

		{"bad data", pg("22P02"), fault.Row},
		{"a broken constraint", pg("23505"), fault.Row},
		{"more than one row where one was asked for", pg("21000"), fault.Row},
		{"a value too large", pg("54000"), fault.Row},
		{"a rule raised in the database", pg("P0001"), fault.Row},
		{"a body of the wrong shape", unread, fault.Row},
		{"an error of Core's own", errors.New("no such part"), fault.Row},
		{"a read that needed a row and found none", sql.ErrNoRows, fault.Row},

		{"a column missing", pg("42703"), fault.Page},
		{"a table missing", pg("42P01"), fault.Page},
		{"the disk full", pg("53100"), fault.Page},
		{"a database that takes no writes", pg("25006"), fault.Page},
		{"a statement after the one that failed", pg("25P02"), fault.Page},
		{"a password refused", pg("28P01"), fault.Page},
		{"an internal error of Postgres", pg("XX000"), fault.Page},
		{"a code Postgres does not have", pg(""), fault.Page},

		{"the connection lost, as Postgres says it", pg("08006"), fault.Connection},
		{"a deadlock", pg("40P01"), fault.Connection},
		{"a serialization failure", pg("40001"), fault.Connection},
		{"a statement timeout", pg("57014"), fault.Connection},
		{"a shutdown", pg("57P01"), fault.Connection},
		{"a lock timeout", pg("55P03"), fault.Connection},
		{"a session ended for standing idle in its transaction", pg("25P03"), fault.Connection},
		{"too many connections", pg("53300"), fault.Connection},
		{"the driver's bad connection", driver.ErrBadConn, fault.Connection},
		{"a closed pool connection", sql.ErrConnDone, fault.Connection},
		{"a transaction already ended", sql.ErrTxDone, fault.Connection},
		{"the socket closed mid-answer", io.ErrUnexpectedEOF, fault.Connection},
		{"the connection closed after the request was sent", pgconn.ErrConnClosed, fault.Connection},
		{"a deadline", context.DeadlineExceeded, fault.Connection},
		{"a connection refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, fault.Connection},
	} {
		err := c.err
		if err != nil {
			err = fmt.Errorf("store the row: %w", fmt.Errorf("insert: %w", err))
		}
		if got := fault.Of(err); got != c.want {
			t.Errorf("%s: Of(%v) = %s, want %s", c.name, err, got, c.want)
		}
	}
}

// TestRecovered_APanicIsAFaultWithItsStack pins a recovered panic: the row's
// fault with what was panicked with in its sentence and the stack where it was,
// the connection's where it was panicked with the connection's own error, and
// no error where nothing was.
func TestRecovered_APanicIsAFaultWithItsStack(t *testing.T) {
	t.Parallel()
	run := func(f func()) (err error) {
		defer func() { err = fault.Recovered(recover()) }()
		f()
		return nil
	}
	var none []int
	for _, c := range []struct {
		name string
		f    func()
		want fault.Whose
		says string
	}{
		{"nothing panicked", func() {}, fault.None, ""},
		{"an index out of range", func() { _ = none[3] }, fault.Row,
			"panic: runtime error: index out of range [3] with length 0"},
		{"a sentence", func() { panic("no arm for this kind") }, fault.Row, "panic: no arm for this kind"},
		{"the connection's error", func() { panic(driver.ErrBadConn) }, fault.Connection, "panic: driver: bad connection"},
	} {
		err := run(c.f)
		if got := fault.Of(err); got != c.want {
			t.Errorf("%s: Of = %s, want %s", c.name, got, c.want)
		}
		if err == nil {
			continue
		}
		var p *fault.Panic
		if !errors.As(err, &p) || p.Error() != c.says || len(p.Stack) == 0 {
			t.Errorf("%s: recovered %q (stack %d bytes), want %q with its stack", c.name, err, len(p.Stack), c.says)
		}
	}
}
