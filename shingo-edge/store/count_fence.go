package store

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// ReleaseCount writes a release's count onto the cart the press read (c,
// including none) while the seat holds it as read (processes.CarrierStands),
// and writes the RELEASE's row (row; Seat, Cart, Gen, Count, the rule's
// outcome and the pack it declares at, row.ReleaseFull read, filled here) in
// the same transaction. count nil is the seat's own; neither is floored.
// landed false (the seat changed, or has no runtime row) writes nothing; ref
// is the row's place.
// PIN: TestReleaseCount_WritesTheDeclaredCount, TestReleaseCountWithCursor_LandsOnlyOnTheCartRead
func (db *DB) ReleaseCount(c processes.Carrier, count *int, row stationlog.Release) (written int, ref stationlog.Ref, landed bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, ref, false, err
	}
	defer func() { _ = tx.Rollback() }()
	written, landed, err = releaseCount(tx, c, count)
	if err != nil || !landed {
		return written, ref, landed, err
	}
	row.Seat, row.Gen, row.Count = c.NodeID(), c.Epoch(), written
	if row.Rule != 0 {
		row.Out = protocol.Release(row.Settings, written)
		row.Declared = row.Out.DeclaredAt(row.ReleaseFull)
	}
	if bin, ok := c.BinID(); ok {
		row.Cart = bin
	}
	if ref, err = stationlog.AppendSeat(tx, stationlog.KindRelease, c.NodeID(), row); err != nil {
		return 0, stationlog.Ref{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, stationlog.Ref{}, false, err
	}
	return written, ref, true, nil
}

// releaseCount is ReleaseCount's statement, on ex.
func releaseCount(ex processes.DBTX, c processes.Carrier, count *int) (written int, landed bool, err error) {
	where, args := processes.CarrierStands(c)
	err = ex.QueryRow(`UPDATE process_node_runtime_states SET
		remaining_uop_cached=COALESCE(?, remaining_uop_cached),
		updated_at=datetime('now')
		WHERE `+where+`
		RETURNING remaining_uop_cached`,
		append([]any{count}, args...)...).Scan(&written)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("release count at node %d for %s: %w", c.NodeID(), c, err)
	}
	return written, true, nil
}
