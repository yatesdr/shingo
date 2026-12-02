package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 65: the stage-2 hold's loader side. A stage-2 loader can hold
// its loaded carts until the operator pushes them (or the dwell expires), so
// the operator can finish the load before an order takes the cart away.
// Core owns both settings (bin_loaders.hold_loaded, bin_loaders.
// dwell_minutes); false and 5 are also what a row from a Core predating the
// fields reads as. The down drops the two columns: a rollback build re-reads
// them from Core as their zero values, which is what the columns said before
// they existed.
func v65Up(tx *sql.Tx) error {
	// Each ADD COLUMN checks first: the fixture databases carry the columns
	// (they were added to the plant shapes), and a re-run must not fail.
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('core_loaders') WHERE name = 'hold_loaded'`).Scan(&n); err != nil {
		return fmt.Errorf("check hold_loaded: %w", err)
	}
	if n == 0 {
		if _, err := tx.Exec(`ALTER TABLE core_loaders ADD COLUMN hold_loaded INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("core_loaders hold_loaded: %w", err)
		}
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('core_loaders') WHERE name = 'dwell_minutes'`).Scan(&n); err != nil {
		return fmt.Errorf("check dwell_minutes: %w", err)
	}
	if n == 0 {
		if _, err := tx.Exec(`ALTER TABLE core_loaders ADD COLUMN dwell_minutes INTEGER NOT NULL DEFAULT 5`); err != nil {
			return fmt.Errorf("core_loaders dwell_minutes: %w", err)
		}
	}
	return nil
}

func v65Verify(q migrate.Querier) bool {
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('core_loaders')
		WHERE name IN ('hold_loaded', 'dwell_minutes')`).Scan(&n); err != nil {
		return false
	}
	return n == 2
}

func v65Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE core_loaders DROP COLUMN dwell_minutes`); err != nil {
		return fmt.Errorf("core_loaders dwell_minutes down: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE core_loaders DROP COLUMN hold_loaded`); err != nil {
		return fmt.Errorf("core_loaders hold_loaded down: %w", err)
	}
	return nil
}
