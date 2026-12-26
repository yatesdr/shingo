package store

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol/migrate"
)

// Migration 79: a changeover position's task in awaiting_material moves to
// staging_requested, and the state is gone. Only a version-0 order.update (a
// Core that does not version its words) wrote it; this build starts a
// changeover only with a Core that answers its act (StartProcessChangeover),
// whose words write no task state (orders.Manager.ApplyCoreUpdate).
// staging_requested has the same moves out (nodeTaskMoves) and is not
// terminal, so the gate still waits and the task ends as a START-ordered one:
// by its supply's delivery, the boot reconcile (reconcileNodeTask) or CANCEL.
// Down changes nothing: the previous Edge reads staging_requested.
// PIN: TestV79_AnAwaitingTaskMovesToStagingRequested

func v79Up(tx *sql.Tx) error {
	res, err := tx.Exec(`UPDATE changeover_node_tasks SET state = 'staging_requested', updated_at = datetime('now')
		WHERE state = 'awaiting_material'`)
	if err != nil {
		return fmt.Errorf("move awaiting_material tasks: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("store: v79 moves %d changeover task(s) from awaiting_material to staging_requested", n)
	}
	return nil
}

// v79Verify is false while a task is in awaiting_material.
func v79Verify(q migrate.Querier) bool {
	var n int
	return q.QueryRow(`SELECT COUNT(*) FROM changeover_node_tasks WHERE state = 'awaiting_material'`).Scan(&n) == nil && n == 0
}

// v79Down changes nothing (see the migration's comment).
func v79Down(*sql.Tx) error { return nil }
