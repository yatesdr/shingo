package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v194 - the stage-2 hold: a loader can hold its loaded carts until the
// operator pushes them, with a dwell as the safety net. Three columns:
//
//   - bin_loaders.hold_loaded: the toggle. Off (the default) is today's
//     behavior - a load registers and the cart is sourceable immediately.
//   - bin_loaders.dwell_minutes: the auto-release, in minutes; the default
//     is 5. The dwell is the loader's, because the hold is the loader's
//     way of working.
//   - bins.hold_push_at: when a cart loads onto a hold-enabled window, the
//     instant it becomes sourceable: now + the dwell. NULL is not held.
//     The empty finders read this column directly - the time IS the
//     release, so no sweeper exists to forget to run.
//
// DOWN drops the three columns. A hold set on a column that then goes away
// is gone with it: the carts on a hold-disabled loader were sourceable the
// moment the toggle turned off.
func v194Up(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders
		ADD COLUMN IF NOT EXISTS hold_loaded BOOLEAN NOT NULL DEFAULT false,
		ADD COLUMN IF NOT EXISTS dwell_minutes INTEGER NOT NULL DEFAULT 5`); err != nil {
		return fmt.Errorf("bin_loaders hold columns: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE bins
		ADD COLUMN IF NOT EXISTS hold_push_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("bins hold_push_at: %w", err)
	}
	return nil
}

func v194Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "bin_loaders", "hold_loaded") &&
		schema.ColumnExists(q, "bin_loaders", "dwell_minutes") &&
		schema.ColumnExists(q, "bins", "hold_push_at")
}

func v194Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins DROP COLUMN IF EXISTS hold_push_at`); err != nil {
		return fmt.Errorf("bins hold_push_at down: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE bin_loaders
		DROP COLUMN IF EXISTS dwell_minutes,
		DROP COLUMN IF EXISTS hold_loaded`); err != nil {
		return fmt.Errorf("bin_loaders hold columns down: %w", err)
	}
	return nil
}
