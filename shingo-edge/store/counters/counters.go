// Package counters holds the Edge's PLC-counter rows: line_counters (a
// process's production counter and its station counters) and hourly_counts (the
// per-poll deltas by UTC hour). A counted read's own row is the station
// log's reading (stationlog.Reading). The root store keeps one-line delegate
// methods on *store.DB.
package counters

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// DBTX is the database or a transaction: the counted poll writes its point's
// rows in the count's transaction.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// HourlyCount is declared in shingoedge/domain.
type HourlyCount = domain.HourlyCount

// --- hourly counts ---

// DateLayout is the shape a plant-local calendar date is rendered in.
//
// Nothing stored is keyed by it. It names a day on the way out, in DayBounds,
// which turns a date into the UTC range covering it. The one table still
// holding dates in this shape is hourly_counts_local_legacy, the parked hours
// from before UTC bucketing, which nothing reads or writes.
const DateLayout = "2006-01-02"

// HourBucket is the single definition of which bucket an instant belongs to:
// the start of its UTC hour, in unix seconds. Writer and reader both go
// through this, so they cannot disagree about a boundary.
func HourBucket(t time.Time) int64 {
	return t.UTC().Truncate(time.Hour).Unix()
}

// DayBounds renders a plant-local calendar day as the half-open UTC range
// [from, to) that covers it.
//
// THIS IS WHERE THE PLANT ZONE ENTERS, and the only place it does on the read
// path. time.Date resolves the local midnights, so a DST day is 23 or 25 hours
// wide and the range is still exactly that day — which is the property local
// bucketing could not hold: it had no way to represent a 25-hour day, so the
// repeated hour collided on the unique key and summed.
func DayBounds(countDate string, loc *time.Location) (int64, int64, error) {
	d, err := time.ParseInLocation(DateLayout, countDate, loc)
	if err != nil {
		return 0, 0, fmt.Errorf("day bounds %q: %w", countDate, err)
	}
	return d.UTC().Unix(), d.AddDate(0, 0, 1).UTC().Unix(), nil
}

// UpsertHourly adds delta to the UTC hour bucket, or inserts it if new. Its
// updated_at is the engine's clock (protocol/clock), as every stamp in this
// file is.
func UpsertHourly(db DBTX, processID, styleID, bucketStart, delta int64) error {
	_, err := db.Exec(
		`INSERT INTO hourly_counts (process_id, style_id, bucket_start, delta)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(process_id, style_id, bucket_start)
		 DO UPDATE SET delta = delta + excluded.delta, updated_at = ?`,
		processID, styleID, bucketStart, delta, clock.Now().UTC().Format(helpers.TimeLayout),
	)
	return err
}

// ListHourly returns the hourly rows for one process/style whose buckets fall
// in the half-open UTC range [from, to).
func ListHourly(db *sql.DB, processID, styleID, from, to int64) ([]HourlyCount, error) {
	rows, err := db.Query(
		`SELECT id, process_id, style_id, bucket_start, delta
		 FROM hourly_counts
		 WHERE process_id = ? AND style_id = ?
		   AND bucket_start >= ? AND bucket_start < ?
		 ORDER BY bucket_start`,
		processID, styleID, from, to,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var counts []HourlyCount
	for rows.Next() {
		var c HourlyCount
		if err := rows.Scan(&c.ID, &c.ProcessID, &c.StyleID, &c.BucketStart, &c.Delta); err != nil {
			return nil, err
		}
		counts = append(counts, c)
	}
	return counts, rows.Err()
}

// HourlyTotals returns per-bucket totals for a process over the half-open UTC
// range [from, to), summed across styles and keyed by bucket_start. Callers
// that want plant-local hours map the keys through the plant zone — see
// service.CounterService.HourlyTotals.
func HourlyTotals(db *sql.DB, processID, from, to int64) (map[int64]int64, error) {
	rows, err := db.Query(
		`SELECT bucket_start, SUM(delta) FROM hourly_counts
		 WHERE process_id = ? AND bucket_start >= ? AND bucket_start < ?
		 GROUP BY bucket_start ORDER BY bucket_start`,
		processID, from, to,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	totals := make(map[int64]int64)
	for rows.Next() {
		var bucket, sum int64
		if err := rows.Scan(&bucket, &sum); err != nil {
			return nil, err
		}
		totals[bucket] = sum
	}
	return totals, rows.Err()
}
