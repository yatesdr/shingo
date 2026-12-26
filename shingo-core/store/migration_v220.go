package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v220 is the index of a person's counts: idx_station_log_person_count holds
// the log rows a person counted a seat by (helpers.PersonCountSQL), by station,
// seat and row, so whether a seat's disagreement closed (helpers.SeatClosedSQL)
// reads that seat's counts since and not every row the station wrote. A count
// has no verdict row, and no other index names its row. The predicate is the
// helper's own text, so the planner matches it. Down drops it.
// PIN: TestV220_UpAndDown

// v220Up is migration 220's apply function.
func v220Up(tx *sql.Tx) error {
	return migrationExec(tx, "v220", `CREATE INDEX IF NOT EXISTS idx_station_log_person_count
		ON station_log (station_uid, (body->'seat'), era, id)
		WHERE (kind = 'count' OR kind = 'bind' AND body->>'reason' = 'count')
		  AND COALESCE(body->>'by', '') NOT IN ('', 'core')`)
}

// v220Verify is v220's post-condition: the index is there. A catalog read.
func v220Verify(q schema.Querier) bool {
	return schema.IndexExists(q, "idx_station_log_person_count")
}

// v220Down drops the index.
func v220Down(tx *sql.Tx) error {
	return migrationExec(tx, "v220 down", `DROP INDEX IF EXISTS idx_station_log_person_count`)
}
