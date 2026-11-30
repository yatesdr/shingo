//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// compound_admission_docker_test.go — AdvanceCompoundOrder delegates to
// admission, the whole "may this move happen now" question, not only "is anyone
// inside the lane". The occupancy behaviour is characterised by
// TestCompound_TwoChildrenInFlightAtOnce and TestCompound_LaneGateHoldsWhileOccupied
// (compound_concurrency_test.go).

// TestCompound_ChildWaitsForADigOnItsDestinationLane pins that a leg waits for a
// foreign dig on its destination lane. A dig claims a lane for a whole reshuffle
// without putting anybody inside it, so an occupancy-only read sends the leg in to
// place a blocker into a lane another reshuffle holds. Destinations are chosen at
// plan time from ListChildNodesUnlocked, but moves are committed one at a time, so
// a later move's lane can be claimed in the interval. The dig on the leg's own
// parent still admits (TestCompound_ChildStillPassesItsOwnParentsDig).
//
// MUTATION: revert the call to an occupancy-only read: the leg dispatches into a lane another reshuffle holds.
func TestCompound_ChildWaitsForADigOnItsDestinationLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)

	// The lane this compound digs OUT of, and the lane it places blockers INTO.
	_, srcLaneID, srcSlot := gatedLane(t, db, "CADM-SRC", "")
	_, _, dstSlot := gatedLane(t, db, "CADM-DST", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-parent"
		o.StationUID = "line-1"
		o.Status = protocol.StatusReshuffling
	})
	// The parent owns the source lane's dig — its own legs must still pass.
	if err := reservations.AcquireLanes(db.DB, parent.ID, reservations.ModeDig, "test", srcLaneID); err != nil {
		t.Fatalf("parent dig on the source lane: %v", err)
	}
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-child"
		o.StationUID = "line-1"
		o.OrderType = protocol.OrderTypeMove
		o.Status = StatusPending
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.SourceNode = srcSlot.Name
		o.DeliveryNode = dstSlot.Name
	})

	// Baseline: with no foreign claim the leg goes. This is what makes the
	// refusal below attributable to the dig rather than to the fixture.
	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance (baseline): %v", err)
	}
	if !inFlight(t, db, child.ID) {
		fresh, err := db.GetOrder(child.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(child.ID)")
		t.Fatalf("the leg did not dispatch even with both lanes free (status %s) — the fixture never "+
			"reaches the check under test", fresh.Status)
	}

	// The real case, on fully separate lanes: a shared destination lane would
	// be refused by the baseline leg's occupancy, and a shared source lane by
	// the source dig parent2 does not own. Two scenarios, two sets of lanes.
	_, srcLane2, srcSlot2 := gatedLane(t, db, "CADM-SRC2", "")
	_, dstLane2, dstSlot2 := gatedLane(t, db, "CADM-DST2", "")

	parent2 := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-parent2"
		o.StationUID = "line-1"
		o.Status = protocol.StatusReshuffling
	})
	// parent2 owns its own source dig, exactly as parent did — so the source lane
	// is not what refuses.
	if err := reservations.AcquireLanes(db.DB, parent2.ID, reservations.ModeDig, "test", srcLane2); err != nil {
		t.Fatalf("parent2 dig on its source lane: %v", err)
	}
	// A STRANGER holds the destination lane, and puts nobody inside it.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "cadm-stranger" }, asDispatched) // a lane holder is dispatched
	if err := reservations.AcquireLanes(db.DB, stranger.ID, reservations.ModeDig, "test", dstLane2); err != nil {
		t.Fatalf("stranger dig on the destination lane: %v", err)
	}

	child2 := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-child2"
		o.StationUID = "line-1"
		o.OrderType = protocol.OrderTypeMove
		o.Status = StatusPending
		o.ParentOrderID = &parent2.ID
		o.Sequence = 1
		o.SourceNode = srcSlot2.Name
		o.DeliveryNode = dstSlot2.Name
	})

	// Both guards: nobody is inside either lane, so occupancy cannot be what
	// answers, and the source dig belongs to this compound.
	for _, g := range []struct {
		name string
		lane int64
	}{{"source", srcLane2}, {"destination", dstLane2}} {
		occRaw, err := reservations.OccupantsOf(db.DB, g.lane)
		if occ := testutil.Must(t, occRaw, err, "reservations.OccupantsOf(db.DB, g.lane)"); len(occ) != 0 {
			t.Fatalf("%s lane has occupants %v — an occupancy-only read would refuse for the wrong "+
				"reason and this test would pass without the dig check", g.name, occ)
		}
	}

	if err := d.AdvanceCompoundOrder(parent2.ID); err != nil {
		t.Fatalf("advance (dig on destination): %v", err)
	}
	if inFlight(t, db, child2.ID) {
		t.Error("the leg was dispatched into a lane a DIFFERENT reshuffle holds the dig on. Nobody is " +
			"inside that lane, so occupancy alone cannot see this — a dig claims the lane for the " +
			"whole reshuffle, and placing a blocker into it puts a second robot in a corridor one " +
			"order was promised exclusively")
	}
}

// TestCompound_ChildStillPassesItsOwnParentsDig pins the exemption, so the change
// above cannot be read as "digs now block legs": a leg parked behind its own
// parent's dig deadlocks, because that dig clears only when the leg completes.
//
// MUTATION: delete the !d.ownsDig term from admitLane's dig arm: this fires, and
// so does the baseline arm above.
func TestCompound_ChildStillPassesItsOwnParentsDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	_, laneID, slot := gatedLane(t, db, "CADM-OWN", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-own-parent"
		o.StationUID = "line-1"
		o.Status = protocol.StatusReshuffling
	})
	if err := reservations.AcquireLanes(db.DB, parent.ID, reservations.ModeDig, "test", laneID); err != nil {
		t.Fatalf("parent dig: %v", err)
	}
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cadm-own-child"
		o.StationUID = "line-1"
		o.OrderType = protocol.OrderTypeMove
		o.Status = StatusPending
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.SourceNode = slot.Name
		o.DeliveryNode = sd.LineNode.Name
	})

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !inFlight(t, db, child.ID) {
		fresh, err := db.GetOrder(child.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(child.ID)")
		t.Fatalf("the leg was held behind its OWN parent's dig (status %s). That dig only clears when "+
			"this leg completes, so holding it here is a deadlock — the lock exists to let this work "+
			"run, not to keep it out", fresh.Status)
	}
}
