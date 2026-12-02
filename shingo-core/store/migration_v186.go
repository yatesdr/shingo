package store

import (
	"database/sql"
	"fmt"
	"log"

	"shingocore/store/schema"
)

// v186 keys plant_claims_reports by (station_uid, process_id), not by process
// alone, so two stations reporting one process are each quoted their own digest
// instead of taking the row from each other and re-sending every 2 minutes. The
// mirror (process_styles, style_claims) stays keyed by process, the last
// writer's. Up keeps every row. Down keeps one per process (the station the
// mirror names, else the newest) and deletes and logs the rest; a station whose
// row it deletes re-sends to the v0.18.0 Core, that release's own behaviour.
// One transaction: the table's lock first (a held reader fails it on
// lock_timeout before anything changes), the key, the comment. Idempotent.

const (
	v186Key    = "PRIMARY KEY (station_uid, process_id)"
	v186OldKey = "PRIMARY KEY (process_id)"

	v186Comment    = `COMMENT ON TABLE plant_claims_reports IS 'One row per station and process: the digest of the last plant-claims report that station sent for the process (v143; keyed by station and process since v186). Each station is quoted its own rows on its heartbeat ack, so two stations reporting one process each stop re-sending; the mirror (process_styles, style_claims) holds the last writer''s report. Two rows for one process are the reported-by-both flag on the Edges page. An empty report deletes every row of its process, with the mirror.'`
	v186OldComment = `COMMENT ON TABLE plant_claims_reports IS 'Per process, the station whose plant-claims report the mirror holds and the digest it carried (v143); read back onto each station''s heartbeat ack.'`
)

// migrationExec runs one step of a migration, naming it in the error.
func migrationExec(tx *sql.Tx, step, q string) error {
	if _, err := tx.Exec(q); err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	return nil
}

// v186Up is migration 186's apply function.
func v186Up(tx *sql.Tx) error {
	if err := migrationExec(tx, "v186 lock", `LOCK TABLE plant_claims_reports IN ACCESS EXCLUSIVE MODE`); err != nil {
		return err
	}
	if schema.ConstraintDef(tx, "plant_claims_reports", "plant_claims_reports_pkey") != v186Key {
		for _, q := range []string{
			`ALTER TABLE plant_claims_reports DROP CONSTRAINT IF EXISTS plant_claims_reports_pkey`,
			`ALTER TABLE plant_claims_reports ADD CONSTRAINT plant_claims_reports_pkey ` + v186Key,
		} {
			if err := migrationExec(tx, "v186 key", q); err != nil {
				return err
			}
		}
	}
	return migrationExec(tx, "v186 comment", v186Comment)
}

// v186Verify is v186's post-condition: the table is keyed by station and
// process. Catalog reads only.
func v186Verify(q schema.Querier) bool {
	return schema.ConstraintDef(q, "plant_claims_reports", "plant_claims_reports_pkey") == v186Key
}

// v186Down puts v185's key back. It keeps, per process, the row of the station
// the mirror names, else the newest (then the greatest station uid, so the
// choice is total), and deletes and logs every other.
func v186Down(tx *sql.Tx) error {
	if err := migrationExec(tx, "v186 down lock", `LOCK TABLE plant_claims_reports IN ACCESS EXCLUSIVE MODE`); err != nil {
		return err
	}
	rows, err := tx.Query(`
		WITH ranked AS (
			SELECT r.station_uid, r.process_id, row_number() OVER (
				PARTITION BY r.process_id
				ORDER BY (r.station_uid = (SELECT max(ps.station_uid) FROM process_styles ps WHERE ps.process_id = r.process_id)) IS TRUE DESC,
				         r.received_at DESC, r.station_uid DESC) AS n
			  FROM plant_claims_reports r),
		gone AS (
			DELETE FROM plant_claims_reports p USING ranked k
			 WHERE p.station_uid = k.station_uid AND p.process_id = k.process_id AND k.n > 1
			RETURNING p.process_id, p.station_uid)
		SELECT process_id, station_uid FROM gone ORDER BY process_id, station_uid`)
	if err != nil {
		return fmt.Errorf("v186 down: keep one report row per process: %w", err)
	}
	for rows.Next() {
		var process, station string
		if err := rows.Scan(&process, &station); err != nil {
			rows.Close()
			return err
		}
		log.Printf("v186 down: deletes plant_claims_reports row (%s, %s): v185 keeps one row per process, the mirror's station's", station, process)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, q := range []string{
		`ALTER TABLE plant_claims_reports DROP CONSTRAINT plant_claims_reports_pkey`,
		`ALTER TABLE plant_claims_reports ADD CONSTRAINT plant_claims_reports_pkey ` + v186OldKey,
		v186OldComment,
	} {
		if err := migrationExec(tx, "v186 down", q); err != nil {
			return err
		}
	}
	return nil
}
