package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 82: line_counters.deepest_run_out, the most production strokes
// between two clicks of a station counter, which "stopped" is judged against
// (counters.SetDeepestRunOut). Every counter starts at 0: the release before kept
// it in memory. Its down step drops the column.
// PIN: TestV82_EveryStationCounterStays

// v82HasColumn counts line_counters.deepest_run_out: 1 once v82 has run.
const v82HasColumn = `SELECT COUNT(*) FROM pragma_table_info('line_counters') WHERE name = 'deepest_run_out'`

func v82Up(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v82HasColumn).Scan(&n); err != nil || n > 0 {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE line_counters ADD COLUMN deepest_run_out INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add line_counters.deepest_run_out: %w", err)
	}
	return nil
}

func v82Verify(q migrate.Querier) bool {
	var n int
	return q.QueryRow(v82HasColumn).Scan(&n) == nil && n == 1
}

func v82Down(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v82HasColumn).Scan(&n); err != nil || n == 0 {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE line_counters DROP COLUMN deepest_run_out`); err != nil {
		return fmt.Errorf("drop line_counters.deepest_run_out: %w", err)
	}
	return nil
}
