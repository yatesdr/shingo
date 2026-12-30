package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v219 is the live home clears' index: idx_orders_home_clear holds the orders
// whose edge_uuid carries the clear's prefix (helpers.ClearUUIDPrefix) and whose
// status is not terminal, by delivery node, so "a live clear is running for this
// node" (helpers.LiveClearOnNodeSQL) reads the clears running and not every
// order. The empty finders ask it of each loader home they weigh, and the kanban
// loop read's residents again for each cart in a kanban's walk: with 200k orders
// in the table that read took 2.1 s, and 20 ms with the index. The predicate is
// the helper's own text, so the planner matches it. Down drops it.
// PIN: TestV219_UpAndDown

// v219Up is migration 219's apply function.
func v219Up(tx *sql.Tx) error {
	return migrationExec(tx, "v219", `CREATE INDEX IF NOT EXISTS idx_orders_home_clear
		ON orders (delivery_node)
		WHERE edge_uuid LIKE 'core-clear-%' AND status NOT IN ('cancelled','confirmed','failed','skipped')`)
}

// v219Verify is v219's post-condition: the index is there. A catalog read.
func v219Verify(q schema.Querier) bool {
	return schema.IndexExists(q, "idx_orders_home_clear")
}

// v219Down drops the index.
func v219Down(tx *sql.Tx) error {
	return migrationExec(tx, "v219 down", `DROP INDEX IF EXISTS idx_orders_home_clear`)
}
