package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 67: process_node_runtime_states.closed_bin_id, the produce cart a
// RELEASE closed the count of and that has not left the seat yet
// (domain.RuntimeState.ClosedBinID). Existing rows get NULL: a seat released
// before this build was emptied by its release, which is what NULL reads as.
// Its down step (v67Down) drops the column: the release before reads a
// closed seat as the empty seat its own release leaves, which is what every
// reader of this build reads it as. v70 moves the closed cart to the log and
// drops the column.
// PIN: TestV67_DownLeavesWhatV66Runs

// v67HasColumn reports whether process_node_runtime_states has closed_bin_id.
func v67HasColumn(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'closed_bin_id'`).Scan(&n)
	return n > 0, err
}

func v67Up(tx *sql.Tx) error {
	has, err := v67HasColumn(tx)
	if err != nil || has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN closed_bin_id INTEGER`); err != nil {
		return fmt.Errorf("add process_node_runtime_states.closed_bin_id: %w", err)
	}
	return nil
}

// v67Verify holds while process_node_runtime_states has the column, or v70
// has moved the closed cart to the log (its index is there).
func v67Verify(q migrate.Querier) bool {
	has, err := v67HasColumn(q)
	if err == nil && !has {
		has, err = v70HasIndex(q)
	}
	return err == nil && has
}

// v67Down drops the column, guarded by it as v67Up is.
func v67Down(tx *sql.Tx) error {
	has, err := v67HasColumn(tx)
	if err != nil || !has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states DROP COLUMN closed_bin_id`); err != nil {
		return fmt.Errorf("drop process_node_runtime_states.closed_bin_id: %w", err)
	}
	return nil
}
