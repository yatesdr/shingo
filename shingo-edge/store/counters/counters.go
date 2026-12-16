// Package counters holds the Edge's PLC-counter rows: reporting points (one
// PLC tag each), hourly_counts (the per-poll deltas by UTC hour) and the
// station counters (line_counters). A counted read's own row is the station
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
	"shingoedge/store/stationlog"
)

// DBTX is the database or a transaction: the counted poll writes its point's
// rows in the count's transaction.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// HourlyCount and ReportingPoint are the counter-aggregate types, declared in
// shingoedge/domain.
type (
	HourlyCount    = domain.HourlyCount
	ReportingPoint = domain.ReportingPoint
)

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

// --- reporting points ---

func scanReportingPoint(rp *ReportingPoint, scanner interface{ Scan(...any) error }) error {
	var lastPollAt, lastPartAt sql.NullString
	if err := scanner.Scan(&rp.ID, &rp.PLCName, &rp.TagName, &rp.StyleID, &rp.LastCount, &lastPollAt, &lastPartAt, &rp.Enabled, &rp.WarlinkManaged); err != nil {
		return err
	}
	rp.LastPollAt = helpers.ScanTimePtr(lastPollAt)
	rp.LastPartAt = helpers.ScanTimePtr(lastPartAt)
	return nil
}

// ListReportingPoints returns every reporting_point row.
func ListReportingPoints(db *sql.DB) ([]ReportingPoint, error) {
	// Join styles to resolve process_id (as ListPolledReportingPoints does);
	// without it ProcessID stays 0.
	rows, err := db.Query(`SELECT rp.id, rp.plc_name, rp.tag_name, rp.style_id, rp.last_count, rp.last_poll_at, rp.last_part_at, rp.enabled, rp.warlink_managed, COALESCE(js.process_id, 0)
		FROM reporting_points rp
		LEFT JOIN styles js ON js.id = rp.style_id
		ORDER BY rp.plc_name, rp.tag_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReportingPointsWithLine(rows)
}

// ListPolledReportingPoints returns the points the poll reads: each enabled
// point on its style's process's counter tag, with that process's id. One per
// process (UNIQUE(plc_name, tag_name)): the walk has no point filter, so a
// second enabled point on a process would draw every cart twice.
func ListPolledReportingPoints(db *sql.DB) ([]ReportingPoint, error) {
	rows, err := db.Query(`SELECT rp.id, rp.plc_name, rp.tag_name, rp.style_id, rp.last_count, rp.last_poll_at, rp.last_part_at, rp.enabled, rp.warlink_managed, p.id
		FROM reporting_points rp
		JOIN styles js ON js.id = rp.style_id
		JOIN processes p ON p.id = js.process_id AND p.counter_plc_name = rp.plc_name AND p.counter_tag_name = rp.tag_name
		WHERE rp.enabled = 1
		ORDER BY rp.plc_name, rp.tag_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReportingPointsWithLine(rows)
}

// ListStrayReportingPoints returns the enabled points the poll does not read:
// on no live process, or not on their process's counter tag.
func ListStrayReportingPoints(db *sql.DB) ([]ReportingPoint, error) {
	rows, err := db.Query(`SELECT rp.id, rp.plc_name, rp.tag_name, rp.style_id, rp.last_count, rp.last_poll_at, rp.last_part_at, rp.enabled, rp.warlink_managed, COALESCE(p.id, 0)
		FROM reporting_points rp
		LEFT JOIN styles js ON js.id = rp.style_id
		LEFT JOIN processes p ON p.id = js.process_id
		WHERE rp.enabled = 1
		  AND (p.id IS NULL OR p.counter_plc_name <> rp.plc_name OR p.counter_tag_name <> rp.tag_name)
		ORDER BY rp.plc_name, rp.tag_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReportingPointsWithLine(rows)
}

func scanReportingPointsWithLine(rows *sql.Rows) ([]ReportingPoint, error) {
	var rps []ReportingPoint
	for rows.Next() {
		var rp ReportingPoint
		var lastPollAt, lastPartAt sql.NullString
		if err := rows.Scan(&rp.ID, &rp.PLCName, &rp.TagName, &rp.StyleID, &rp.LastCount, &lastPollAt, &lastPartAt, &rp.Enabled, &rp.WarlinkManaged, &rp.ProcessID); err != nil {
			return nil, err
		}
		rp.LastPollAt = helpers.ScanTimePtr(lastPollAt)
		rp.LastPartAt = helpers.ScanTimePtr(lastPartAt)
		rps = append(rps, rp)
	}
	return rps, rows.Err()
}

// GetReportingPoint returns one reporting_point by id.
func GetReportingPoint(db *sql.DB, id int64) (*ReportingPoint, error) {
	rp := &ReportingPoint{}
	if err := scanReportingPoint(rp, db.QueryRow(`SELECT id, plc_name, tag_name, style_id, last_count, last_poll_at, last_part_at, enabled, warlink_managed FROM reporting_points WHERE id = ?`, id)); err != nil {
		return nil, err
	}
	return rp, nil
}

// CreateReportingPoint inserts a reporting_point row.
func CreateReportingPoint(db *sql.DB, plcName, tagName string, styleID int64) (int64, error) {
	res, err := db.Exec(`INSERT INTO reporting_points (plc_name, tag_name, style_id) VALUES (?, ?, ?)`, plcName, tagName, styleID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateReportingPoint modifies a reporting_point row, in one statement. A
// CHANGE OF PLC OR TAG MAKES THE POINT UNREAD (last_poll_at NULL): the new
// tag's running total is unrelated to the count stored for the old one, so its
// first read seeds (plc pollReportingPoint) instead of charging the difference;
// a re-point on the same tag keeps its read. It also clears the point's newest
// counted reading (last_counted_era, last_counted_id), as a style of another
// process does, so its counts answer for no process (stationlog.LastCounted); a
// style flip on the same process keeps it. SQLite reads the right-hand side
// against the row as it was, so the CASEs compare the stored names and style,
// not the new ones.
// PIN: TestCountedReads_ARepointedPointDoesNotAnswerForItsOldProcess
func UpdateReportingPoint(db *sql.DB, id int64, plcName, tagName string, styleID int64, enabled bool) error {
	_, err := db.Exec(`UPDATE reporting_points SET
		last_poll_at = CASE WHEN plc_name = ?1 AND tag_name = ?2 THEN last_poll_at ELSE NULL END,
		last_counted_era = CASE WHEN `+keepsCounted+` THEN last_counted_era END,
		last_counted_id = CASE WHEN `+keepsCounted+` THEN last_counted_id END,
		plc_name = ?1, tag_name = ?2, style_id = ?3, enabled = ?4 WHERE id = ?5`,
		plcName, tagName, styleID, enabled, id)
	return err
}

// keepsCounted is UpdateReportingPoint's test, against the row as it was, for
// a point that keeps its newest counted reading: the same PLC (?1) and tag
// (?2), and a style (?3) of the same process.
const keepsCounted = `plc_name = ?1 AND tag_name = ?2 AND (SELECT process_id FROM styles WHERE id = ?3)
		IS (SELECT process_id FROM styles WHERE id = reporting_points.style_id)`

// UpdateReportingPointCounter writes the latest counter value and poll time for
// a reporting_point while the point still reads the tag the value came from,
// and reports whether it wrote: a re-point between the poll's list and this
// write made the point unread, and writing the old tag's count would mark it
// read, so the next pass would charge the new tag's whole running total.
// last_poll_at is the engine's clock: the station counter's rollback verdict
// (plc bootVerdict) differences it against line_counters' last_poll_at, which
// is the engine's; SQLite's now is the wall, and on a clock that runs ahead of
// it the verdict could not fire.
// PIN: TestPoll_RepointMidPassKeepsTheSeed
func UpdateReportingPointCounter(db *sql.DB, id int64, plcName, tagName string, count int64) (bool, error) {
	return UpdateReportingPointCounted(db, id, plcName, tagName, count, false, stationlog.Ref{})
}

// UpdateReportingPointCounted is UpdateReportingPointCounter for a read that
// may have counted parts: with parts it also stamps last_part_at, on the same
// clock, and records reading, the read's reading row in the log (written
// before it in the count's transaction), as the point's newest counted
// reading (last_counted_era, last_counted_id), all in the same statement. The
// poll's counted read is its caller (plc pollReportingPoint); a read with no
// part (a first read, a counter reset to 0, a re-point's catch-up base) leaves
// both where they were.
// PIN: TestCountedReads_AProcessThatNeverCountedReadsNoLog
func UpdateReportingPointCounted(db DBTX, id int64, plcName, tagName string, count int64, parts bool, reading stationlog.Ref) (bool, error) {
	now := clock.Now().UTC().Format(helpers.TimeLayout)
	res, err := db.Exec(`UPDATE reporting_points SET last_count = ?1, last_poll_at = ?2,
		last_part_at = CASE WHEN ?3 THEN ?2 ELSE last_part_at END,
		last_counted_era = CASE WHEN ?3 THEN ?4 ELSE last_counted_era END,
		last_counted_id = CASE WHEN ?3 THEN ?5 ELSE last_counted_id END
		WHERE id = ?6 AND plc_name = ?7 AND tag_name = ?8`, count, now, parts, reading.Era, reading.ID, id, plcName, tagName)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetReportingPointManaged toggles the warlink_managed flag.
func SetReportingPointManaged(db *sql.DB, id int64, managed bool) error {
	_, err := db.Exec(`UPDATE reporting_points SET warlink_managed=? WHERE id=?`, managed, id)
	return err
}

// GetReportingPointByTag looks up a reporting_point by its (plc_name,
// tag_name) pair.
func GetReportingPointByTag(db *sql.DB, plcName, tagName string) (*ReportingPoint, error) {
	rp := &ReportingPoint{}
	if err := scanReportingPoint(rp, db.QueryRow(`SELECT id, plc_name, tag_name, style_id, last_count, last_poll_at, last_part_at, enabled, warlink_managed FROM reporting_points WHERE plc_name = ? AND tag_name = ? LIMIT 1`, plcName, tagName)); err != nil {
		return nil, err
	}
	return rp, nil
}

// ListCountedReportingPoints returns the reporting points that read a live
// process's counter, disabled ones included, with that process's id: the
// cell catalog the Edge sends Core. A point no process counts on (a re-point's
// leftover, a deleted process's) is not a cell; a counter switched off still
// is (liveness is a separate signal).
func ListCountedReportingPoints(db *sql.DB) ([]ReportingPoint, error) {
	rows, err := db.Query(`SELECT rp.id, rp.plc_name, rp.tag_name, rp.style_id, rp.last_count, rp.last_poll_at, rp.last_part_at, rp.enabled, rp.warlink_managed, p.id
		FROM reporting_points rp
		JOIN processes p ON p.counter_plc_name = rp.plc_name AND p.counter_tag_name = rp.tag_name
		ORDER BY rp.plc_name, rp.tag_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReportingPointsWithLine(rows)
}
