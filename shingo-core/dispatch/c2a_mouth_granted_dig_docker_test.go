//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// Pins on plan.DigFits's mouth clause: a granted slot in front of a dig's
// deepest blocker refuses the dig (DugMouthGrantedError); one behind it does not.

// TestC2aPin_ADigIsNotAdmittedOnALaneWhoseMouthIsGranted holds that a dig is
// refused at plan time while the lane's mouth is claimed by a released store
// not yet landed: the demand parks under CauseLaneLocked (ErrLaneMouthHeld,
// classifyPlanError's laneClearLaneBusy). Once the store lands, the demand's
// re-ask (handleComplexBuriedOnReplay) starts the dig, lifting S1 first.
// Fixture: a dug lane (S1 granted to a live in-transit store and empty, S2 a
// blocker, S3 the target), a three-slot sibling lane for parking, no occupancy
// row; the buried complex demand asks for its dig at intake.
//
// Scar: the occupancy row goes with the drop, and a re-bound store's drop read
// as its final one, so the mouth was claimed, empty and unoccupied in every row
// a dig asked. A dig was admitted whose legs lifted from behind a bin about to
// be recorded in front of them.
func TestC2aPin_ADigIsNotAdmittedOnALaneWhoseMouthIsGranted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "C2AM", 3, false)
	mouth, wall, deep := dugSlots[0], dugSlots[1], dugSlots[2]

	createTestBinAtNode(t, db, bp.Code, wall.ID, "C2AM-BLK")
	target := createTestBinAtNode(t, db, bp.Code, deep.ID, "C2AM-TGT")

	// The grant: a store released into the lane's mouth, not yet landed: its
	// slot claimed (claimStoreSlot) and confirmed (the confirmDropoffSlot test
	// helper). No occupancy row: its robot has placed and driven on.
	storeOrder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "c2am-store"
		o.StationUID = "line-1"
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusInTransit
		o.DeliveryNode = mouth.Name
	})
	testutil.MustNoErr(t, db.UpdateOrderVendor(storeOrder.ID, "C2AM-V1", "RUNNING", "AMR-1"), "vendor order")
	testutil.MustNoErr(t, claimStoreSlot(db, storeOrder, mouth), "the store's slot claim on the mouth")
	granted, err := db.GetNode(mouth.ID)
	testutil.MustNoErr(t, err, "reload the mouth")
	testutil.MustNoErr(t, d.confirmDropoffSlot(storeOrder, granted), "confirm the store's slot claim")

	// The ask: a buried complex demand wants its dig.
	demand := mkQueuedComplexParent(t, db, "c2am-demand", bp.Code)
	buried := &BuriedError{Bin: target, Slot: deep, LaneID: dug.ID}
	d.planBuriedReshuffleAtIntake(demand, bp.Code, "line-1", buried)

	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand back")
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("the demand is %q (%q): the fixture no longer reaches the dig", after.Status, after.ErrorDetail)
	}
	legs := legsOf(t, db, demand.ID)

	switch {
	case len(legs) > 0:
		lifts := make([]string, 0, len(legs))
		for _, l := range legs {
			lifts = append(lifts, l.SourceNode)
		}
		t.Fatalf("dig for demand %d started on %s with its mouth %s granted to order %d "+
			"(claimed, not landed): %d leg(s) lifting %v — the store's bin lands in front of them",
			demand.ID, dug.Name, mouth.Name, storeOrder.ID, len(legs), lifts)
	case QueueCause(after.QueueCause) != CauseLaneLocked:
		t.Fatalf("the dig was refused but the demand parked under %q, want %q", after.QueueCause, CauseLaneLocked)
	default:
		// Refused under the named cause. The store lands...
		testutil.MustNoErr(t, db.ReleaseSlotClaim(mouth.ID, storeOrder.ID), "the landing drops the slot claim")
		createTestBinAtNode(t, db, bp.Code, mouth.ID, "C2AM-LANDED")
		if _, tErr := db.TerminalizeOrder(storeOrder.ID, protocol.StatusConfirmed, "landed"); tErr != nil {
			t.Fatalf("terminalize the store: %v", tErr)
		}
		// ...and the dig starts after, lifting the landed bin first.
		parked, gErr := db.GetOrder(demand.ID)
		testutil.MustNoErr(t, gErr, "reload the parked demand")
		d.handleComplexBuriedOnReplay(parked, buried)
		legs = legsOf(t, db, demand.ID)
		if len(legs) != 2 || legs[0].SourceNode != mouth.Name {
			t.Fatalf("after the store landed, the dig for demand %d has %d leg(s) (want 2, the first lifting "+
				"%s): the clause must release on the landing", demand.ID, len(legs), mouth.Name)
		}
	}
}

// TestC2aPin_ARequesterWalledFromItsOwnSlotGetsItsDig holds the clause's other
// side: a granted slot refuses a dig only when it lies in front of the deepest
// blocker the dig would lift (DigFitFacts' frontOf). Here the requester's own
// claimed slot lies behind the only blocker, so the dig starts.
//
// Scar: a lane-clear dig plans as nobody in particular (reservations.Anyone),
// so the asker exemption could not spare a store at the mark whose claimed
// slot lay behind the wall; its own dig was refused 580 times and the rig
// stood still.
func TestC2aPin_ARequesterWalledFromItsOwnSlotGetsItsDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "C2AW", 3, false)
	mouth, behind := dugSlots[0], dugSlots[1]
	createTestBinAtNode(t, db, bp.Code, mouth.ID, "C2AW-WALL")

	// The requester: a store at the lane's mark, its slot behind the wall claimed
	// and confirmed, as the gate's release leaves it.
	requester := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "c2aw-store"
		o.StationUID = "line-1"
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusStaged
		o.DeliveryNode = behind.Name
	})
	testutil.MustNoErr(t, db.UpdateOrderVendor(requester.ID, "C2AW-V1", "WAITING", "AMR-1"), "vendor order")
	testutil.MustNoErr(t, claimStoreSlot(db, requester, behind), "the requester's slot claim behind the wall")
	granted, err := db.GetNode(behind.ID)
	testutil.MustNoErr(t, err, "reload the slot")
	testutil.MustNoErr(t, d.confirmDropoffSlot(requester, granted), "confirm the requester's slot claim")

	res := d.proposeLaneClearDig(dug, behind, requester)
	if res.outcome != laneClearStarted {
		t.Fatalf("the requester's own dig of %s, to open its slot %s behind the wall at %s, answered %v (%v); "+
			"a slot claimed behind the blockers is the dig's purpose, not a granted mouth",
			dug.Name, behind.Name, mouth.Name, res.outcome, res.err)
	}
}
