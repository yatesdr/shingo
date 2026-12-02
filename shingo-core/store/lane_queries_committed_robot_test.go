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
	"shingocore/store/reservations"
)

// TestBurialGuard_APlanNeverBlocksACommittedRobot pins that for a store the
// fleet already has, a not-yet-sent demand's pending hold on a deeper bin is a
// plan, re-made on its next pass, and does not close the lane: the committed
// store enters. A store not yet sent is still refused.
//
// Scar: in a demo run, order 765's dig soft-reserved bin 24 at the back of
// Lane_04; order 779, gated into the lane in front of it, reached the waiting
// spot and was refused "lane closed to stores" 70 times; 765's own drop then
// found no slot, the free ones held by robots at the marks, 779 among them. Each
// waited on the other until the run ended 50 minutes on.
func TestBurialGuard_APlanNeverBlocksACommittedRobot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, _, slot2ID, slot3ID := laneFixture(t, db, "BG-COMMIT")

	target := testdb.CreateBinAtNode(t, db, "BIN-BG-COMMIT", slot3ID, "BIN-BG-COMMIT")
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status, o.QueueCode = "complex", protocol.StatusQueued, string(protocol.QueueWaitingForSlot)
	})
	testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status, o.ParentOrderID = "move", protocol.StatusConfirmed, &demand.ID
	})
	testutil.MustNoErr(t, reservations.Acquire(db.DB, demand.ID, demand.ID, target.ID, "dig birth"), "the dig's soft hold")

	committed := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status, o.VendorOrderID = "complex", protocol.StatusStaged, "sg-commit-1"
	})
	// PAPER, NOT ARMOR: a gated group drop holds its
	// pencilled slot as a pending groupRoom row until release, so a robot at the
	// group's spot holds no confirmed slot anywhere. It is committed because the
	// fleet has it and it holds a slot row in this lane's group.
	testutil.MustNoErr(t, reservations.AcquireSlot(db.DB, committed.ID, slot2ID, reservations.GroupRoomTag),
		"the robot's paper")

	got, err := db.FindStoreSlotInLaneExcluding(laneID, committed.ID)
	if err != nil {
		t.Fatalf("release of the committed robot: %v — a never-sent demand's pending hold closed the lane "+
			"to a robot already holding a confirmed slot in it", err)
	}
	if got.ID != slot2ID {
		t.Fatalf("store slot = %s, want its own confirmed slot %d", got.Name, slot2ID)
	}

	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status = "store", protocol.StatusQueued
	})
	if got, err := db.FindStoreSlotInLaneExcluding(laneID, stranger.ID); err == nil && got.ID != slot2ID {
		t.Fatalf("an unsent store was offered %s in front of the dug-for bin — the naked-target window is open again", got.Name)
	} else if err != nil && !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("an unsent store's refusal = %v, want ErrLaneClosedByClaim", err)
	}
}

// TestBurialGuard_AnUnsentOrdersAimIsAPlan is the aim's half of the same
// principle. A never-sent order resolved onto a bin (bin_id and source_node on
// the bin's slot) is a plan like a pending hold: it re-makes on its next pass,
// so it does not close the lane to a robot holding a confirmed slot there. A
// holder the fleet has is moving, and its aim still closes the lane to
// everyone. Choosing a slot still respects every plan: an unsent store is
// refused in front of the aimed bin.
//
// MUTATION: drop "AND NOT (AwaitingFleet)" from ComingForBinCommittedSQL's aim
// arm; the committed robot is refused by the unsent aim.
func TestBurialGuard_AnUnsentOrdersAimIsAPlan(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, _, slot2ID, slot3ID := laneFixture(t, db, "BG-AIM")
	slot3, err := db.GetNode(slot3ID)
	testutil.MustNoErr(t, err, "read the target slot")

	target := testdb.CreateBinAtNode(t, db, "BIN-BG-AIM", slot3ID, "BIN-BG-AIM")
	aimer := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status = "retrieve", protocol.StatusQueued
		o.SourceNode = slot3.Name
		o.HoldFromBirth(target.ID)
	})

	committed := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status, o.VendorOrderID = "complex", protocol.StatusStaged, "sg-aim-1"
	})
	testutil.MustNoErr(t, reservations.AcquireSlot(db.DB, committed.ID, slot2ID, "hand"), "the robot's slot")
	testutil.MustNoErr(t, reservations.ConfirmSlot(db.DB, committed.ID, slot2ID), "confirmed in its hand")

	got, err := db.FindStoreSlotInLaneExcluding(laneID, committed.ID)
	if err != nil {
		t.Fatalf("release of the committed robot: %v — a never-sent order's aim closed the lane to a robot "+
			"already holding a confirmed slot in it", err)
	}
	if got.ID != slot2ID {
		t.Fatalf("store slot = %s, want its own confirmed slot %d", got.Name, slot2ID)
	}

	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.Status = "store", protocol.StatusQueued
	})
	if got, err := db.FindStoreSlotInLaneExcluding(laneID, stranger.ID); err == nil && got.ID != slot2ID {
		t.Fatalf("an unsent store was offered %s in front of an aimed bin — choosing a slot must respect every plan", got.Name)
	} else if err != nil && !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("an unsent store's refusal = %v, want ErrLaneClosedByClaim", err)
	}

	// The aimer is sent, claiming its bin in its hand: now it is moving, and the
	// lane is closed to the committed robot too.
	testutil.MustNoErr(t, reservations.Acquire(db.DB, aimer.ID, aimer.ID, target.ID, "hand"), "the aimer reserves its bin")
	testutil.MustNoErr(t, db.ClaimBin(target.ID, aimer.ID), "the aimer's hand claims its bin")
	testutil.MustNoErr(t, db.UpdateOrderVendor(aimer.ID, "sg-aim-0", "RUNNING", "AMR-1"), "send the aimer")
	_, err = db.Exec(`UPDATE orders SET status=$1 WHERE id=$2`, protocol.StatusDispatched, aimer.ID)
	testutil.MustNoErr(t, err, "mark the aimer dispatched")
	if got, err := db.FindStoreSlotInLaneExcluding(laneID, committed.ID); err == nil {
		t.Fatalf("the committed robot was offered %s in front of a bin a sent robot is coming for", got.Name)
	} else if !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("the committed robot's refusal = %v, want ErrLaneClosedByClaim", err)
	}
}
