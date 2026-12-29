package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v212 drops bins.lifted_at and bins.lifted_from_node_id: the lift's stamp
// and the node it left, written with the generation bump a lift no longer
// makes (bins.LiftToTransitTx). Nothing writes or reads either. Down recreates
// both, empty, in the baseline's shape (lifted_from_node_id's key to nodes
// included) with the comments the v211 baseline carried: v208's on lifted_at,
// v185's on lifted_from_node_id. One transaction. Idempotent (IF EXISTS).
// PIN: TestV212_UpAndDown

// v212Up is migration 212's apply function.
func v212Up(tx *sql.Tx) error {
	return migrationExec(tx, "v212",
		`ALTER TABLE bins DROP COLUMN IF EXISTS lifted_at, DROP COLUMN IF EXISTS lifted_from_node_id`)
}

// v212Verify is v212's post-condition: both columns are gone. Catalog reads
// only.
func v212Verify(q schema.Querier) bool {
	return schema.ColumnAbsent(q, "bins", "lifted_at") && schema.ColumnAbsent(q, "bins", "lifted_from_node_id")
}

// v212Down recreates both columns, NULL on every bin.
func v212Down(tx *sql.Tx) error {
	from, err := v185Comment("COMMENT ON COLUMN bins.lifted_from_node_id IS ")
	if err != nil {
		return fmt.Errorf("v212 down: %w", err)
	}
	qs := []string{`ALTER TABLE bins ADD COLUMN IF NOT EXISTS lifted_at timestamp with time zone,
		ADD COLUMN IF NOT EXISTS lifted_from_node_id bigint`}
	if !schema.ConstraintExists(tx, "bins", "bins_lifted_from_node_id_fkey") {
		qs = append(qs, `ALTER TABLE ONLY bins ADD CONSTRAINT bins_lifted_from_node_id_fkey
			FOREIGN KEY (lifted_from_node_id) REFERENCES nodes(id) ON DELETE SET NULL`)
	}
	qs = append(qs, v208LiftedAtComment, from)
	for _, q := range qs {
		if err := migrationExec(tx, "v212 down", q); err != nil {
			return err
		}
	}
	return nil
}
