package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 61: the stage-2 hold's loader side. A stage-2 loader can hold
// its loaded carts until the operator pushes them (or the dwell expires), so
// the operator can finish the load before an order takes the cart away.
// Core owns both settings (bin_loaders.hold_loaded, bin_loaders.
// dwell_minutes); false and 5 are also what a row from a Core predating the
// fields reads as. There is no down step: the columns are Core's, mirrored.
func v61Up(tx *sql.Tx) error {
	// SQLite takes one ADD COLUMN per statement.
	if _, err := tx.Exec(`ALTER TABLE core_loaders ADD COLUMN hold_loaded INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("core_loaders hold_loaded: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE core_loaders ADD COLUMN dwell_minutes INTEGER NOT NULL DEFAULT 5`); err != nil {
		return fmt.Errorf("core_loaders dwell_minutes: %w", err)
	}
	return nil
}

func v61Verify(q migrate.Querier) bool {
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('core_loaders')
		WHERE name IN ('hold_loaded', 'dwell_minutes')`).Scan(&n); err != nil {
		return false
	}
	return n == 2
}
