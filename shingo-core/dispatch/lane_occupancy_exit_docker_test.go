//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops pins that a robot's
// occupancy row goes when it picks and drives out of a corridor, not at its
// dropoff, which can be a line delivery minutes away: (a) the row goes, (b) only
// that lane's row, (c) the robot waiting at the lane's mark goes in.
// HandleTransitForLaneGate's doc holds the trade and what to build if it bites.
//
// Scar: on the lane-stress rig a robot picked from a lane and drove on to its next
// gate point with its row left behind; four more queued at that mouth were refused
// lane-occupied by an order that had left, and the holder queued behind its own
// stale row. Five robots in front of an empty lane.
//
// MUTATION: drop the releaseOccupancyOnExit call from HandleTransitForLaneGate:
// (a) the row survives the exit and (c) the waiter is still refused.
func TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	lane, park, w, p, _ := clearLaneFixture(t, db, "EXITOCC")
	line := lineNode(t, db, "EXITOCC-LINE")

	// THE LEAVER: an order that entered the lane and is picking a bin OUT of it.
	// Its own dropoff is elsewhere and minutes away, which is the whole point.
	leaver := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[0].Name
		o.DeliveryNode = line.Name
		o.Status = "in_transit"
	})
	if err := d.TakeLaneOccupancy(leaver.ID, w[0]); err != nil {
		t.Fatalf("seed the leaver's occupancy: %v", err)
	}
	occ, err := reservations.OccupantsOf(db.DB, lane.ID)
	if err != nil || len(occ) != 1 {
		t.Fatalf("precondition: lane should have exactly one occupant, got %v (err %v)", occ, err)
	}

	// THE WAITER: gate-staged at the same lane's mark, refused by the leaver.
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	waiter := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, lane))
	if !IsGateStaged(waiter) {
		t.Fatalf("the waiter is not gate-staged (wait_index=%d vendor=%q)",
			waiter.WaitIndex, waiter.VendorOrderID)
	}
	markStaged(t, db, waiter.ID)
	d.EvaluateLaneReleases(lane.ID)

	parked, err := db.GetOrder(waiter.ID)
	if err != nil {
		t.Fatalf("reload waiter: %v", err)
	}
	if parked.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("waiter cause = %q, want %q — the fixture is not reproducing a lane-occupied refusal",
			parked.QueueCause, CauseLaneOccupied)
	}
	if n := appendsTo(backend, waiter.VendorOrderID); n != 0 {
		t.Fatalf("the waiter already has %d tail append(s) — it is not actually waiting", n)
	}

	// ── THE LEAVER PICKS AND DRIVES OUT. No dropoff — that is minutes away. ──
	// No bin is seeded in the lane: an unclaimed bin in front of the waiter's
	// slot is a wall, answered with a heal dig whose lock refuses the waiter
	// for another reason. The exit signal resolves its lane from the node id.
	d.HandleTransitForLaneGate(leaver.ID, w[0].ID)
	// The exit handler releases the row and does not wake the lane; the
	// pickout's own subscriber does, one group pass per event, replayed here
	// as the engine runs it (c2cPickout).
	c2cPickout(d, w[0].ID)

	// (a) THE ROW GOES WITH THE ROBOT.
	occ, err = reservations.OccupantsOf(db.DB, lane.ID)
	if err != nil {
		t.Fatalf("read occupants: %v", err)
	}
	for _, o := range occ {
		if o == leaver.ID {
			t.Errorf("the leaver still holds occupancy on the lane it just picked out of. Its next " +
				"drop is at a line node minutes away, and until then this row refuses every other " +
				"entrant to a corridor nobody is in")
		}
	}

	// (b) AND ONLY THAT LANE'S ROW. An order can be inside two corridors across
	// its plan, and leaving one says nothing about the other — so the release is
	// per-lane. ReleaseAllOccupancy here would drop a presence that is still true,
	// which is the same error as the stale row in the other direction.
	if err := d.TakeLaneOccupancy(leaver.ID, w[0], p[0]); err != nil {
		t.Fatalf("take occupancy on both lanes for the scoping check: %v", err)
	}
	d.HandleTransitForLaneGate(leaver.ID, w[0].ID) // exits the WALL lane only

	stillIn, err := reservations.OccupantsOf(db.DB, park.ID)
	if err != nil {
		t.Fatalf("read park-lane occupants: %v", err)
	}
	held := false
	for _, o := range stillIn {
		if o == leaver.ID {
			held = true
		}
	}
	if !held {
		t.Errorf("leaving lane %s also dropped the leaver's presence in %s, which it has not left. "+
			"Presence is per-corridor; a per-order release makes a lane read empty while a robot is "+
			"still in it — the collision the row exists to prevent", lane.Name, park.Name)
	}

	// (c) THE WAITER GOES IN. This is the assertion that matters: the lane being
	// free is invisible until somebody re-asks, and the release is the last thing
	// that happens in the leaver's visit — every event it emitted fired while the
	// row was still there.
	if n := appendsTo(backend, waiter.VendorOrderID); n == 0 {
		after, err := db.GetOrder(waiter.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(waiter.ID)")
		t.Fatalf("the waiter never went in after the lane emptied — status %s, cause %q. The "+
			"corridor is free and the robot at its mark was not told; on a quiet lane nothing else "+
			"will tell it", after.Status, after.QueueCause)
	}
}

// TestOccupancy_ExitReleasesTheLEGsRowNotItsParents pins the exit release on a
// compound dig's legs. A compound's mouth row is taken and released by the parent
// (laneOwnerFor routes a leg's mouth release there), but occupancy is taken per
// leg at the leg's dispatch, because presence is about the robot physically
// inside; the delete matches `order_id`, so a release keyed on the parent matches
// nothing for a leg. The parentless leaver of the test above cannot tell the two
// apart.
//
// MUTATION: pass `owner` instead of the order to releaseOccupancyOnExit in
// HandleTransitForLaneGate: (a) fails with the leg's row on the lane, (b) with the waiter refused.
func TestOccupancy_ExitReleasesTheLEGsRowNotItsParents(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	lane, _, w, _, _ := clearLaneFixture(t, db, "LEGOCC")
	line := lineNode(t, db, "LEGOCC-LINE")

	// A dig: a parent in `reshuffling` and the leg that is actually in the lane.
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[0].Name
		o.DeliveryNode = line.Name
		o.Status = StatusReshuffling
	})
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[0].Name
		o.DeliveryNode = line.Name
		o.Status = "in_transit"
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
	})
	if leg.ParentOrderID == nil || *leg.ParentOrderID != parent.ID {
		t.Fatalf("fixture: the leg is not a child (parent=%v) — this test is only a test while it is",
			leg.ParentOrderID)
	}

	// Occupancy is taken keyed on the leg, as the leg's dispatch takes it.
	if err := d.TakeLaneOccupancy(leg.ID, w[0]); err != nil {
		t.Fatalf("seed the leg's occupancy: %v", err)
	}

	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	waiter := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, lane))
	markStaged(t, db, waiter.ID)
	d.EvaluateLaneReleases(lane.ID)
	parked, err := db.GetOrder(waiter.ID)
	if err != nil {
		t.Fatalf("reload waiter: %v", err)
	}
	if parked.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("waiter cause = %q, want %q — the fixture is not reproducing a lane-occupied refusal",
			parked.QueueCause, CauseLaneOccupied)
	}

	// The LEG picks and drives out. The event carries the leg's id, as the real
	// emitter does — the bin was picked by the leg, not by its parent.
	d.HandleTransitForLaneGate(leg.ID, w[0].ID)
	// The exit handler releases the row; the pickout's own subscriber wakes
	// the lane, replayed here as the engine runs it (c2cPickout).
	c2cPickout(d, w[0].ID)

	// (a) THE LEG'S ROW GOES.
	occ, err := reservations.OccupantsOf(db.DB, lane.ID)
	if err != nil {
		t.Fatalf("read occupants: %v", err)
	}
	for _, o := range occ {
		if o == leg.ID {
			t.Errorf("dig leg %d (parent %d) still holds occupancy on the lane it just picked out "+
				"of. Releasing under the PARENT's id deletes nothing — the row is the leg's — so the "+
				"corridor stays occupied by a robot that has gone, which is the five-robot jam on the "+
				"population that produces most of it", leg.ID, parent.ID)
		}
	}

	// (b) AND THE WAITER GOES IN. The row being gone is bookkeeping; this is the
	// floor behaviour the whole fix exists for.
	if n := appendsTo(backend, waiter.VendorOrderID); n == 0 {
		after, err := db.GetOrder(waiter.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(waiter.ID)")
		t.Fatalf("the waiter never went in after the dig leg left — status %s, cause %q",
			after.Status, after.QueueCause)
	}
}
