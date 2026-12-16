package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v209 keeps on the order the row of its station's log a move's count stands
// at (orders.remaining_uop_log_era and remaining_uop_log_id): the Material
// page's count, written as a row of the Edge's log and named on the order
// request (protocol.OrderRequest.LogEra and LogID), is carried from intake to
// the bin claim, which has no envelope. NULL for a count that names no row.
// Down drops both columns. One transaction.
// PIN: TestV209_UpAndDown

// v209Up is migration 209's apply function.
func v209Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS remaining_uop_log_era bigint,
			ADD COLUMN IF NOT EXISTS remaining_uop_log_id bigint`,
		`COMMENT ON COLUMN orders.remaining_uop_log_era IS 'The era of the row of the order''s station''s log ` +
			`its remaining_uop stands at, as the order request named it (v209): the Material page''s count, ` +
			`written as a row of the Edge''s log. NULL for a count that names no row (an older Edge, no count).'`,
		`COMMENT ON COLUMN orders.remaining_uop_log_id IS 'The id within its era of the row of the order''s ` +
			`station''s log its remaining_uop stands at (v209); see remaining_uop_log_era.'`,
	} {
		if err := migrationExec(tx, "v209", q); err != nil {
			return err
		}
	}
	return nil
}

// v209Verify is v209's post-condition: both columns are there. Catalog reads
// only.
func v209Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "orders", "remaining_uop_log_era") &&
		schema.ColumnExists(q, "orders", "remaining_uop_log_id")
}

// v209Down drops both columns.
func v209Down(tx *sql.Tx) error {
	return migrationExec(tx, "v209 down", `ALTER TABLE orders DROP COLUMN IF EXISTS remaining_uop_log_era,
		DROP COLUMN IF EXISTS remaining_uop_log_id`)
}
