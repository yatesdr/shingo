package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 63: style_node_claims.changeover_paired_staging, where an Index
// Swap's paired position's new bin waits during a tool change until Tooling
// done: the staging node the plant picks for it on the Tool change setting,
// blank for its source (the owner's fifth answers, 2026-11-28, rule 2, the
// one Edge migration he approved for it). The press's own node's pick is its
// inbound staging, the column that exists. Its reader is the tool change's
// hold (engine toolChangeHoldAt). Every existing row gets '': nothing picked,
// so every stored claim plans as it did before (no plant claim had tool-change
// marks on the 2026-11-26 copies). Edge-only: no Core column, no wire field.
// style_node_claims_quarantine, its mirror, gets the same column
// (TestClaimQuarantine_MirrorsEveryClaimColumn).
//
// Guarded by the column on each table, as v61 is. Its down step (`shingoedge
// migrate down 63`, v63Down) drops both columns, and with them every pick:
// the release before it plans each paired position at its source, which is
// what a blank pick plans here (TestV63_DownLeavesWhatV62Runs).

// v63Columns is each table v63 adds the column to, with its declaration: the
// claims' own NOT NULL with a blank default as every claim staging column is, the
// quarantine's TEXT as v60's mirror columns are.
var v63Columns = []struct{ table, decl string }{
	{"style_node_claims", `changeover_paired_staging TEXT NOT NULL DEFAULT ''`},
	{ClaimQuarantineTable, `changeover_paired_staging TEXT`},
}

// v63HasColumn reports whether table has changeover_paired_staging.
func v63HasColumn(q migrate.Querier, table string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'changeover_paired_staging'`, table).Scan(&n)
	return n > 0, err
}

func v63Up(tx *sql.Tx) error {
	for _, c := range v63Columns {
		has, err := v63HasColumn(tx, c.table)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.decl); err != nil {
			return fmt.Errorf("add %s.changeover_paired_staging: %w", c.table, err)
		}
	}
	return nil
}

// v63Verify holds while both tables have the column.
func v63Verify(q migrate.Querier) bool {
	for _, c := range v63Columns {
		if has, err := v63HasColumn(q, c.table); err != nil || !has {
			return false
		}
	}
	return true
}

// v63Down drops both columns, guarded by each as v63Up is.
func v63Down(tx *sql.Tx) error {
	for _, c := range v63Columns {
		has, err := v63HasColumn(tx, c.table)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` DROP COLUMN changeover_paired_staging`); err != nil {
			return fmt.Errorf("drop %s.changeover_paired_staging: %w", c.table, err)
		}
	}
	return nil
}
