package store

import (
	"database/sql"

	"shingo/protocol/migrate"
)

// Migration 61: orders.cancel_intent, the cancel this station asked Core for
// and Core has not ended (domain.CancelIntent, JSON; '' = none). A cancel of an
// order whose status is Core's word writes it with its order.cancel, and Core's
// word ends the row and clears it. Every existing row gets '': no cancel asked.
//
// v61Up is guarded by the column: a file migrated by the branch build that
// numbered this migration v60 records 60 and already has the column, so v60's
// Verify re-runs this tree's v60 on it and v61 records with nothing added. Its
// down step (v61Down) drops the column, and with it the cancel marks of orders
// still waiting for Core's answer; the release before it runs on the rest.
// PIN: TestV61_AFileAtMainsV60ReachesV61WithItsRows
// PIN: TestV61_DownLeavesWhatMainsV60Runs

// v61HasColumn counts orders.cancel_intent: 1 once v61 has run.
const v61HasColumn = `SELECT COUNT(*) FROM pragma_table_info('orders') WHERE name = 'cancel_intent'`

func v61Up(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v61HasColumn).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN cancel_intent TEXT NOT NULL DEFAULT ''`)
	return err
}

// v61Verify holds while orders has its cancel_intent column.
func v61Verify(q migrate.Querier) bool {
	var n int
	return q.QueryRow(v61HasColumn).Scan(&n) == nil && n == 1
}

// v61Down drops orders.cancel_intent, guarded by the column as v61Up is.
func v61Down(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v61HasColumn).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE orders DROP COLUMN cancel_intent`)
	return err
}
