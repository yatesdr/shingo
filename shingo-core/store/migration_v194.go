package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v194 - the bin hold: a loader can hold its loaded carts until the operator
// pushes them, with a dwell as the safety net. Two columns on bin_loaders:
//
//   - hold_loaded: the toggle. Off (the default) is today's behavior - a load
//     registers and the cart is sourceable immediately.
//   - dwell_minutes: the auto-release, in minutes; the default is 5. The
//     dwell is the loader's, because the hold is the loader's way of working.
//
// The hold itself is the bin's LOCK (locked_by 'hold'): LoadAtLine locks the
// cart, the PUSH door and the dwell timer unlock it, and BinUnclaimedSQL
// (locked = false) refuses it on the SQL and Go sides alike. No column on
// bins - the lock is the one mechanism every sourcing read already checks.
func v194Up(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders
		ADD COLUMN IF NOT EXISTS hold_loaded BOOLEAN NOT NULL DEFAULT false,
		ADD COLUMN IF NOT EXISTS dwell_minutes INTEGER NOT NULL DEFAULT 5`); err != nil {
		return fmt.Errorf("bin_loaders hold columns: %w", err)
	}
	return nil
}

func v194Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "bin_loaders", "hold_loaded") &&
		schema.ColumnExists(q, "bin_loaders", "dwell_minutes")
}

func v194Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders
		DROP COLUMN IF EXISTS dwell_minutes,
		DROP COLUMN IF EXISTS hold_loaded`); err != nil {
		return fmt.Errorf("bin_loaders hold columns down: %w", err)
	}
	return nil
}
