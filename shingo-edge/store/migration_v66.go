package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 66: process_nodes.derived, the mark on a seat no person put on a
// screen: a node a live claim of a live style names as its own or its pair
// (StationService.DeriveSeats). operator_station_id NULL is also a person's
// position on no screen, and the readers of positions (the board's cell and
// SEND BACK, the desktop's "On no screen", the pickers, the one-slot rule)
// must not see a seat while the seat readers (a landing, a changeover plan)
// must. Existing rows get 0: each was made as a position or by a changeover's
// mint. Its down step (v66Down) drops the column: the release before reads a
// derived row as a stationless row, exactly what a changeover START's mint
// leaves.
// PIN: TestV66_DownLeavesWhatV65Runs

// v66HasColumn reports whether process_nodes has derived.
func v66HasColumn(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('process_nodes') WHERE name = 'derived'`).Scan(&n)
	return n > 0, err
}

func v66Up(tx *sql.Tx) error {
	has, err := v66HasColumn(tx)
	if err != nil || has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_nodes ADD COLUMN derived INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add process_nodes.derived: %w", err)
	}
	return nil
}

// v66Verify holds while process_nodes has the column.
func v66Verify(q migrate.Querier) bool {
	has, err := v66HasColumn(q)
	return err == nil && has
}

// v66Down drops the column, guarded by it as v66Up is.
func v66Down(tx *sql.Tx) error {
	has, err := v66HasColumn(tx)
	if err != nil || !has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_nodes DROP COLUMN derived`); err != nil {
		return fmt.Errorf("drop process_nodes.derived: %w", err)
	}
	return nil
}
