package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 62: the three-position index press is gone, so
// style_node_claims.second_paired_core_node, its third position, is dropped
// from the claims and their quarantine mirror. It refuses first: a live claim
// or an unarchived recipe or preset naming a third position is a press
// someone can run, so v62 names each and fails, leaving the file at v61 for
// the release before, where each is re-saved as two positions. A third
// position no style can run (a retired claim, a deleted or gone style's, an
// archived recipe's) drops without a word. Its down step (v62Down) adds both
// columns back blank, what every live claim was when v62 ran.
// PIN: TestV62_ALiveThirdPositionRefusesTheUpgrade
// PIN: TestV62_DownLeavesWhatV61Runs

// v62Columns is each table v62 drops the column from, with its type as v62Down
// adds it back: the claims' own NOT NULL with an empty default, the
// quarantine's (v60's mirror) plain TEXT.
var v62Columns = []struct{ table, decl string }{
	{"style_node_claims", `second_paired_core_node TEXT NOT NULL DEFAULT ''`},
	{ClaimQuarantineTable, `second_paired_core_node TEXT`},
}

// v62HasColumn reports whether table has second_paired_core_node: true while
// v62 has not run on it.
func v62HasColumn(q migrate.Querier, table string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'second_paired_core_node'`, table).Scan(&n)
	return n > 0, err
}

// v62LiveThirdPositions is every claim a style can still run that names a
// third position, and every recipe or preset not archived with a cell that
// does, each as a person finds it on the screens.
const v62LiveThirdPositions = `
	SELECT 'style ' || quote(s.name) || ' of process ' || quote(COALESCE(p.name, '')) ||
	       ', line ' || c.core_node_name || ' (third position ' || c.second_paired_core_node || ')'
	  FROM style_node_claims c
	  JOIN styles s ON s.id = c.style_id
	  LEFT JOIN processes p ON p.id = s.process_id
	 WHERE c.second_paired_core_node <> '' AND c.retired_at IS NULL AND s.deleted_at IS NULL
	UNION ALL
	SELECT 'recipe ' || quote(f.name) || ' v' || f.version || ' of process ' || quote(COALESCE(p.name, '')) ||
	       ', line ' || COALESCE(json_extract(cell.value, '$.core_node_name'), '') ||
	       ' (third position ' || json_extract(cell.value, '$.second_paired_core_node') || ')'
	  FROM flow_presets f
	  LEFT JOIN processes p ON p.id = f.process_id
	  JOIN json_each(CASE WHEN json_valid(f.flow_json) THEN f.flow_json ELSE '{}' END, '$.cells') cell
	 WHERE f.archived_at IS NULL
	   AND COALESCE(json_extract(cell.value, '$.second_paired_core_node'), '') <> ''`

func v62Up(tx *sql.Tx) error {
	has, err := v62HasColumn(tx, "style_node_claims")
	if err != nil {
		return err
	}
	if has {
		if err := v62RefuseLiveThirdPositions(tx); err != nil {
			return err
		}
	}
	for _, c := range v62Columns {
		has, err := v62HasColumn(tx, c.table)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` DROP COLUMN second_paired_core_node`); err != nil {
			return fmt.Errorf("drop %s.second_paired_core_node: %w", c.table, err)
		}
	}
	return nil
}

// v62RefuseLiveThirdPositions is v62's refusal: every three-position press a
// style or a recipe can still run, named, or nil when there is none.
func v62RefuseLiveThirdPositions(tx *sql.Tx) error {
	rows, err := tx.Query(v62LiveThirdPositions)
	if err != nil {
		return fmt.Errorf("read the third positions still set: %w", err)
	}
	defer rows.Close()
	var live []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		live = append(live, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(live) == 0 {
		return nil
	}
	return fmt.Errorf("this release has no three-position index press, and %d still name a third position: %s. "+
		"Nothing was changed. On the release before this one, set each to a two-position press (or delete it), "+
		"then install this release again", len(live), strings.Join(live, "; "))
}

// v62Verify holds while neither table has the column.
func v62Verify(q migrate.Querier) bool {
	for _, c := range v62Columns {
		if has, err := v62HasColumn(q, c.table); err != nil || has {
			return false
		}
	}
	return true
}

// v62Down adds both columns back, blank, guarded by each as v62Up is.
func v62Down(tx *sql.Tx) error {
	for _, c := range v62Columns {
		has, err := v62HasColumn(tx, c.table)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.decl); err != nil {
			return fmt.Errorf("add %s.second_paired_core_node back: %w", c.table, err)
		}
	}
	return nil
}
