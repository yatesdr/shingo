package store

import (
	"fmt"
	"time"
)

// EdgeLinesideReport is one persisted per-(station, node, payload) lineside seat
// as the Edge reported it (edge_lineside_reports); nothing here touches
// bins.uop_remaining. It is a checksum, not a decision input: replenishment
// reads Core's count (SystemUOPForPayload), and the report handler compares each
// report with Core's replica on ingest (service/lineside_divergence.go),
// recording a disagreement as a report_divergence episode. The seats a station
// has reported are the seat set that comparison checks.
type EdgeLinesideReport struct {
	StationUID   string
	CoreNodeName string
	PayloadCode  string
	ReportedAt   time.Time
}

// UpsertEdgeLinesideReport writes (or replaces) one edge_lineside_reports row,
// keyed by (station, core_node_name, payload_code). Called by the Core handler
// for each entry of an inbound LinesideLevelReport. Latest wins on the Edge's reported_at, strictly: the outbox is at-least-once
// and a requeued dead letter can deliver an hour-old report after a current one,
// which must not move a row backwards or re-open divergences. An exact
// duplicate is a no-op, and updated_at moves only with the row. moved reports
// whether the row was inserted or updated; the handler compares a report only
// when a row moved, as the inbox dedup does not gate data envelopes.
// RowsAffected reads the statement's own CommandComplete tag, no round trip.
func (db *DB) UpsertEdgeLinesideReport(r EdgeLinesideReport) (moved bool, err error) {
	res, err := db.Exec(`
		INSERT INTO edge_lineside_reports
			(station_uid, core_node_name, payload_code, reported_at, updated_at)
		VALUES ($1,$2,$3,$4, NOW())
		ON CONFLICT (station_uid, core_node_name, payload_code) DO UPDATE SET
			reported_at = EXCLUDED.reported_at,
			updated_at  = NOW()
		WHERE edge_lineside_reports.reported_at < EXCLUDED.reported_at`,
		r.StationUID, r.CoreNodeName, r.PayloadCode, r.ReportedAt)
	if err != nil {
		return false, fmt.Errorf("upsert edge_lineside_report %s/%s/%s: %w", r.StationUID, r.CoreNodeName, r.PayloadCode, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("upsert edge_lineside_report %s/%s/%s: rows affected: %w", r.StationUID, r.CoreNodeName, r.PayloadCode, err)
	}
	return n > 0, nil
}

// LatestLinesideReportAt returns the newest reported_at the station has stored,
// and whether it has stored any row. A report with no rows moves no row, so the
// handler compares one only when it is newer than this: a late or redelivered
// empty report must not close what a current report found.
func (db *DB) LatestLinesideReportAt(station string) (time.Time, bool, error) {
	var at *time.Time
	if err := db.QueryRow(`SELECT MAX(reported_at) FROM edge_lineside_reports WHERE station_uid = $1`,
		station).Scan(&at); err != nil {
		return time.Time{}, false, fmt.Errorf("latest lineside report %s: %w", station, err)
	}
	if at == nil {
		return time.Time{}, false, nil
	}
	return *at, true, nil
}

// LinesideReportRetentionPeriod is how long a per-(station, node, payload) row
// is kept after its last report.
//
// Seven days: inside any "that station came back" story, and a seat not
// reported for a week is no longer one the comparison checks. Latest-wins
// cannot clear a row nothing updates again (a retired station's), so rows age
// out; the divergence episodes live in bin_uop_exception, kept.
const LinesideReportRetentionPeriod = 7 * 24 * time.Hour

// PurgeStaleLinesideReports deletes rows whose last report is older than
// olderThan, and returns how many went.
//
// Deliberately keyed on reported_at (EDGE's clock, the same field the
// latest-wins condition reads) rather than updated_at, so a row that keeps being
// rewritten with an unchanging old timestamp still ages out.
func (db *DB) PurgeStaleLinesideReports(olderThan time.Duration) (int64, error) {
	// Bind a time.Time, not a formatted string: reported_at is TIMESTAMPTZ and
	// a zoneless literal would be compared in the session TimeZone.
	res, err := db.Exec(`DELETE FROM edge_lineside_reports WHERE reported_at < $1`,
		time.Now().UTC().Add(-olderThan))
	if err != nil {
		return 0, fmt.Errorf("purge stale lineside reports: %w", err)
	}
	return res.RowsAffected()
}
