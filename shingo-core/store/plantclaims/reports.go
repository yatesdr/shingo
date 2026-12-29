package plantclaims

import (
	"database/sql"
	"fmt"
	"time"
)

// reports.go — plant_claims_reports, one row per (station, process): the
// digest of the last report each station sent for the process, stored as it
// arrived, never recomputed from the mirror. Core quotes a station its own rows
// on its heartbeat ack, so the Edge re-sends a report Core lost and drops a
// process Core still holds that the Edge no longer has. A process two stations
// report has a row for each, so each is quoted its own digest and neither
// re-sends, while the mirror holds whichever wrote last
// (TestScenario_TwoStationsOneProcess_EachSendsOnce); SharedReports names the
// stations the Edges page flags.

// recordSQL upserts a report row ($1 station, $2 process, $3 digest, $4 the
// refused nodes, $5 when) and returns whether the row it replaced was refused
// at any node. A row refused at a node no other station holds any more is
// written with an empty digest: the replace that freed it found no row to ask
// (resendRefused), so this one asks.
var recordSQL = `
		WITH old AS (SELECT refused_nodes FROM plant_claims_reports WHERE station_uid = $1 AND process_id = $2)
		INSERT INTO plant_claims_reports (station_uid, process_id, digest, refused_nodes, received_at)
		SELECT $1::text, $2::text, CASE WHEN EXISTS (SELECT 1 FROM unnest($4::text[]) r(node) WHERE NOT EXISTS (
		                    SELECT 1 FROM (` + ClaimingStationsSQL("r.node") + `) h(station_uid)
		                     WHERE h.station_uid <> $1)) THEN '' ELSE $3::text END, $4::text[], $5::timestamptz
		ON CONFLICT (station_uid, process_id) DO UPDATE
		   SET digest = EXCLUDED.digest, refused_nodes = EXCLUDED.refused_nodes, received_at = EXCLUDED.received_at
		RETURNING COALESCE((SELECT cardinality(refused_nodes) FROM old), 0) > 0`

// RecordReport writes one station's report row for a process: the digest it
// carried and the nodes the replace refused of it (Replaced.Refused; none for
// nil). It returns whether the row it replaced was refused at any node, so
// the caller knows the station's refusals changed even when none is left. A
// refused report is written under the mirror's lock (lockMirror), so a
// replace freeing one of its nodes either sees the row or is seen by it.
// One statement; a refused report, a transaction of two.
// PIN: TestPlantClaims_ARefusedStationReportsAgainWhenTheNodeIsFreed
func RecordReport(db *sql.DB, processID, stationUID, digest string, refused []string, at time.Time) (wasRefused bool, err error) {
	if refused == nil {
		refused = []string{}
	}
	if len(refused) == 0 {
		if err := db.QueryRow(recordSQL, stationUID, processID, digest, refused, at).Scan(&wasRefused); err != nil {
			return false, fmt.Errorf("plantclaims record report %s from %s: %w", processID, stationUID, err)
		}
		return wasRefused, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, fmt.Errorf("plantclaims record report %s from %s: begin: %w", processID, stationUID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMirror(tx); err != nil {
		return false, fmt.Errorf("plantclaims record report %s from %s: %w", processID, stationUID, err)
	}
	if err := tx.QueryRow(recordSQL, stationUID, processID, digest, refused, at).Scan(&wasRefused); err != nil {
		return false, fmt.Errorf("plantclaims record report %s from %s: %w", processID, stationUID, err)
	}
	return wasRefused, tx.Commit()
}

// DeleteReport removes every station's report row for a process and returns
// those stations, sorted. It follows an empty report, which replaced the
// process's mirror whole (ReplaceProcessFromStation): no row may go on quoting
// a digest the mirror no longer holds, so every other station that still has
// the process is no longer quoted it and re-sends it.
func DeleteReport(db *sql.DB, processID string) ([]string, error) {
	rows, err := db.Query(`
		WITH gone AS (DELETE FROM plant_claims_reports WHERE process_id = $1 RETURNING station_uid)
		SELECT station_uid FROM gone ORDER BY station_uid`, processID)
	if err != nil {
		return nil, fmt.Errorf("plantclaims delete report %s: %w", processID, err)
	}
	defer rows.Close()
	var gone []string
	for rows.Next() {
		var station string
		if err := rows.Scan(&station); err != nil {
			return nil, fmt.Errorf("plantclaims delete report %s: scan: %w", processID, err)
		}
		gone = append(gone, station)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims delete report %s: %w", processID, err)
	}
	return gone, nil
}

// ReportDigests returns process → digest for every report row one station
// holds, and every mirrored process with no report row, quoted with an empty
// digest: those whose mirror names this station, and those whose mirror names
// none. Never nil on success: an empty map is "Core holds none". Quoted, the
// Edge re-sends a process it has (an empty digest never matches) and sends an
// empty report for one it does not, which clears the mirror. A no-station
// process quoted to an Edge that does not own it is emptied, then re-sent by the
// owner on its next heartbeat: the guess costs a heartbeat, never a mirror.
// PIN: TestReportDigests_QuotesAnUnreportedMirror
func ReportDigests(db *sql.DB, stationID string) (map[string]string, error) {
	rows, err := db.Query(`SELECT process_id, digest FROM plant_claims_reports WHERE station_uid = $1
		UNION
		SELECT DISTINCT ps.process_id, '' FROM process_styles ps
		 WHERE (ps.station_uid = $1 OR ps.station_uid IS NULL)
		   AND NOT EXISTS (SELECT 1 FROM plant_claims_reports r WHERE r.process_id = ps.process_id)`, stationID)
	if err != nil {
		return nil, fmt.Errorf("plantclaims report digests %s: %w", stationID, err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var process, digest string
		if err := rows.Scan(&process, &digest); err != nil {
			return nil, fmt.Errorf("plantclaims report digests %s: scan: %w", stationID, err)
		}
		out[process] = digest
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims report digests %s: %w", stationID, err)
	}
	return out, nil
}

// SharedReports returns, for each process this station holds a report row for
// that another station holds one for too, every station that holds one,
// sorted. Never nil on success: an empty map is "no process shared".
func SharedReports(db *sql.DB, stationUID string) (map[string][]string, error) {
	rows, err := db.Query(`SELECT o.process_id, o.station_uid FROM plant_claims_reports o
		 WHERE o.process_id IN (SELECT m.process_id FROM plant_claims_reports m
		                         JOIN plant_claims_reports x ON x.process_id = m.process_id AND x.station_uid <> m.station_uid
		                        WHERE m.station_uid = $1)
		 ORDER BY o.process_id, o.station_uid`, stationUID)
	if err != nil {
		return nil, fmt.Errorf("plantclaims shared reports %s: %w", stationUID, err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var process, station string
		if err := rows.Scan(&process, &station); err != nil {
			return nil, fmt.Errorf("plantclaims shared reports %s: scan: %w", stationUID, err)
		}
		out[process] = append(out[process], station)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims shared reports %s: %w", stationUID, err)
	}
	return out, nil
}
