package store

// The statement counter, the instrument for a test that holds a path to a
// constant number of queries; a second should not be added beside it.
// The store's pool holds one connection (connectStore), so a path that sends a
// query per style queues every other reader behind it, and the count, not the
// rows, is what an operator feels as a hang; wall time is noise on a loaded
// runner. It counts at the database/sql driver seam: every Exec and Query the
// application sends, direct or prepared, in or out of a transaction, and none
// of what the driver sends itself (a Tx's BEGIN and COMMIT, the DSN's pragmas).
// PIN: TestOpenCounting_CountsEveryStatementPath

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
)

// QueryCounter counts the statements a DB opened by OpenCounting has sent to
// SQLite since the last Reset. Safe for concurrent use.
type QueryCounter struct {
	n atomic.Int64
	q atomic.Int64 // of n, the ones sent as a query (rows back): the reads

	mu    lockcheck.Mutex[lockorder.QueryCount]
	stmts []string // the SQL of each counted statement, for a breakdown by kind

	fault atomic.Pointer[func(query string) error]
}

// SetFault makes fn the counter's fault (nil: none). It is asked before each
// statement is sent and before each commit (query "COMMIT"), on the goroutine
// that sends it: an error fails that statement or commit unsent (a commit
// refused rolls the transaction back), and a panic is the sender's. A test
// kills a pass with it between any two statements, or panics one.
func (c *QueryCounter) SetFault(fn func(query string) error) {
	if fn == nil {
		c.fault.Store(nil)
		return
	}
	c.fault.Store(&fn)
}

// faulted is the fault's answer for query, nil with none set.
func (c *QueryCounter) faulted(query string) error {
	if fn := c.fault.Load(); fn != nil {
		return (*fn)(query)
	}
	return nil
}

// statementObserver, when set, sees every statement a counting store sends,
// on the goroutine that sent it. Its setter, SetStatementObserver, is in a
// sim-tagged file (query_count_observe_sim.go); the variable is here so the
// untagged package keeps its file set, and a production binary its bytes.
var statementObserver atomic.Pointer[func(query string)]

// record counts one statement and keeps its text, and returns the fault's
// answer for it (SetFault): an error is the statement's, unsent.
func (c *QueryCounter) record(query string) error {
	if fn := statementObserver.Load(); fn != nil {
		(*fn)(query)
	}
	c.mu.Lock()
	c.n.Add(1)
	c.stmts = append(c.stmts, query)
	c.mu.Unlock()
	return c.faulted(query)
}

// Statements returns the SQL of every statement counted since the last Reset,
// in order. It is what a budget breaks down by statement kind and table; the
// count is still Count.
func (c *QueryCounter) Statements() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.stmts...)
}

// Count returns the statements issued since the last Reset (or open).
func (c *QueryCounter) Count() int64 { return c.n.Load() }

// Reads returns the statements of Count that were sent as queries. The split
// is by how a statement was sent, not by what its SQL says: an INSERT ...
// RETURNING sent through Query counts as a read, and a query holds the one
// connection until its rows are drained.
func (c *QueryCounter) Reads() int64 { return c.q.Load() }

// Writes returns the statements of Count sent as an Exec: Count less Reads.
func (c *QueryCounter) Writes() int64 { return c.n.Load() - c.q.Load() }

// Reset zeroes the count. Call it after fixture seeding and before the call
// under test, so the count is the call's and not the setup's.
func (c *QueryCounter) Reset() {
	c.mu.Lock()
	c.n.Store(0)
	c.q.Store(0)
	c.stmts = nil
	c.mu.Unlock()
}

// Drain returns the statements counted since the last Reset or Drain and zeroes
// the count, under one lock, so a periodic reader loses none in between.
func (c *QueryCounter) Drain() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.stmts
	c.n.Store(0)
	c.q.Store(0)
	c.stmts = nil
	return out
}

// OpenCounting is Open with every statement counted: the same sequence
// (openStore), each connection, the read-only decision's included, reached
// through a counting driver.Connector instead of the registered "sqlite" name.
// It opens test fixtures and the sim build's own database (openDatabase,
// cmd/shingoedge/sim_statements.go), so it migrates; production opens use Open.
// It is exported from an untagged file on purpose: tests in other packages
// call it, so export_test.go cannot hold it; it opens through openStore and
// connector, so a sub-package could not without exporting them; and a build
// tag would take the budget pins out of the gate.
func OpenCounting(path string) (*DB, *QueryCounter, error) {
	// The registered modernc driver, reached through database/sql so this file
	// does not depend on the driver package's constructor staying exported.
	// sql.Open does not connect; it only resolves the name.
	probe, err := sql.Open("sqlite", "")
	if err != nil {
		return nil, nil, fmt.Errorf("open counting db: resolve driver: %w", err)
	}
	drv := probe.Driver()
	_ = probe.Close()

	counter := &QueryCounter{}
	db, err := openStore(path, func(dsn string) (*sql.DB, error) {
		return sql.OpenDB(&countingConnector{drv: drv, dsn: dsn, counter: counter}), nil
	})
	if err != nil {
		return nil, nil, err
	}
	counter.Reset()
	return db, counter, nil
}

// countingConnector opens connections through the wrapped driver and hands
// back conns that count.
type countingConnector struct {
	drv     driver.Driver
	dsn     string
	counter *QueryCounter
}

func (cc *countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := cc.drv.Open(cc.dsn)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: conn, counter: cc.counter}, nil
}

func (cc *countingConnector) Driver() driver.Driver { return cc.drv }

// countingConn implements every optional driver interface database/sql probes
// for, delegating to the wrapped conn when it implements the same one. The
// wrapper has to declare them: database/sql decides by type assertion on the
// conn it is handed, and a wrapper that only embeds driver.Conn would push
// every Query through Prepare, which is a different code path from the one
// production runs.
type countingConn struct {
	driver.Conn
	counter *QueryCounter
}

var (
	_ driver.ConnBeginTx        = (*countingConn)(nil)
	_ driver.ConnPrepareContext = (*countingConn)(nil)
	_ driver.ExecerContext      = (*countingConn)(nil)
	_ driver.QueryerContext     = (*countingConn)(nil)
	_ driver.Pinger             = (*countingConn)(nil)
	_ driver.SessionResetter    = (*countingConn)(nil)
	_ driver.Validator          = (*countingConn)(nil)
)

func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	var (
		tx  driver.Tx
		err error
	)
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err = b.BeginTx(ctx, opts)
	} else {
		tx, err = c.Conn.Begin() //nolint:staticcheck // fallback path for drivers without ConnBeginTx
	}
	if err != nil {
		return nil, err
	}
	return &countingTx{Tx: tx, counter: c.counter}, nil
}

// countingTx asks the counter's fault before it commits (SetFault).
type countingTx struct {
	driver.Tx
	counter *QueryCounter
}

func (t *countingTx) Commit() error {
	if err := t.counter.faulted("COMMIT"); err != nil {
		_ = t.Tx.Rollback()
		return err
	}
	return t.Tx.Commit()
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	s, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: s, counter: c.counter, query: query}, nil
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var (
		s   driver.Stmt
		err error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		s, err = p.PrepareContext(ctx, query)
	} else {
		s, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: s, counter: c.counter, query: query}, nil
}

func (c *countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip // database/sql falls back to Prepare, counted there
	}
	if err := c.counter.record(query); err != nil {
		return nil, err
	}
	return e.ExecContext(ctx, query, args)
}

func (c *countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	c.counter.q.Add(1)
	if err := c.counter.record(query); err != nil {
		return nil, err
	}
	return q.QueryContext(ctx, query, args)
}

func (c *countingConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *countingConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *countingConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// countingStmt counts each execution of a prepared statement.
type countingStmt struct {
	driver.Stmt
	counter *QueryCounter
	query   string
}

var (
	_ driver.StmtExecContext  = (*countingStmt)(nil)
	_ driver.StmtQueryContext = (*countingStmt)(nil)
)

func (s *countingStmt) Exec(args []driver.Value) (driver.Result, error) {
	if err := s.counter.record(s.query); err != nil {
		return nil, err
	}
	return s.Stmt.Exec(args) //nolint:staticcheck // fallback path for drivers without StmtExecContext
}

func (s *countingStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.counter.q.Add(1)
	if err := s.counter.record(s.query); err != nil {
		return nil, err
	}
	return s.Stmt.Query(args) //nolint:staticcheck // fallback path for drivers without StmtQueryContext
}

func (s *countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.counter.record(s.query); err != nil {
		return nil, err
	}
	if e, ok := s.Stmt.(driver.StmtExecContext); ok {
		return e.ExecContext(ctx, args)
	}
	return s.Stmt.Exec(namedToValues(args)) //nolint:staticcheck // fallback path
}

func (s *countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.counter.q.Add(1)
	if err := s.counter.record(s.query); err != nil {
		return nil, err
	}
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return q.QueryContext(ctx, args)
	}
	return s.Stmt.Query(namedToValues(args)) //nolint:staticcheck // fallback path
}

func namedToValues(args []driver.NamedValue) []driver.Value {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return vals
}
