package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 80: orders.pending_intent goes. It held a clear an order's delivery
// was to make by itself; no delivery makes one now, so nothing reads or writes
// it. SQLite's DROP COLUMN leaves the dropped column's comment
// in the table's stored CREATE text and takes the next column's instead, so a
// table whose text carries the column as the baseline declared it is then
// rebuilt (rebuildTable) with that text less the column and its comment, and
// every other byte kept; one that got the column by ALTER keeps the text
// DROP COLUMN leaves. Down puts the column back at its default, which is what
// the release before reads and writes; what an order had armed is gone.
// PIN: TestV80_TheColumnGoesAndEveryOrderStays, TestV80_TheDownStepPutsTheColumnBack, TestV80_ARunAfterTheColumnCameBackDropsItAgain

// v80Column is orders.pending_intent as the baseline declared it to v79, its
// comment with it.
const v80Column = `    -- pending_intent (Edge v4): the future action this order armed when it was
    -- dispatched, as a JSON envelope (engine/order_intent.go) — today only a
    -- pull-from-market's auto-clear on delivery (a row an older build armed for
    -- a clear-loader-home is read as an unknown kind and dropped at its take).
    -- '' = nothing armed. Taken exactly once by the firing site.
    pending_intent  TEXT NOT NULL DEFAULT '',
`

// v80HasColumn counts orders.pending_intent: 0 once v80 has run.
const v80HasColumn = `SELECT COUNT(*) FROM pragma_table_info('orders') WHERE name = 'pending_intent'`

func v80Up(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v80HasColumn).Scan(&n); err != nil || n == 0 {
		return err
	}
	text, err := v77OrdersText(tx)
	if err != nil {
		return fmt.Errorf("read orders' stored text: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE orders DROP COLUMN pending_intent`); err != nil {
		return fmt.Errorf("drop orders.pending_intent: %w", err)
	}
	if !strings.Contains(text, v80Column) {
		return nil
	}
	return rebuildTable(tx, "orders", strings.Replace(text, v80Column, "", 1))
}

// v80Verify is false while the column is there: a release before this one that
// opens the file may make it again (TestRetiredChainReleaseRunsOnThisSchema),
// and v80 then runs again.
func v80Verify(q migrate.Querier) bool {
	var n int
	return q.QueryRow(v80HasColumn).Scan(&n) == nil && n == 0
}

// v80Down puts the column back at its default.
func v80Down(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v80HasColumn).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN pending_intent TEXT NOT NULL DEFAULT ''`)
	return err
}
