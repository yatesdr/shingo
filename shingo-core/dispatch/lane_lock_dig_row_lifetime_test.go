//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestDigRow_SurvivesChildPickup pins Hold A's lifetime: the dig's mouth row
// (mode dig, owned by the compound parent) survives a child's pickup. The
// per-visit handoff (HandleTransitForLaneGate → releaseOrderLaneFor, with
// laneOwnerFor resolving a child to its parent) is right for a plain order but
// must not eat a dig row, whose claim spans every leg; the exemption is the mode
// predicate in reservations.ReleaseLaneHandoff's DELETE. The fixture keeps a
// remaining leg holding the still-buried target, so the row survives because the
// dig still needs the lane (flip 2 releases a dig with nothing left in the lane).
//
// MUTATION: drop the mode predicate from ReleaseLaneHandoff's DELETE: this fires.
//
// Scar: the per-visit handoff and a dig's claim were one mode-blind delete.
// laneOwnerFor routes a child leg's block progress to the compound parent, so
// the first unbury leg's pickup matched the parent's dig row and deleted it,
// and every later leg ran with no durable claim on the lane. Nothing caught it:
// the resolver read dig locks from memory then. ReleaseLaneHandoff keeps dig
// rows.
func TestDigRow_SurvivesChildPickup(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, "LANE-DIGLIFE", 3)

	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) == 0 {
		t.Fatalf("list lane slots: %v (got %d)", err, len(slots))
	}
	pickupSlot := slots[0] // the mouth slot the first blocker is lifted out of

	parent := testdb.CreateOrder(t, db)
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
	})
	// THE REMAINING LEG, and the bin it has not fetched yet. It sits behind the
	// slot the first leg just emptied, which is what "the target is still buried"
	// means and why the lane is still the dig's.
	target := testdb.CreateBinAtNode(t, db, "PAYLOAD-A", slots[len(slots)-1].ID, "BIN-DIGLIFE-TGT")
	remaining := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.SourceNode = slots[len(slots)-1].Name
		o.HoldFromBirth(target.ID)
	})
	// AND IT HOLDS THE BIN IT POINTS AT. A dispatched leg has claimed its bin in its
	// hand (store.ClaimCompoundLegBinTx); a fixture that hand-builds a sent leg
	// has to do the same, or it describes a leg dispatched toward a bin nobody
	// holds — which the shared armor assertion correctly reports.
	testdb.ClaimBinForTest(t, db, target.ID, remaining.ID)

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	ll := NewLaneLockWithDB(db.DB)
	if !ll.TryLock(lane, parent.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}
	if got := digRowCount(t, db, lane); got != 1 {
		t.Fatalf("dig rows after TryLock = %d, want 1", got)
	}

	// The first unbury leg picks its blocker up out of the lane. The dig is not
	// over — the blocker is still in the robot's arms, the target is still buried,
	// and every remaining leg still needs the lane.
	d.HandleTransitForLaneGate(child.ID, pickupSlot.ID)

	if got := digRowCount(t, db, lane); got != 1 {
		t.Fatalf("dig rows after the first child's pickup = %d, want 1.\n"+
			"The reshuffle's claim on lane %d was deleted at leg one: the child's transit routed through "+
			"laneOwnerFor to the PARENT, and releaseOrderLaneFor drops any mouth row on that lane regardless "+
			"of mode. Hold A must span the whole reshuffle — every later leg is now running unclaimed.", got, lane)
	}
	// And the lock still reports the lane as held: with the rows the sole
	// authority, this is the count above asked through the lock.
	if !ll.IsLocked(lane) {
		t.Fatal("the lane must still be held after the first child's pickup — the dig is not over")
	}
	if got := ll.LockedBy(lane); got != parent.ID {
		t.Fatalf("lane owner = %d, want the compound parent %d", got, parent.ID)
	}
}

// TestPlainOrderRow_StillReleasedAtPickup is the control that keeps the fix
// narrow. The per-block early handoff is right for a plain order: an outbound
// hold exists so nothing else enters while the bin is being taken OUT, and once
// the bin has left the lane the hold has done its job. Exempting digs must not
// turn that off.
func TestPlainOrderRow_StillReleasedAtPickup(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, "LANE-PLAINLIFE", 3)

	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) == 0 {
		t.Fatalf("list lane slots: %v (got %d)", err, len(slots))
	}

	o := testdb.CreateOrder(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// An OUTBOUND hold: the shape a plain retrieve takes while lifting a bin out.
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, o.ID, reservations.ModeOutbound, "test", lane), "AcquireLanes")
	if got := mouthRowCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after acquire = %d, want 1", got)
	}

	d.HandleTransitForLaneGate(o.ID, slots[0].ID)

	if got := mouthRowCount(t, db, lane); got != 0 {
		t.Fatalf("mouth rows after a PLAIN order's pickup = %d, want 0 — the early handoff must keep "+
			"working for plain orders; only the dig mode is exempt", got)
	}
}

// mouthRowCount counts ALL active mouth rows on a lane, any mode — the dig-blind
// counterpart to digRowCount.
func mouthRowCount(t *testing.T, db *store.DB, laneID int64) int {
	t.Helper()
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	testutil.MustNoErr(t, err, "ActiveMouthRows")
	return len(rows)
}
