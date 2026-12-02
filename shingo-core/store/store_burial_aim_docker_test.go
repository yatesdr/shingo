//go:build docker

package store_test

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestBurialGuard_RefusesInFrontOfABinAnOrderHasResolvedOnto pins the aim arm:
// a demand resolved onto a bin with no claim yet is coming for it, so a store
// is not offered the slot in front; burying it would leave the demand a wait
// with no releaser.
//
// Scar: on the lane-stress rig order 22 had resolved onto bin 30 at LSC_033;
// order 29, an unrelated store, took LSC_032 in front, walling 22 in.
//
// MUTATION: drop the aim term from findStoreSlot's burial clause and the slot in
// front is offered again. Dropping only its pick-step half passes here and
// breaks TestStoreBurst_DivertedOntoAMarkedLane_StagesInsteadOfParking.
func TestBurialGuard_RefusesInFrontOfABinAnOrderHasResolvedOnto(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, _, _, slot3ID := laneFixture(t, db, "BG-AIM")

	// The demand's bin, deepest, with the slots in front of it empty. NO CLAIM —
	// that is the whole fixture.
	bin := testdb.CreateBinAtNode(t, db, "PART-A", slot3ID, "BIN-BG-AIM")
	if b, err := db.GetBin(bin.ID); err != nil || b == nil || b.ClaimedBy != nil {
		t.Fatalf("the fixture bin is claimed (%v) — this test is about a bin between claims", err)
	}

	// THE DEMAND THAT HAS CHOSEN IT. bin_id and source_node together are what a
	// resolve writes, and both are needed: bin_id says which bin, source_node says
	// this order is coming TO that slot rather than having delivered something
	// there. No claim is held while it waits for a robot.
	slot3, err := db.GetNode(slot3ID)
	if err != nil || slot3 == nil {
		t.Fatalf("read the deep slot: %v", err)
	}
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusPending
		o.SourceNode = slot3.Name
		o.HoldFromBirth(bin.ID)
	})
	// The soft hold a resolve stamps bin_id with. A reservation alone does not
	// close the lane (TestBurialGuard_SoftHoldIsBuriable), so the aim is still
	// the only thing that can refuse here.
	testdb.ReserveBin(t, db, demand.ID, bin.ID)

	// FindStoreSlotInLane is owner-BLIND (excludeOrderID 0), so nothing here is
	// exempt and the burial clause is the only thing that can refuse.
	got, err := db.FindStoreSlotInLane(laneID)
	if err == nil {
		t.Fatalf("store slot = %s, with order %d's bin standing behind it. Storing there walls that "+
			"demand out of the bin it has already chosen, and it cannot object — it is not holding a "+
			"claim, it is waiting for a robot", got.Name, demand.ID)
	}
	if !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Errorf("err = %v, want ErrLaneClosedByClaim. The slot is empty and usable, so a caller told "+
			"the lane is FULL goes looking for room that exists; closed-by-claim is rare, "+
			"self-clearing and worth watching", err)
	}

	// ── AND IT ENDS WITH THE ORDER ──────────────────────────────────────────
	//
	// claimed_by is reaped when an order terminalizes and bin_id is not, so
	// without a liveness test on the holder a finished order's aim would close
	// this lane to stores for the life of the plant.
	testutil.MustNoErr(t, db.FailOrderAtomic(demand.ID, "demand went away"), "terminalize the demand")
	after, err := db.FindStoreSlotInLane(laneID)
	if err != nil || after == nil {
		t.Fatalf("the lane is still closed to stores (%v) after the only order aiming at that bin "+
			"reached a terminal status. Nothing is coming for it any more", err)
	}
}
