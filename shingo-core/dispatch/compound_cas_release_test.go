//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/reservations"
)

// stealChildBeforeTheHand makes the CAS loss deterministic instead of racing for
// it. Two callers resolve to the same child (GetNextChildOrder … LIMIT 1), both
// clear admission, and exactly one compare-and-swap matches a row; goroutines
// would pass whether or not that interleaving occurred. So the winner is played
// at the pre-hand seam (SetPreHandHook), where a winning caller's hand lands: it
// opens the child's ask and takes its occupancy row, the same hand. This caller's
// ask CAS then finds an ask open and returns ConcurrentTransition, the loser's
// arm. The winner is stopped inside its create, so its ask stays open.
func stealChildBeforeTheHand(t *testing.T, d *Dispatcher, db *store.DB, childID, laneID int64) {
	t.Helper()
	const winnerJob = "sg-winner-of-the-child"
	stolen := false
	d.SetPreHandHook(func(orderID int64) {
		if orderID != childID || stolen {
			return
		}
		stolen = true
		res, err := db.DB.Exec(`UPDATE orders SET asked_vendor_order_id = $2
			WHERE id = $1 AND status = 'pending' AND asked_vendor_order_id = ''`, childID, winnerJob)
		testutil.MustNoErr(t, err, "the winner opens the child's ask")
		if n, rerr := res.RowsAffected(); rerr != nil || n != 1 {
			t.Fatalf("the winner's ask CAS matched %d rows (%v), want 1", n, rerr)
		}
		_, err = reservations.AcquireOccupancy(db.DB, childID, laneID)
		testutil.MustNoErr(t, err, "the winner takes the child's occupancy row")
	})
	testdb.ExpectAskLeftOpen(t, "the winning caller is stopped inside its create")
}

// TestAdvanceCompound_CASLoserDoesNotClearWinnersOccupancy pins that the CAS
// loser leaves the occupancy row alone: AcquireOccupancy de-duplicates on
// (order_id, node_id) (its NOT EXISTS, store/reservations/mouth.go), and two
// callers contending for one child carry the same order_id, so the one row is the
// winner's. ReleaseLaneOccupancy is order-keyed (lane_gate.go → mouth.go's
// ReleaseAllOccupancy), so a loser that releases deletes it, and the winner
// dispatches into a lane that reads empty to the next leg's admission.
//
// MUTATION: make commitToFleet's release unconditional (drop its
// IsConcurrentTransition guard): the lane reads empty with the winner inside it.
func TestAdvanceCompound_CASLoserDoesNotClearWinnersOccupancy(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "CASREL")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	stealChildBeforeTheHand(t, d, db, children[0].ID, lane)

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance: %v", err)
	}

	// The child whose CAS was lost is the one the trigger stole: leg one.
	occ, err := reservations.OccupantsOf(db.DB, lane)
	if err != nil {
		t.Fatalf("occupants of lane %d: %v", lane, err)
	}
	if len(occ) != 1 || occ[0] != children[0].ID {
		t.Fatalf("lane occupants = %v, want exactly leg one (%d). The losing caller deleted the "+
			"WINNER's occupancy row — they share an order_id, so there is only one — and the lane "+
			"now reads empty to the next leg's admission check while the winner is inside it",
			occ, children[0].ID)
	}
}

// TestAdvanceCompound_StatusWriteFailureStillReleasesOccupancy pins the other
// half, why the guard is scoped to ConcurrentTransition rather than "never
// release": a child left pending holding its own occupancy is a lane busy with
// the leg trying to enter, and no re-drive clears it. The trigger raises on the
// `dispatched` write, the fleet's yes after the hand has committed and the fleet
// has taken the job: handoverToFleet cancels the job it cannot name and closes
// the ask, and commitToFleet's non-CAS arm releases the row.
//
// MUTATION: widen the guard to `if false` (never release): the lane stays occupied by a child never dispatched.
func TestAdvanceCompound_StatusWriteFailureStillReleasesOccupancy(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, _, lane, _ := twoLegCompound(t, db, "WRFAIL")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	stmts := []string{
		`CREATE OR REPLACE FUNCTION test_block_sourcing() RETURNS trigger AS $$
		 BEGIN
		   RAISE EXCEPTION 'injected status-write failure';
		 END; $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER test_block_sourcing BEFORE UPDATE ON orders
		 FOR EACH ROW WHEN (NEW.status='dispatched')
		 EXECUTE FUNCTION test_block_sourcing()`,
	}
	for _, s := range stmts {
		if _, err := db.DB.Exec(s); err != nil {
			t.Fatalf("install block-sourcing trigger: %v", err)
		}
	}

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance: %v", err)
	}

	occ, err := reservations.OccupantsOf(db.DB, lane)
	if err != nil {
		t.Fatalf("occupants of lane %d: %v", lane, err)
	}
	if len(occ) != 0 {
		t.Fatalf("lane occupants = %v, want none. The status write failed, so nothing was dispatched "+
			"and nothing is inside the lane — but the occupancy row survived, and no re-drive can "+
			"clear it: the lane is now permanently busy with a leg that never left `pending`", occ)
	}
}
