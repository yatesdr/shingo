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

// TestGatedLeg_TakesNoOccupancyOnTheLaneItStandsOutsideOf: a compound leg
// bound for a gated lane takes no occupancy row on it at dispatch. Its create
// sends the robot to the mark, outside the corridor, and the row belongs to
// the tail append that goes in (appendGateTail); the lane it picks from, which
// it is inside, holds its row. An unrelated order is then admitted to the
// gated lane.
//
// MUTATION: have the hand take occupancy on the leg's gated destination lane
// at dispatch; (2) and then (3) fail.
//
// Scar: on the lane-stress rig a leg's row on a lane it stood outside refused
// the one order that could empty a deeper slot, closing a ring of four orders
// frozen for 997 seconds; deleting that row unwedged all four.
func TestGatedLeg_TakesNoOccupancyOnTheLaneItStandsOutsideOf(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// Pick out of an ungated lane, place into a gated one: clearLaneFixture
	// marks `wall` and leaves `park` unmarked.
	wall, park, w, p, bp := clearLaneFixture(t, db, "PHANTOM")
	createTestBinAtNode(t, db, bp.Code, p[0].ID, "BIN-PHANTOM")

	// The lane must be contended, or the leg never dwells (the valve appends an
	// admitted order's tail with its create). An undispatched store aimed at a
	// deeper slot parks the leg on lane-deeper-pending (lane_entry.go): an
	// ordering cause, since contending on occupancy itself would be circular.
	deeper := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusQueued
		o.DeliveryNode = w[2].Name // deeper than the leg's w[0], and not yet dispatched
	})
	testutil.MustNoErr(t, db.ReserveSlot(w[2].ID, deeper.ID), "the deeper store holds its slot (a plan alone walls nothing)")
	_ = deeper

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusReshuffling
	})
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.Status = StatusPending
		o.SourceNode = p[0].Name // ungated: the robot really does go in here
		o.DeliveryNode = w[0].Name
	})

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "dispatch the dig's first leg")

	// (0) The leg is dwelling at the mark; otherwise "no row on the gated lane"
	// is as consistent with a leg that never dispatched.
	sent, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg after dispatch")
	if sent.VendorOrderID == "" {
		t.Fatalf("the leg was never dispatched (status %q, cause %q) — nothing is standing at any mark, "+
			"so this fixture proves nothing about occupancy", sent.Status, sent.QueueCause)
	}
	if !IsGateStaged(sent) {
		t.Fatalf("the leg is not gate-staged (wait_index=%d) — it drove straight into %s, so the "+
			"gated case this test is about did not happen", sent.WaitIndex, wall.Name)
	}

	// (1) The lane it is in still holds a row, asserted first: a change that
	// stopped recording presence would satisfy (2) and (3) while leaving a
	// robot inside a corridor that reads empty to the next entrant.
	if !occupies(t, db, park.ID, leg.ID) {
		t.Errorf("the leg holds no occupancy row on %s, the UNGATED lane it was sent into. Presence "+
			"must still be recorded where the robot actually is — skipping the gated lane is not "+
			"licence to skip the other one", park.Name)
	}

	// (2) And none on the lane it stands outside of. Errorf, so (3) still runs
	// and a mutation reports both halves.
	if occupies(t, db, wall.ID, leg.ID) {
		t.Errorf("the leg holds an occupancy row on %s while dwelling at that lane's mark. It is NOT "+
			"in the corridor: the tail append is the moment it goes in, and appendGateTail takes the "+
			"row there. This row is the one that froze four orders for 997 seconds on the rig", wall.Name)
	}

	// (3) So the lane is still enterable: an unrelated order asking admission
	// for the same gated lane is admitted, not refused for an occupant standing
	// outside.
	other := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusQueued
		o.DeliveryNode = w[1].Name
	})
	v, err := d.admitLane(admissionSituation{order: other}, w[1], false)
	testutil.MustNoErr(t, err, "ask admission for the gated lane")
	if !v.Admitted() {
		t.Fatalf("admission refused order %d into %s with %q — the cycle can still form: the only "+
			"order able to clear the deeper slot is held out by a robot that is not in the lane",
			other.ID, wall.Name, v.Cause())
	}
}

// occupies reports whether this order holds an occupancy row on this lane.
//
// Reads the reservation rows rather than any dispatcher state: the row IS the
// fact admission arbitrates on (admitLane's occupancy arm calls the same
// OccupantsOf), so asserting on anything else would be asserting on a mirror.
func occupies(t *testing.T, db *store.DB, laneID, orderID int64) bool {
	t.Helper()
	occ, err := reservations.OccupantsOf(db.DB, laneID)
	testutil.MustNoErr(t, err, "read occupants")
	for _, o := range occ {
		if o == orderID {
			return true
		}
	}
	return false
}
