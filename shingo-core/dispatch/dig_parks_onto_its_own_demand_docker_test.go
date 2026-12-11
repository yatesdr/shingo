//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestFindShuffleSlots_WillNotWallInABinAnOrderHasResolvedOnto pins that the
// shuffle pool refuses the slots in front of a bin a live order has resolved onto
// through bin_id, with no claim on it. A claim is taken and released around each
// movement; bin_id is the resolve's durable record, so a claim-only guard is blind
// the whole time an order waits to be dispatched. The fixture: a parking lane with
// a bin at the back, a live order aiming at it by bin_id, and a dig needing parking.
//
// Scar: on the lane-stress rig a dig parked its first blocker at the back of a
// parking lane; its own demand resolved onto that bin, and the dig's next leg
// parked two slots in front of it. The demand sat staged under lane-target-buried
// for the rest of the run.
//
// MUTATION: drop the ComingForBinSQL (bin_id) clause from SlotsBlockedByHardClaims: the pool offers the slots in front again.
func TestFindShuffleSlots_WillNotWallInABinAnOrderHasResolvedOnto(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, park, _, dugSlots, parkSlots, bp := setupDwellGroup(t, db, "AIMBURY", 4, false)

	// The dig's lane: a blocker in front of a target, so there is something to dig.
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "AIMBURY-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "AIMBURY-TGT")

	// THE PARKED BLOCKER, at the back of the parking lane, exactly where a dig's
	// deepest-first pass puts one. Unclaimed, because a leg lets go of a bin when
	// it places it.
	parked := createTestBinAtNode(t, db, bp.Code, parkSlots[len(parkSlots)-1].ID, "AIMBURY-PARKED")
	reloaded, err := db.GetBin(parked.ID)
	testutil.MustNoErr(t, err, "reload the parked bin")
	if reloaded.ClaimedBy != nil {
		t.Fatalf("the parked bin is claimed by order %d — the fixture is not the specimen. The whole "+
			"point is a bin between claims", *reloaded.ClaimedBy)
	}

	// AND THE DEMAND THAT HAS RESOLVED ONTO IT. bin_id and source_node are what a
	// resolve writes; the claim is not held while it waits to be dispatched.
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "aimbury-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusQueued
		o.SourceNode = parkSlots[len(parkSlots)-1].Name
		o.HoldFromBirth(parked.ID)
	})

	// The pool the dig would be offered, asked exactly as planUnbury asks it.
	slots, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(demand), noClaimantYet, nil)

	// Every slot in that lane is in front of the bin, so a correct pool offers
	// none of them; with no other parking in this group the answer is
	// congestion, which waits and retries.
	for _, s := range slots {
		if s.ParentID != nil && *s.ParentID == park.ID {
			t.Fatalf("the pool offered %s, which is in front of %s — the bin order %d has resolved "+
				"onto (bin_id %d, source_node %s). Parking there walls that order out of the bin it "+
				"is coming for, and the order has no way to say so: it is not holding a claim, it is "+
				"waiting to be dispatched. This is the rig's own burial, reproduced",
				s.Name, parkSlots[len(parkSlots)-1].Name, demand.ID, parked.ID, demand.SourceNode)
		}
	}
	if err == nil && len(slots) == 0 {
		t.Fatal("findShuffleSlots returned no slots and no error — a shortfall must name itself, or " +
			"the caller cannot tell congestion from geometry")
	}

	// AND THE PROTECTION ENDS WITH THE ORDER, not with the bin. bin_id survives
	// terminalization where claimed_by does not, so without a liveness test on the
	// holder this would wall the lane off forever.
	testutil.MustNoErr(t, db.FailOrderAtomic(demand.ID, "demand went away"), "cancel the demand")
	after, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(demand), noClaimantYet, nil)
	testutil.MustNoErr(t, err, "ask for parking again after the demand was cancelled")
	if len(after) == 0 {
		t.Fatal("the parking lane is still excluded after the order aiming at the bin was cancelled. " +
			"bin_id is not reaped the way claimed_by is, so a terminal order's aim would protect a " +
			"bin for the life of the plant")
	}
}
