package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// ReleaseCount writes a release's count onto the cart the press read (c,
// including none) while the seat holds it as read (processes.CarrierStands),
// and writes the RELEASE's row (row; Seat, Cart, Gen, Count, the rule's
// outcome and the pack it declares at, row.ReleaseFull read, filled here) in
// the same transaction. count nil is the cart's own: own, or with that nil the
// seat's; none is floored.
// landed false (the seat changed, or has no runtime row) writes nothing; ref
// is the row's place. The count it wrote over a bin's own is noted on order
// orderID's release intent (orders.NoteReleaseTook).
// PIN: TestReleaseCount_WritesTheDeclaredCount, TestReleaseCountWithCursor_LandsOnlyOnTheCartRead
func (db *DB) ReleaseCount(orderID int64, c processes.Carrier, count, own *int, row stationlog.Release) (written int, ref stationlog.Ref, landed bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, ref, false, err
	}
	defer func() { _ = tx.Rollback() }()
	bin, carried := c.BinID()
	var was int
	if own != nil {
		was, count = *own, cmp.Or(count, own)
	} else if count != nil && carried { // one with no count of its own declares the seat's
		err := tx.QueryRow(`SELECT remaining_uop_cached FROM process_node_runtime_states WHERE process_node_id=?`, c.NodeID()).Scan(&was)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, ref, false, fmt.Errorf("release count at node %d: read the count it writes over: %w", c.NodeID(), err)
		}
	}
	written, landed, err = releaseCount(tx, c, count)
	if err != nil || !landed {
		return written, ref, landed, err
	}
	row.Seat, row.Gen, row.Count = c.NodeID(), c.Epoch(), written
	if row.Rule != 0 {
		row.Out = protocol.Release(row.Settings, written)
		row.Declared = row.Out.DeclaredAt(row.ReleaseFull)
	}
	if carried {
		row.Cart = bin
	}
	if ref, err = stationlog.AppendSeat(tx, stationlog.KindRelease, c.NodeID(), row); err != nil {
		return 0, stationlog.Ref{}, false, err
	}
	if count == nil {
		was = written
	}
	if carried {
		if err := orders.NoteReleaseTook(tx, orderID, release.Took{Node: row.Node, Bin: bin, Gen: c.Epoch(),
			Count: was, Declared: written, LogEra: ref.Era, LogID: ref.ID}); err != nil {
			return 0, stationlog.Ref{}, false, fmt.Errorf("release count at node %d: note the count it wrote over: %w", c.NodeID(), err)
		}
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
