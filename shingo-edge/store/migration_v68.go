package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 68: process_node_runtime_states.told_seq, the seat's told stamp:
// the highest placement stamp of any cart word this Edge has applied at the
// seat's node, for every seat of that node. It is not placed_seq, which only a
// landing's bind writes. A seat that has a placed_seq starts at it; one
// holding a cart (active_bin_id) with no placed_seq starts at 0; one holding
// none starts with none (NULL), as a seat made later does until its first
// stamped cart word. A seat holding only a closed cart is read as holding
// none, as every reader but the closed cart's verbs reads it
// (TestArch_TheClosedCartHasOneReader). Its down step (v68Down) drops the
// column: the release before writes and reads no told stamp.
// PIN: TestV68_TheToldStampStartsFromWhatTheSeatHolds, TestV68_DownLeavesWhatV67Runs

// v68HasColumn reports whether process_node_runtime_states has told_seq.
func v68HasColumn(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'told_seq'`).Scan(&n)
	return n > 0, err
}

func v68Up(tx *sql.Tx) error {
	has, err := v68HasColumn(tx)
	if err != nil || has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN told_seq INTEGER`); err != nil {
		return fmt.Errorf("add process_node_runtime_states.told_seq: %w", err)
	}
	if _, err := tx.Exec(`UPDATE process_node_runtime_states SET told_seq = CASE
		WHEN placed_seq IS NOT NULL THEN placed_seq
		WHEN active_bin_id IS NOT NULL THEN 0
		END`); err != nil {
		return fmt.Errorf("start process_node_runtime_states.told_seq: %w", err)
	}
	return nil
}

// v68Verify holds while process_node_runtime_states has the column.
func v68Verify(q migrate.Querier) bool {
	has, err := v68HasColumn(q)
	return err == nil && has
}

// v68Down drops the column, guarded by it as v68Up is.
func v68Down(tx *sql.Tx) error {
	has, err := v68HasColumn(tx)
	if err != nil || !has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states DROP COLUMN told_seq`); err != nil {
		return fmt.Errorf("drop process_node_runtime_states.told_seq: %w", err)
	}
	return nil
}
