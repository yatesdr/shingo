package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v191 drops style_claims.second_paired_core_node, an index press's third
// position, which the Edge dropped at its v62. Nothing in this build writes or
// reads it (plantclaims.ReplaceProcessFromStation names none), and an older
// Edge's is dropped on decode
// (TestPlantClaim_AnOlderEdgesThirdPositionIsDroppedOnDecode). Down brings it
// back blank: the release before writes and reads it, and an Edge's next report
// replaces the mirror whole (the pre-deploy read counts the values up drops).
// One transaction. Idempotent (DROP COLUMN IF EXISTS).

// v191Up is migration 191's apply function.
func v191Up(tx *sql.Tx) error {
	for _, q := range []string{
		`LOCK TABLE style_claims IN ACCESS EXCLUSIVE MODE`,
		`ALTER TABLE style_claims DROP COLUMN IF EXISTS second_paired_core_node`,
	} {
		if err := migrationExec(tx, "v191", q); err != nil {
			return err
		}
	}
	return nil
}

// v191Verify is v191's post-condition: the column is gone. Catalog reads only.
func v191Verify(q schema.Querier) bool {
	return schema.ColumnAbsent(q, "style_claims", "second_paired_core_node")
}

// v191Down brings style_claims.second_paired_core_node back as the baseline
// declared it (TestV191_TheThirdPositionGoesAndDownTakesTheOldInsert); its
// values come back as the default.
func v191Down(tx *sql.Tx) error {
	for _, q := range []string{
		`LOCK TABLE style_claims IN ACCESS EXCLUSIVE MODE`,
		`ALTER TABLE style_claims ADD COLUMN second_paired_core_node text DEFAULT ''::text NOT NULL`,
	} {
		if err := migrationExec(tx, "v191 down", q); err != nil {
			return err
		}
	}
	return nil
}
