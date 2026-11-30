//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/reservations"
)

// stealChildBeforeTheHand makes the CAS loss DETERMINISTIC instead of racing
// for it.
//
// The window this exercises is real but narrow: two callers resolve to the same
// child (GetNextChildOrder selects the first leg awaiting the fleet … LIMIT 1),
// both clear admission, and then exactly one of their compare-and-swaps matches
// a row. Reproducing that with goroutines gives a test that passes identically
// whether or not the interleaving ever occurred — the vacuous shape
// compound_concurrency_test.go's header warns about.
//
// So the winner is played at the pre-hand seam (SetPreHandHook), which is
// precisely where a winning caller's hand lands: after this caller read the
// child and before its own hand. The claim is the hand's ask CAS (it writes no
// status), and the occupancy row is taken in the same hand, so the winner opens
// the child's ask and takes its occupancy row. This caller's ask CAS then finds
// an ask already open and returns ConcurrentTransition. That is the loser's arm,
// entered on demand. The winner is stopped inside its create, so its ask stays
// open.
//
// It was a trigger on the occupancy insert, standing in for a winner's status
// write that landed after the take and before the CAS. The hand's CAS moved
// ahead of its occupancy take, so a trigger there fires after the caller's own
// CAS, matches no row, and the hand dispatches: the loss it stood for no longer
// happened.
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

// TestAdvanceCompound_CASLoserDoesNotClearWinnersOccupancy
//
// THE ROW IS SHARED, WHICH IS WHY THE LOSER MUST NOT TOUCH IT. AcquireOccupancy
// de-duplicates on (order_id, node_id) (its NOT EXISTS, store/reservations/mouth.go), and
// two callers contending for ONE child carry the SAME order_id. There is exactly
// one occupancy row, inserted by whichever caller got there first, and it is the
// winner's. ReleaseLaneOccupancy is order-keyed and deletes every occupancy row
// the order holds (lane_gate.go → mouth.go's ReleaseAllOccupancy), so a loser that
// releases deletes the only row there is.
//
// The winner then dispatches into a lane that reads EMPTY to the next leg's
// admission check — which is the collision Hold B exists to prevent, and it
// matters more on this branch than it would have before: 488729e0 retired the
// sibling-in-flight guard, so the occupancy row is now the thing keeping two legs
// out of one lane.
//
// MUTATION: drop the IsConcurrentTransition guard in AdvanceCompoundOrder (make
// the release unconditional again) and this fails on the occupants assertion —
// the lane reads empty with the winner inside it.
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

// TestAdvanceCompound_StatusWriteFailureStillReleasesOccupancy is the other half,
// and it is the reason the guard is scoped to ConcurrentTransition rather than
// made an unconditional "never release".
//
// A transient failure on the status write is the arm that WEDGES: nothing else
// clears the row. Terminalization releases by order and the CAS-loss arm has a
// winner that consumes the row, but a child left `pending` holding its own
// occupancy is a lane that reads busy — busy with the very leg trying to enter —
// and no re-drive can clear it. AdvanceCompoundOrder's own comment (compound.go)
// states the rule: a hold is only fail-closed if the thing held can be released.
//
// The trigger here raises on the status write itself, so the write returns a
// plain DB error rather than ConcurrentTransition. The `dispatched` write is
// now the fleet's yes, after the hand (ask and occupancy) has committed and the
// fleet has taken the job: handoverToFleet cancels the job it cannot name,
// closes the ask, and commitToFleet's non-CAS arm releases the row. (A failure
// on the hand's own claim, the ask, rolls the occupancy back with the hand and
// never reaches the release.)
//
// MUTATION: widen the guard to `if false` (never release) and this fails — the
// lane stays occupied by a child that was never dispatched.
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
