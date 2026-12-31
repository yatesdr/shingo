package footprint

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
	"time"
)

// cutShort is a database whose every query answers two rows and then, with err
// set, fails: what a statement timeout or a lost connection does to a long read.
type cutShort struct {
	row []driver.Value
	err error
}

func (c cutShort) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c cutShort) Driver() driver.Driver                        { return nil }
func (c cutShort) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (c cutShort) Begin() (driver.Tx, error)                    { return nil, errors.New("not used") }
func (c cutShort) Close() error                                 { return nil }
func (c cutShort) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &cutShortRows{cutShort: c}, nil
}

type cutShortRows struct {
	cutShort
	n int
}

func (r *cutShortRows) Columns() []string { return make([]string, len(r.row)) }
func (r *cutShortRows) Next(dest []driver.Value) error {
	if r.n == 2 {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	r.n++
	copy(dest, r.row)
	return nil
}

// TestSeries_AReadCutShortIsEmpty: the page's trend lines are best effort, and a
// read that fails part way is a failed one. Drawn from the rows that came, it is
// a curve that stops, which nothing on the page tells from a real one.
func TestSeries_AReadCutShortIsEmpty(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		row  []driver.Value
		read func(*sql.DB) int
		want int // points of a whole read
	}{
		"growth curve": {[]driver.Value{day, int64(3)}, func(db *sql.DB) int { return len(cumulativeDaily(db, "q", 30)) }, 2},
		"bins by day":  {[]driver.Value{day, int64(3), int64(1), int64(4)}, func(db *sql.DB) int { return len(binsOccupancyDaily(db, time.UTC, 30)) }, 2},
		"loads by day": {[]driver.Value{"2026-06-11", int64(3)}, func(db *sql.DB) int { return len(dayCounts(db, "q")) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, fail := range []error{nil, errors.New("canceling statement due to statement timeout")} {
				db := sql.OpenDB(cutShort{c.row, fail})
				defer db.Close()
				want := c.want
				if fail != nil {
					want = 0
				}
				if got := c.read(db); got != want {
					t.Errorf("read ending with %v: %d points, want %d", fail, got, want)
				}
			}
		})
	}
}
