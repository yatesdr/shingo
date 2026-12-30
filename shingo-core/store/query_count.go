package store

// query_count.go is the instrument for Core tests that pin "this path issues a
// constant number of statements": recompute paths with very different budgets
// (a 300 ms debounce, a two-minute pass) share one BuildInputs, so a query added
// for one lands on the other unseen by any behaviour test. It counts at pgx's
// QueryTracer seam: once per statement sent as a query, BEGIN and COMMIT or
// ROLLBACK included (a one-INSERT transaction counts 3,
// messaging.TestLinesideReport_StatementsPerEnvelope), not Parse or Describe.
// Test fixtures only; production opens use Open. It is exported, untagged, in
// package store, because pins in other packages use it and it must open the
// database exactly as production does (pgxConnConfig, the pool defaults).

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"shingo/protocol/lockcheck"
	"shingocore/config"
	"shingocore/internal/lockorder"
)

// QueryCounter counts the statements a DB opened by OpenCounting has sent to
// Postgres since the last Reset. Safe for concurrent use — the recompute paths
// this instruments run off timers and event goroutines.
type QueryCounter struct {
	n atomic.Int64

	mu    lockcheck.Mutex[lockorder.QueryCount]
	stmts []string              // the SQL of each counted statement, for a breakdown by kind
	fails func(sql string) bool // which statements are not sent (FailWhen)
}

// FailWhen has every statement of the caller's goroutine that pick takes fail
// unsent, as one does whose connection is lost; nil ends it. Every other
// goroutine's is sent, and pick is not asked of it. database/sql asks again, on
// another connection, for one that is in no transaction: pick should answer the
// same each time.
func (c *QueryCounter) FailWhen(pick func(sql string) bool) {
	var fails func(sql string) bool
	if mine := goroutineID(); pick != nil {
		fails = func(sql string) bool { return goroutineID() == mine && pick(sql) }
	}
	c.mu.Lock()
	c.fails = fails
	c.mu.Unlock()
}

// goroutineID is the id of the goroutine that calls it, of the first line of its
// stack ("goroutine 7 [running]:").
func goroutineID() string {
	buf := make([]byte, 64)
	return strings.Fields(string(buf[:runtime.Stack(buf, false)]))[1]
}

// unsent is the context a statement FailWhen takes is asked with: over already.
var unsent = func() context.Context {
	ctx, over := context.WithCancel(context.Background())
	over()
	return ctx
}()

// Count returns the statements issued since the last Reset (or open).
func (c *QueryCounter) Count() int64 { return c.n.Load() }

// Reset zeroes the count. Call it after fixture seeding and before the call
// under test, so the count is the call's and not the setup's.
func (c *QueryCounter) Reset() {
	c.mu.Lock()
	c.n.Store(0)
	c.stmts = nil
	c.mu.Unlock()
}

// Statements returns the SQL of every statement counted since the last Reset,
// in the order pgx was handed them. It is what a budget breaks down by
// statement kind and table; the count is still Count.
func (c *QueryCounter) Statements() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.stmts...)
}

var _ pgx.QueryTracer = (*QueryCounter)(nil)

// TraceQueryStart is the count. One call per statement the application hands
// pgx; the context is returned unchanged, because nothing here needs per-query
// state, but for a statement FailWhen takes.
func (c *QueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.n.Add(1)
	c.stmts = append(c.stmts, data.SQL)
	pick := c.fails
	c.mu.Unlock()
	if pick != nil && pick(data.SQL) {
		return unsent
	}
	return ctx
}

// TraceQueryEnd is required by the interface and deliberately does nothing:
// counting at the end would miss a statement that errored, and an errored
// statement is one the database did work for.
func (c *QueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// OpenCounting is OpenWithoutMigrate with every statement counted. Same DSN,
// same UTC session pin, same pool limits — the only difference is the tracer.
// The open sequence should stay in lockstep with OpenWithoutMigrate, or it
// measures something other than production. It does not migrate: the caller
// holds a database cloned from a migrated template.
func OpenCounting(cfg *config.DatabaseConfig) (*DB, *QueryCounter, error) {
	connConfig, err := pgxConnConfig(&cfg.Postgres)
	if err != nil {
		return nil, nil, fmt.Errorf("open counting db: parse dsn: %w", err)
	}
	counter := &QueryCounter{}
	connConfig.Tracer = counter

	sqlDB := sql.OpenDB(stdlib.GetConnector(*connConfig))

	// The same three defaults OpenWithoutMigrate applies. Restated rather than
	// shared because they are four lines and the alternative is a helper whose
	// only job is to be called twice; if they ever grow, they move together or
	// this file stops measuring production.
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

	counter.Reset()
	return &DB{DB: sqlDB}, counter, nil
}
