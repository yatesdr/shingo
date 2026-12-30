package processes

import (
	"database/sql"
	"fmt"
	"time"

	"shingoedge/store/internal/helpers"
)

// auto_reorder_switch.go — a line's auto-reorder switch: the line's setting,
// stored as its flips (the newest is the setting, read with the process row:
// Process.AutoReorderLastFlip), and the setting that shows the switch on the
// station. A flip writes nothing into the keeper rows (keeper_states).

// SetAutoReorderSwitchHMI shows or hides the line's auto-reorder switch on the
// station board. A focused setter, like SetFlowComposerEnabled.
func SetAutoReorderSwitchHMI(db *sql.DB, processID int64, allowed bool) error {
	_, err := db.Exec(`UPDATE processes SET auto_reorder_switch_hmi=? WHERE id=?`+liveProcessRow, allowed, processID)
	return err
}

// FlipAutoReorder is a person flipping a line's auto-reorder: one row in
// auto_reorder_flips, which is the line's setting from then on. It writes
// nothing at the positions, so a person's hold at one outlives the switch.
// at is the engine's clock.
// PIN: TestFlipAutoReorder_TheSwitchWritesNothingIntoTheRows
func FlipAutoReorder(db *sql.DB, processID int64, on bool, by, source string, at time.Time) error {
	if _, err := db.Exec(`INSERT INTO auto_reorder_flips (process_id, turned_on, by, source, at) VALUES (?, ?, ?, ?, ?)`,
		processID, on, by, source, at.UTC().Format(helpers.TimeLayout)); err != nil {
		return fmt.Errorf("record the flip on process %d: %w", processID, err)
	}
	return nil
}
