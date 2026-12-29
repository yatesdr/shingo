package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v217 is the fold's index: idx_station_log_verdicts_cart_stay holds a cart's
// verdicts by the stamp their stay began (the stay, else the told stamp, else
// 0: stationlog's verdictStaySQL), then by station and log row. A cart's count
// is its latest declaration and the verdicts after it, which at the
// declaration's station is a later row and elsewhere a later stay;
// stationlog.FoldCarts asks for both within each of the cart's stays, so this
// one index answers either and the verdicts before the count are not read.
// Down drops it. One transaction.
// PIN: TestV217_UpAndDown

// v217Up is migration 217's apply function.
func v217Up(tx *sql.Tx) error {
	return migrationExec(tx, "v217", `CREATE INDEX IF NOT EXISTS idx_station_log_verdicts_cart_stay
		ON station_log_verdicts (cart, (COALESCE(stay_seq, told, 0)), station_uid, era, id) WHERE cart IS NOT NULL`)
}

// v217Verify is v217's post-condition: the index is there. A catalog read.
func v217Verify(q schema.Querier) bool {
	return schema.IndexExists(q, "idx_station_log_verdicts_cart_stay")
}

// v217Down drops the index.
func v217Down(tx *sql.Tx) error {
	return migrationExec(tx, "v217 down", `DROP INDEX IF EXISTS idx_station_log_verdicts_cart_stay`)
}
