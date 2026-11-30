package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v193 adds bin_loaders.group_node_id: the node group Core makes and keeps for
// every loader, known by this column, not by its name; a two-stage pair's
// stages each name their own. ON DELETE SET NULL (a deleted group leaves a
// loader not saved since); one loader per group (a partial unique index). Up
// groups no loader: it records only the groups Core already made, a live pair's
// stage groups, found by name as the release before found them, so nothing
// reads the name after; a loader with none keeps NULL until saved.
// PIN: TestV193_UpRecordsThePairsGroupsAndGroupsNothing
// Down drops the column, index and key; the release before finds the pair's
// groups by name again. One transaction. Idempotent.

// v193StageGroupSQL records a live pair's stage groups by the release before's
// name rule. Stage 1's suffix trimmed from its name is the pair's name.
const v193StageGroupSQL = `
WITH pairs AS (
	SELECT s1.id AS one_id, s1.inbound_source AS one_in, s2.id AS two_id, s2.inbound_source AS two_in,
	       CASE WHEN right(s1.name, length(' · stage 1')) = ' · stage 1'
	            THEN left(s1.name, length(s1.name) - length(' · stage 1')) ELSE s1.name END AS pair
	  FROM bin_loaders s1 JOIN bin_loaders s2 ON s2.id = s1.second_stage_loader_id
	 WHERE s1.archived_at IS NULL AND s2.archived_at IS NULL
), stages AS (
	SELECT one_id AS loader_id, pair || ' · stage 1' AS group_name, one_in AS inbound FROM pairs
	UNION ALL
	SELECT two_id, pair || ' · stage 2', two_in FROM pairs
)
UPDATE bin_loaders l SET group_node_id = g.id
  FROM stages st JOIN nodes g ON g.name = st.group_name AND g.is_synthetic
 WHERE l.id = st.loader_id AND l.group_node_id IS NULL AND st.group_name <> st.inbound`

// v193Up is migration 193's apply function.
func v193Up(tx *sql.Tx) error {
	for _, q := range []string{
		`LOCK TABLE bin_loaders IN ACCESS EXCLUSIVE MODE`,
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS group_node_id bigint
			CONSTRAINT bin_loaders_group_node_id_fkey REFERENCES nodes(id) ON DELETE SET NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS bin_loaders_group_node_id_key ON bin_loaders (group_node_id)
			WHERE group_node_id IS NOT NULL`,
		`COMMENT ON COLUMN bin_loaders.group_node_id IS 'The node group Core makes and keeps for this loader (v193), ` +
			`known by this column and never by its name; a two-stage pair''s stages each name their own. NULL: Core ` +
			`keeps no group for it.'`,
		v193StageGroupSQL,
	} {
		if err := migrationExec(tx, "v193", q); err != nil {
			return err
		}
	}
	return nil
}

// v193Verify is v193's post-condition: the column and its index are there.
// Catalog reads only.
func v193Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "bin_loaders", "group_node_id") &&
		schema.IndexExists(q, "bin_loaders_group_node_id_key")
}

// v193Down drops bin_loaders.group_node_id with its index and key
// (TestV193_UpRecordsThePairsGroupsAndGroupsNothing). The groups themselves
// stay.
func v193Down(tx *sql.Tx) error {
	for _, q := range []string{
		`LOCK TABLE bin_loaders IN ACCESS EXCLUSIVE MODE`,
		`DROP INDEX IF EXISTS bin_loaders_group_node_id_key`,
		`ALTER TABLE bin_loaders DROP COLUMN IF EXISTS group_node_id`,
	} {
		if err := migrationExec(tx, "v193 down", q); err != nil {
			return err
		}
	}
	return nil
}
