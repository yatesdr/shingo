package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v216 is the doubt list's index: idx_station_log_verdicts_catch_up holds the
// verdicts judged at row 2 (m6_row = 2, stationlog.RowCatchUp), the rows
// stationlog.CatchUpBins starts from, so /inventory's doubt list reads those
// and not every verdict. CatchUpBins names the row in its statement's text,
// not as a parameter, so a prepared statement's generic plan can use the
// index. Down drops it. One transaction.
// PIN: TestV216_UpAndDown

// v216Up is migration 216's apply function.
func v216Up(tx *sql.Tx) error {
	return migrationExec(tx, "v216", `CREATE INDEX IF NOT EXISTS idx_station_log_verdicts_catch_up
		ON station_log_verdicts (station_uid, era, id) WHERE m6_row = 2`)
}

// v216Verify is v216's post-condition: the index is there. A catalog read.
func v216Verify(q schema.Querier) bool {
	return schema.IndexExists(q, "idx_station_log_verdicts_catch_up")
}

// v216Down drops the index.
func v216Down(tx *sql.Tx) error {
	return migrationExec(tx, "v216 down", `DROP INDEX IF EXISTS idx_station_log_verdicts_catch_up`)
}
