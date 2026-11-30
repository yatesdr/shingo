//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// A dig does not accuse the order its own lock is holding. claimantStopped is
// an age test on updated_at, and an order refused at a lane gate is never
// touched, so it ages into "stopped" however healthy it is. When the refusal
// is this dig's own exclusive hold, a CauseDigBlockerStopped alarm would send
// an engineer to a healthy holder; what has to move is the dig.
//
// Every case walks the claimant's updated_at back past the stall window first,
// so without the walled check each would be accused. The fixture builds its
// own group, lane, bins and orders.

// walledClaimant puts a claimant in the state the predicate reads: refused at a
// lane gate by an exclusive mouth hold, and stalled long enough that the age test
// would call it stopped. Both facts are written directly, because nothing in the
// ordinary lifecycle produces the pair on demand.
func walledClaimant(t *testing.T, db *store.DB, claimantID int64, cause QueueCause) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE orders SET queue_cause=$2 WHERE id=$1`, claimantID, string(cause))
	testutil.MustNoErr(t, err, "give the claimant its lane-gate refusal")
	stallClaimant(t, db, claimantID)
}

// TestSummonOwnDigs_AWalledBlockerIsNotAccused holds blockerIsWalledByThisDig's
// fork in parkOnClaimedBlocker: a stalled claimant refused by this dig's own
// lock gets CauseDigBlockerWaitsOnThisDig and no stopped-blocker alarm.
//
// MUTATION: delete the blockerIsWalledByThisDig fork from parkOnClaimedBlocker;
// every case gets CauseDigBlockerStopped and an alarm against a healthy order.
//
// Scar: on a sim plant a dig took a lane's mouth and, 27 ms later, the blocker
// at that mouth was granted to an order whose own pickup it was. The dig then
// waited for an order that could not reach the bin; both held a robot for 122
// sim-minutes while the board told an operator to sort out an order that was
// working correctly.
func TestSummonOwnDigs_AWalledBlockerIsNotAccused(t *testing.T) {
	t.Parallel()

	// Both refusal causes the predicate accepts.
	for _, cause := range []QueueCause{CauseLaneDigActive, CauseLaneHeldSource} {
		t.Run(string(cause), func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

			tag := "WALLED-" + strings.ToUpper(strings.ReplaceAll(string(cause), "-", ""))
			lane, entry, wallBin, claimant := claimedWallFixture(t, db, tag)
			dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID = tag + "-dweller"
				o.Status = protocol.StatusStaged
			})
			walledClaimant(t, db, claimant.ID, cause)

			// The dig's own lock is the wall: the excavation refusing the claimant is
			// the one being planned here.
			testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dweller.ID, reservations.ModeDig,
				reservations.ByExcavation, lane.ID), "take the excavation for the dweller")

			d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

			after := reloadOrder(t, db, dweller.ID)

			// (a) The cause names the deadlock, not a stalled holder: the two causes
			// carry different actions (resolve the holder, or release the lane).
			if after.QueueCause != string(CauseDigBlockerWaitsOnThisDig) {
				t.Fatalf("the wait is %q, want %q. Order %d holds bin %d and is refused with %q on "+
					"the very lane this dig holds: it is not stopped, it is walled, and an "+
					"engineer sent to resolve it finds nothing to fix.",
					after.QueueCause, CauseDigBlockerWaitsOnThisDig, claimant.ID, wallBin, cause)
			}

			// (b) No alarm against a healthy order, though the stall window would
			// have fired.
			if filed := stoppedBlockerAlarms(t, db, claimant.ID); len(filed) != 0 {
				t.Errorf("%d stopped-blocker alarm(s) filed against order %d, which is WALLED BY "+
					"THIS DIG and behaving correctly. One confirmed false alarm is what re-opened "+
					"this split; filing it again is the defect returning. Details: %v",
					len(filed), claimant.ID, filed)
			}
		})
	}
}

// TestSummonOwnDigs_AnUnwalledStoppedBlockerIsStillAccused is the control: the
// same stalled claimant and dig, but the claimant carries no lane-gate
// refusal, so the alarm still fires. A walled check that guessed true would
// hide a real stopped blocker.
func TestSummonOwnDigs_AnUnwalledStoppedBlockerIsStillAccused(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	lane, entry, _, claimant := claimedWallFixture(t, db, "UNWALLED")
	dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "unwalled-dweller"
		o.Status = protocol.StatusStaged
	})
	// Stalled, and the dig holds the lane, but the claimant carries no lane-gate
	// refusal, so nothing says this dig is why it stopped.
	stallClaimant(t, db, claimant.ID)
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dweller.ID, reservations.ModeDig,
		reservations.ByExcavation, lane.ID), "take the excavation for the dweller")

	d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

	after := reloadOrder(t, db, dweller.ID)
	if after.QueueCause != string(CauseDigBlockerStopped) {
		t.Fatalf("the wait is %q, want %q — a stalled holder with no lane-gate refusal is the "+
			"population the stopped-blocker alarm exists for, and suppressing it here would "+
			"hide a real fault", after.QueueCause, CauseDigBlockerStopped)
	}
	if filed := stoppedBlockerAlarms(t, db, claimant.ID); len(filed) != 1 {
		t.Fatalf("%d stopped-blocker alarm(s) filed against order %d, want exactly 1. The walled "+
			"check must be NARROW: it removes a named false alarm, not the alarm.",
			len(filed), claimant.ID)
	}
}

// TestSummonOwnDigs_ADigDoesNotAccuseItsOwnFamily holds the predicate's
// compound exclusion: a child working inside its own parent's dig is not
// walled by it, so a stall there is still reported, not called a deadlock.
func TestSummonOwnDigs_ADigDoesNotAccuseItsOwnFamily(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	lane, entry, _, claimant := claimedWallFixture(t, db, "OWNFAMILY")
	dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "ownfamily-dweller"
		o.Status = protocol.StatusStaged
	})
	walledClaimant(t, db, claimant.ID, CauseLaneDigActive)

	// The excavation is the claimant's own (excavator == claimantID), so
	// nothing external walls it.
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, claimant.ID, reservations.ModeDig,
		reservations.ByExcavation, lane.ID), "take the excavation for the claimant itself")

	d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

	after := reloadOrder(t, db, dweller.ID)
	if after.QueueCause == string(CauseDigBlockerWaitsOnThisDig) {
		t.Fatalf("the wait is %q, but the excavation on %s belongs to order %d itself. A holder "+
			"inside its own dig is not walled by it, and naming a deadlock here would hide a "+
			"real stall inside a compound.", after.QueueCause, lane.Name, claimant.ID)
	}
}
