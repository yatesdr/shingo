package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// v60LaterColumns is every column a migration above v60 adds to a table v60
// rebuilds, with the declaration it adds it by: v63's changeover_paired_staging
// on the quarantine, and v64's deleted_at on processes and operator_stations
// (TestRetiredChainReleaseRunsOnThisSchema: v60 re-runs after the release
// before it boots). A migration that adds a column to one of v60Rebuilds'
// tables adds it here.
func v60LaterColumns() []struct{ table, name, decl string } {
	var out []struct{ table, name, decl string }
	later := append([]struct{ table, decl string }{}, v63Columns...)
	for _, table := range v64Columns {
		later = append(later, struct{ table, decl string }{table, `deleted_at TEXT ` + v64ColumnNote})
	}
	for _, c := range later {
		for _, r := range v60Rebuilds {
			if r.table == c.table {
				name, _, _ := strings.Cut(c.decl, " ")
				out = append(out, struct{ table, name, decl string }{c.table, name, c.decl})
			}
		}
	}
	return out
}

// A table v60 rebuilds where its shape differs from what v60 leaves: the
// plants' foreign keys naming renamed-away tables and a quarantine column's
// type. SQLite has no ALTER for either.
type v60Rebuild struct {
	table   string
	indexes []string // the indexes this build knows on it
	ddl     string   // what v60 leaves, the table's name as %s
}

// v60ShapeDiffers is 1 when ?1's columns or foreign keys are not ?2's.
const v60ShapeDiffers = `SELECT EXISTS (
		SELECT name, upper(type), "notnull", dflt_value, pk FROM pragma_table_info(?1)
		EXCEPT SELECT name, upper(type), "notnull", dflt_value, pk FROM pragma_table_info(?2))
	OR EXISTS (
		SELECT name, upper(type), "notnull", dflt_value, pk FROM pragma_table_info(?2)
		EXCEPT SELECT name, upper(type), "notnull", dflt_value, pk FROM pragma_table_info(?1))
	OR EXISTS (
		SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list(?1)
		EXCEPT SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list(?2))
	OR EXISTS (
		SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list(?2)
		EXCEPT SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list(?1))`

// converge builds the table v60 leaves beside the live one and, only where the
// two differ, copies every row by column name, puts it in the live one's place
// and carries the AUTOINCREMENT sequence. A column, index or trigger this
// build does not know fails v60 whole: nothing is lost without a word.
//
// A column a migration above v60 adds to the table is this build's too
// (v60LaterColumns): when v60 runs again on a file a release below it
// reopened (its Verify fails), the table it builds gets that column as well,
// so the column is neither a difference nor unknown and its values are
// carried (TestRetiredChainReleaseRunsOnThisSchema).
func (r v60Rebuild) converge(tx *sql.Tx) error {
	next := r.table + "_v60"
	if _, err := tx.Exec(fmt.Sprintf(r.ddl, next)); err != nil {
		return fmt.Errorf("create %s: %w", next, err)
	}
	for _, c := range v60LaterColumns() {
		if c.table != r.table {
			continue
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, r.table, c.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + next + ` ADD COLUMN ` + c.decl); err != nil {
			return fmt.Errorf("add %s to %s: %w", c.name, next, err)
		}
	}
	var differs bool
	if err := tx.QueryRow(v60ShapeDiffers, r.table, next).Scan(&differs); err != nil {
		return fmt.Errorf("compare: %w", err)
	}
	if !differs {
		_, err := tx.Exec(`DROP TABLE ` + next)
		return err
	}

	live, err := txStrings(tx, `SELECT name FROM pragma_table_info(?)`, r.table)
	if err != nil {
		return err
	}
	known, err := txStrings(tx, `SELECT name FROM pragma_table_info(?)`, next)
	if err != nil {
		return err
	}
	var unknown []string
	for _, column := range live {
		if !slices.Contains(known, column) {
			unknown = append(unknown, "column "+column)
		}
	}
	attached, err := txStrings(tx, `SELECT type || ' ' || name FROM sqlite_master
		WHERE tbl_name = ? AND type IN ('index', 'trigger') AND sql IS NOT NULL ORDER BY name`, r.table)
	if err != nil {
		return err
	}
	for _, object := range attached {
		if name, ok := strings.CutPrefix(object, "index "); ok && slices.Contains(r.indexes, name) {
			continue
		}
		unknown = append(unknown, object)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("this build does not know its %s and will not rebuild over it: drop it by hand, or restore a backup; nothing was changed",
			strings.Join(unknown, ", "))
	}
	recreate, err := txStrings(tx, `SELECT sql FROM sqlite_master
		WHERE tbl_name = ? AND type = 'index' AND sql IS NOT NULL ORDER BY name`, r.table)
	if err != nil {
		return err
	}
	var seq sql.NullInt64
	err = tx.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = ?`, r.table).Scan(&seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read its sequence: %w", err)
	}

	columns := `"` + strings.Join(live, `", "`) + `"`
	for _, stmt := range []string{
		`INSERT INTO ` + next + ` (` + columns + `) SELECT ` + columns + ` FROM ` + r.table + ` ORDER BY rowid`,
		`DROP TABLE ` + r.table,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("copy: %w", err)
		}
	}
	if err := renameKeepingReferences(tx, next, r.table); err != nil {
		return err
	}
	for _, stmt := range recreate {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("recreate an index: %w", err)
		}
	}
	// The copy left the sequence at max(id), which hands a deleted row's id out
	// again to the rows that still name it.
	if seq.Valid {
		if _, err := tx.Exec(`DELETE FROM sqlite_sequence WHERE name = ?`, r.table); err != nil {
			return fmt.Errorf("carry its sequence: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)`, r.table, seq.Int64); err != nil {
			return fmt.Errorf("carry its sequence: %w", err)
		}
	}
	return nil
}

// renameKeepingReferences renames with legacy_alter_table held on, so no other
// table's stored REFERENCES clause follows the rename, refuses to run if the
// pragma did not take, and puts it back on every way out.
func renameKeepingReferences(tx *sql.Tx, from, to string) (err error) {
	var was int
	if err := tx.QueryRow(`PRAGMA legacy_alter_table`).Scan(&was); err != nil {
		return fmt.Errorf("read legacy_alter_table: %w", err)
	}
	if _, err := tx.Exec(`PRAGMA legacy_alter_table = ON`); err != nil {
		return fmt.Errorf("set legacy_alter_table: %w", err)
	}
	defer func() {
		if _, restoreErr := tx.Exec(fmt.Sprintf(`PRAGMA legacy_alter_table = %d`, was)); err == nil && restoreErr != nil {
			err = fmt.Errorf("restore legacy_alter_table: %w", restoreErr)
		}
	}()
	var on int
	if err := tx.QueryRow(`PRAGMA legacy_alter_table`).Scan(&on); err != nil {
		return fmt.Errorf("read legacy_alter_table back: %w", err)
	}
	if on != 1 {
		return fmt.Errorf("legacy_alter_table did not take: a rename would rewrite other tables' REFERENCES clauses")
	}
	if _, err := tx.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
