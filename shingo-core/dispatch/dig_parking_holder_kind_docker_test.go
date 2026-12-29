//go:build docker

package dispatch

import (
	"errors"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestRightOfWay_NamesTheKindOfHolderItWasRefusedBy: a dig must not plan into a
// lane another dig holds, and a dig row that is not an excavation's (an in-lane
// move's from before moves held the shared row) removes the lane the same way.
// Both sub-tests assert the dig is refused; DigParkingHeldError names the two
// apart, since a reshuffle finishes and the other row goes with its own order.
//
// MUTATION: hardcode HolderIsExcavation to true in digHeldParking; the
// source-lock sub-test fails on the rendered sentence.
//
// Scar: the sentence once named a source lock as "held by dig N", an
// excavation never planned, in the wait and the recovery row.
func TestRightOfWay_NamesTheKindOfHolderItWasRefusedBy(t *testing.T) {
	t.Parallel()

	t.Run("a source lock refuses the dig and is not called an excavation", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		newTestDispatcher(t, db, testdb.NewSuccessBackend())
		grp, dug, park, _, dugSlots, _, bp := setupDwellGroup(t, db, "ROWSRC", 4, false)
		createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "ROWSRC-BLK")
		createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "ROWSRC-TGT")

		digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rowsrc-dig" })
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rowsrc-holder" })
		testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, holder.ID, reservations.ModeDig,
			reservations.Anyone, nil, reservations.BySourceLock, park.ID), "plant the source lock")

		_, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(digger), noClaimantYet, nil)
		var held *DigParkingHeldError
		if !errors.As(err, &held) {
			t.Fatalf("findShuffleSlots err = %v, want a DigParkingHeldError. §R.101's source lock is "+
				"an exclusive hold and right of way must still remove the lane — a dig planning into "+
				"a lane a demand has resolved onto is the refusal this rule exists to make", err)
		}
		if held.HolderIsExcavation {
			t.Errorf("right of way reported lane %s as held by an EXCAVATION. Order %d holds it as a "+
				"§R.101 source lock: no reshuffle was planned, none will run, and the sentence this "+
				"renders — %q — sends the operator looking for a dig that does not exist. The two "+
				"also clear differently: a reshuffle finishes, this one ends when one already-"+
				"dispatched robot carries one bin out",
				held.Lane, holder.ID, held.Error())
		}
		if held.HolderID != holder.ID {
			t.Errorf("holder = %d, want %d — the wait names an order to go and look at, so a wrong "+
				"id is worse than none", held.HolderID, holder.ID)
		}
	})

	t.Run("a real excavation still refuses the dig AND is still called one", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
		grp, dug, park, _, dugSlots, _, bp := setupDwellGroup(t, db, "ROWDIG", 4, false)
		createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "ROWDIG-BLK")
		createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "ROWDIG-TGT")

		digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rowdig-dig" })
		sibling := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rowdig-sibling" })
		if !d.laneLock.TryLock(park.ID, sibling.ID) {
			t.Fatal("the sibling dig could not take the parking lane")
		}

		_, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(digger), noClaimantYet, nil)
		var held *DigParkingHeldError
		if !errors.As(err, &held) {
			t.Fatalf("findShuffleSlots err = %v, want a DigParkingHeldError — this is §R.61's "+
				"original case and the split must not have cost it", err)
		}
		if !held.HolderIsExcavation {
			t.Errorf("right of way reported lane %s, held by dig %d, as an ordinary source lock. "+
				"Without this the test above is satisfied by a split that has collapsed the other "+
				"way round and every dig-versus-dig standoff loses its name", held.Lane, sibling.ID)
		}
	})
}
