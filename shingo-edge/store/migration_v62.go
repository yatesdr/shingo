package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 62: the three-position index press is gone (owner, 2026-11-26:
// "just gut 3 position press index all together no one uses it"), so
// style_node_claims.second_paired_core_node, its third position, is dropped,
// with the same column of style_node_claims_quarantine, its mirror
// (TestClaimQuarantine_MirrorsEveryClaimColumn).
//
// IT REFUSES BEFORE IT DROPS. A claim of a style not deleted, not retired,
// that names a third position is a three-position press someone can run, and
// dropping the column would turn it into a two-position one without a word.
// So v62 names every such claim, and every recipe or preset not archived whose
// cells name one, and fails: its transaction rolls back, the Edge does not
// start, and the file stays at v61, which the release before this one runs
// on. The person installing re-saves each as two positions on that release
// and installs again. Pinned by TestV62_ALiveThirdPositionRefusesTheUpgrade.
//
// What it drops without a word is a third position no style can run: a
// retired claim, a claim of a deleted style (or of a style row that is gone,
// as Hopkinsville's one, claim 8, whose style 2 is no longer in its styles
// table on 2026-11-26), an archived recipe's cell, and the quarantine's
// loader rows, which name none.
//
// Its down step (`shingoedge migrate down 62`, v62Down) adds both columns
// back, blank on every row: the release before this one reads every claim as
// a two-position press, which is what every live claim was when v62 ran (it
// refused otherwise). The dropped values of rows no style could run are
// not put back (TestV62_DownLeavesWhatV61Runs).

// v62Columns is each table v62 drops the column from, with its type as v62Down
// adds it back: the claims' own column was added NOT NULL DEFAULT ”, the
// quarantine's (v60's mirror) TEXT.
var v62Columns = []struct{ table, decl string }{
	{"style_node_claims", `second_paired_core_node TEXT NOT NULL DEFAULT ''`},
	{ClaimQuarantineTable, `second_paired_core_node TEXT`},
}

// v62HasColumn counts table's second_paired_core_node: 1 while v62 has not
// run on it.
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
