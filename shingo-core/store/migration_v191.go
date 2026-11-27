package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v191 — style_claims.second_paired_core_node dropped: the third position of
// an index press, which the Edge removed at its v62 (store/migration_v62.go).
//
// Nothing in this build writes or reads it: the mirror's insert
// (plantclaims.ReplaceProcessFromStation) names no third position, and an
// older Edge's is dropped on decode (protocol
// TestPlantClaim_AnOlderEdgesThirdPositionIsDroppedOnDecode). Down brings the
// column back as the baseline declared it, blank: the release before
// this one writes it on every plant-claims report and reads it, and the mirror
// is replaced whole by an Edge's next report (the pre-deploy read counts the
// values up drops: SELECT count(*) FROM style_claims WHERE
// second_paired_core_node <> '').
//
// One transaction (the runner's). Idempotent (DROP COLUMN IF EXISTS).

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
