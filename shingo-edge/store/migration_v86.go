package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 86: process_node_runtime_states.closed_cart, the cart a produce RELEASE
// closed at the seat, on the seat's own row (stationlog.AppendSeat writes it). v70 had
// moved it to the log, whose purge then had to keep a row for as long as the seat stayed
// closed. Up sets it for each seat with no cart open from the log's latest cart row
// (v70LogClosed). Down writes the RELEASE row of each seat closed that the log does not
// show closed, which v85's reader looks for, and drops the column.
// PIN: TestV86_UpDownUpKeepsEverySeatsClosedCart, TestV86_ARebuildOfTheSeatsKeepsTheClosedCart

// v86Column is the column as v86 adds it, and as a rebuild of the table by an earlier
// migration carries it (rebuildRuntime).
var v86Column = runtimeColumn{"closed_cart", "closed_cart INTEGER"}

func v86Up(tx *sql.Tx) error {
	has, err := runtimeHasAny(tx, []runtimeColumn{v86Column})
	if err != nil || has {
		return err
	}
	for _, q := range []string{
		`ALTER TABLE process_node_runtime_states ADD COLUMN ` + v86Column.decl,
		`UPDATE process_node_runtime_states AS s SET closed_cart = ` + v70LogClosed + ` WHERE s.active_bin_id IS NULL`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("put the closed carts on their seats' rows: %w", err)
		}
	}
	return nil
}

func v86Verify(q migrate.Querier) bool {
	has, err := runtimeHasAny(q, []runtimeColumn{v86Column})
	return err == nil && has
}

func v86Down(tx *sql.Tx) error {
	has, err := runtimeHasAny(tx, []runtimeColumn{v86Column})
	if err != nil || !has {
		return err
	}
	for _, q := range []string{
		releasesOf(v86Column.name),
		`ALTER TABLE process_node_runtime_states DROP COLUMN closed_cart`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("put the closed carts back in the log: %w", err)
		}
	}
	return nil
}
