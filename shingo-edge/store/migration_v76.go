package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 76: a bin-return notice is kept per bin. Core sends one per bin
// a cancelled or failed order left (protocol.BinReturn, keyed by the order's
// uuid, naming the bin by its label), and bin_returns was keyed by the order
// alone, so an order that left two bins kept one notice and the second bin's
// returning was refused once the first read returned. v76 rebuilds the table
// keyed by (order_uuid, bin_label) (rebuildTable): every row is kept, each
// already one per order. Its down step (v76Down) keeps each order's latest
// notice and puts the key back: the others are gone, as the old key cannot
// hold them.
// PIN: TestV76_EveryNoticeStaysAndAnOrderHoldsOnePerBin, TestV76_TheDownStepKeepsEachOrdersLatest

// v76BinReturnsDDL is bin_returns as v76 leaves it.
const v76BinReturnsDDL = `CREATE TABLE bin_returns (
    order_uuid   TEXT,
    bin_label    TEXT NOT NULL DEFAULT '',
    payload_code TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL,
    destination  TEXT NOT NULL DEFAULT '',
    reason       TEXT NOT NULL DEFAULT '',
    updated_at   TEXT NOT NULL,
    PRIMARY KEY (order_uuid, bin_label)
)`

// v75BinReturnsDDL is bin_returns as v75 left it, for v76's down step.
const v75BinReturnsDDL = `CREATE TABLE bin_returns (
		order_uuid   TEXT PRIMARY KEY,
		bin_label    TEXT NOT NULL DEFAULT '',
		payload_code TEXT NOT NULL DEFAULT '',
		state        TEXT NOT NULL,
		destination  TEXT NOT NULL DEFAULT '',
		reason       TEXT NOT NULL DEFAULT '',
		updated_at   TEXT NOT NULL)`

// v76KeyedPerBin reports whether bin_returns' key holds bin_label.
func v76KeyedPerBin(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('bin_returns') WHERE name = 'bin_label' AND pk > 0`).Scan(&n)
	return n > 0, err
}

func v76Up(tx *sql.Tx) error {
	if done, err := v76KeyedPerBin(tx); err != nil || done {
		return err
	}
	return rebuildTable(tx, "bin_returns", v76BinReturnsDDL)
}

// v76Verify is false while bin_returns is keyed by the order alone.
func v76Verify(q migrate.Querier) bool {
	done, err := v76KeyedPerBin(q)
	return err == nil && done
}

// v76Down keeps, of each order's notices, the one updated last (the higher
// label on a tie), logs how many it deletes, and rebuilds the table keyed by
// the order.
func v76Down(tx *sql.Tx) error {
	if done, err := v76KeyedPerBin(tx); err != nil || !done {
		return err
	}
	res, err := tx.Exec(`DELETE FROM bin_returns WHERE rowid NOT IN (
		SELECT (SELECT r.rowid FROM bin_returns r WHERE r.order_uuid IS o.order_uuid
		         ORDER BY r.updated_at DESC, r.bin_label DESC LIMIT 1)
		  FROM (SELECT DISTINCT order_uuid FROM bin_returns) o)`)
	if err != nil {
		return fmt.Errorf("keep each order's latest notice: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("store: v76 down deletes %d bin-return notice(s), each an order's second bin or later", n)
	}
	return rebuildTable(tx, "bin_returns", v75BinReturnsDDL)
}

// rebuildTable puts ddl in table's place, in the caller's transaction: the
// live table is renamed aside (renameKeepingReferences, so no other table's
// REFERENCES clause follows it), ddl creates table under its own name, every
// row is copied by the columns both declare in rowid order, the aside copy is
// dropped, its indexes and triggers are made again from their stored text in
// the order they were made (the planner breaks a tie between indexes by it),
// and its AUTOINCREMENT sequence is carried. A live column ddl does not
// declare, or foreign_keys on (the DROP would cascade), fails it whole.
// PIN: TestRebuildTable_RefusesWhatWouldLoseAValue, TestV76_EveryNoticeStaysAndAnOrderHoldsOnePerBin, TestV77_TheCommentIsReplacedAndEveryOrderStays
func rebuildTable(tx *sql.Tx, table, ddl string) error {
	var enforced int
	if err := tx.QueryRow(`PRAGMA foreign_keys`).Scan(&enforced); err != nil {
		return fmt.Errorf("read foreign_keys: %w", err)
	}
	if enforced != 0 {
		return fmt.Errorf("foreign_keys is on: the rebuild of %s would cascade into the tables that name it", table)
	}
	attached, err := txStrings(tx, `SELECT sql FROM sqlite_master
		WHERE tbl_name = ? AND type IN ('index', 'trigger') AND sql IS NOT NULL ORDER BY rowid`, table)
	if err != nil {
		return fmt.Errorf("read %s's indexes and triggers: %w", table, err)
	}
	// sqlite_sequence is there once any AUTOINCREMENT table was made.
	var seq sql.NullInt64
	var sequences int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_sequence'`).Scan(&sequences); err != nil {
		return fmt.Errorf("read sqlite_sequence: %w", err)
	}
	if sequences > 0 {
		err = tx.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = ?`, table).Scan(&seq)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read %s's sequence: %w", table, err)
		}
	}
	aside := table + "_rebuild"
	if err := renameKeepingReferences(tx, table, aside); err != nil {
		return fmt.Errorf("set %s aside: %w", table, err)
	}
	if _, err := tx.Exec(ddl); err != nil {
		return fmt.Errorf("create %s: %w", table, err)
	}
	live, err := txStrings(tx, `SELECT name FROM pragma_table_info(?)`, aside)
	if err != nil {
		return err
	}
	declared, err := txStrings(tx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	var unknown, copied []string
	for _, c := range live {
		if slices.Contains(declared, c) {
			copied = append(copied, `"`+c+`"`)
		} else {
			unknown = append(unknown, c)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%s has columns this build does not know (%s): drop them by hand, or restore a backup; "+
			"nothing was changed", table, strings.Join(unknown, ", "))
	}
	columns := strings.Join(copied, ", ")
	for _, stmt := range append([]string{
		`INSERT INTO ` + table + ` (` + columns + `) SELECT ` + columns + ` FROM ` + aside + ` ORDER BY rowid`,
		`DROP TABLE ` + aside,
	}, attached...) {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("rebuild %s: %w", table, err)
		}
	}
	// The copy left the sequence at max(id), which would hand a deleted row's
	// id out again to the rows that still name it.
	if !seq.Valid {
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM sqlite_sequence WHERE name = ?`, table); err != nil {
		return fmt.Errorf("carry %s's sequence: %w", table, err)
	}
	if _, err := tx.Exec(`INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)`, table, seq.Int64); err != nil {
		return fmt.Errorf("carry %s's sequence: %w", table, err)
	}
	return nil
}
