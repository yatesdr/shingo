// Package fault says whose fault an error is: of the one row or request being
// worked on, of the page (Core or its database, whatever is worked on), or of
// the connection. The apply of a station's log (store/stationlog) and Core's
// ask doors read the same answer. It is asked of a fault, not of a finding: a
// caller sorts what it expects to find (sql.ErrNoRows, a refusal of its own)
// before it asks.
package fault

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"

	"github.com/jackc/pgx/v5/pgconn"
)

// Whose is whose fault an error is (Of).
type Whose string

// The answers.
const (
	// None: no error.
	None Whose = "none"
	// Row: the row's or the request's own. The database refused what it
	// carried or what it led to (bad data, a broken constraint, a value too
	// large, a rule raised in the database), or Core's code failed on it (a
	// panic, an error of its own). The same comes back on every try, and what
	// is worked on beside it is untouched.
	Row Whose = "row"
	// Page: Core's or its database's, whatever is worked on: a column missing,
	// the disk full, a database that takes no writes. It lasts until someone
	// mends it, and no row or request is to blame.
	Page Whose = "page"
	// Connection: the connection lost or never had, a clash with another
	// transaction, a timeout. It says nothing of the row or the request, and
	// another try may pass.
	Connection Whose = "connection"
)

// rowClasses are the SQLSTATE classes that refuse what a statement carried or
// what it led to: 21 a cardinality violation, 22 a data exception, 23 a broken
// constraint, 54 a program limit (a value too large, or nested too deep), P0 an
// error raised by the database's own functions and triggers.
var rowClasses = map[string]bool{"21": true, "22": true, "23": true, "54": true, "P0": true}

// connectionClasses are the SQLSTATE classes a further try may pass: 08 a
// connection exception, 40 a transaction rolled back (a deadlock, a
// serialization failure), 57 an operator's hand (a statement timeout, a
// shutdown).
var connectionClasses = map[string]bool{"08": true, "40": true, "57": true}

// connectionCodes are the SQLSTATEs of a clash, a full house or a session the
// server ended whose class is not one of connectionClasses: a lock timeout, an
// object in use, too many connections, a transaction left idle past
// idle_in_transaction_session_timeout.
var connectionCodes = map[string]bool{"55P03": true, "55006": true, "53300": true, "25P03": true}

// Of is whose fault err is. An error Postgres answered is read by its SQLSTATE,
// and one of a class named in neither list is the page's: a loud stop is a
// smaller mistake than a row lost to a fault that was not its own. An error
// Postgres did not answer is the connection's where the driver or the network
// says so, else the row's: Core's code failed on what it was given.
// PIN: TestOf_EachFault, TestOf_WhatThePostgresDriverAnswers
func Of(err error) Whose {
	if err == nil {
		return None
	}
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		class := ""
		if len(pg.Code) == 5 {
			class = pg.Code[:2]
		}
		switch {
		case connectionCodes[pg.Code] || connectionClasses[class]:
			return Connection
		case rowClasses[class]:
			return Row
		}
		return Page
	}
	if lostConnection(err) {
		return Connection
	}
	return Row
}

// lostConnection reports an error of the driver or the network that is not
// Postgres's answer: a connection that could not be opened, was lost or was
// closed, a transaction the driver ended with it, a deadline.
func lostConnection(err error) bool {
	// pgconn.ErrConnClosed by name: SafeToRetry says no to one that came after
	// the request was sent, and it is the connection's fault all the same.
	for _, e := range []error{driver.ErrBadConn, sql.ErrConnDone, sql.ErrTxDone, io.EOF, io.ErrUnexpectedEOF,
		net.ErrClosed, pgconn.ErrConnClosed, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, e) {
			return true
		}
	}
	var (
		connect *pgconn.ConnectError
		network net.Error
	)
	return errors.As(err, &connect) || errors.As(err, &network) || pgconn.SafeToRetry(err)
}

// Panic is a recovered panic as an error (Recovered): what was panicked with,
// and the stack where it was.
type Panic struct {
	Value any
	Stack []byte
}

// Recovered is the error for v, a value recover returned, with the stack of the
// panic: called in the deferred function that recovered it. nil for a nil v.
//
//	defer func() {
//		if p := fault.Recovered(recover()); p != nil {
//			err = p
//		}
//	}()
//
// The message reader unwinds a handler with a panic of its own when Core stops
// (messaging.Client.Hold): code that recovers around a handler that may hold a
// message panics with that value again.
func Recovered(v any) error {
	if v == nil {
		return nil
	}
	return &Panic{Value: v, Stack: debug.Stack()}
}

func (p *Panic) Error() string { return fmt.Sprintf("panic: %v", p.Value) }

// Unwrap is the error the code panicked with, nil where it panicked with none:
// a panic with the connection's error is the connection's fault.
func (p *Panic) Unwrap() error {
	err, _ := p.Value.(error)
	return err
}
