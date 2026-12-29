//go:build docker

package dispatch

import (
	"strconv"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting: a holder that
// dispatched and lifted its bin before the release evaluates lets go of the
// lane, as nothing of its dig and no bin it is coming for is left in it. No dig
// row is converted (TestCensus_NoOrderTheFleetHasIsStillAPlan).
//
// Scar: on the houseserver a conversion of the dig row fired with the holder
// in_transit and pinned a lane for its whole drive; on the collision draw a
// swap sibling that had to deliver into the held lane waited on it, each on
// the other, with nothing in the corridor.
func TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status protocol.Status
	}{
		{"dispatched", StatusDispatched},
		{"intransit", StatusInTransit},
		// Faulted is post-dispatch by construction: every edge into `faulted`
		// comes from acknowledged, dispatched, in_transit or staged
		// (protocol/types.go), so the holder has taken its bin out; and `faulted` is
		// outside the runtime-stuck population, so nothing alarms on a lane held for
		// it. A bin set down again is seen by legStillNeedsLane first.
		{"faulted", StatusFaulted},
	} {
		t.Run(tc.name+": the corridor is released", func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			lane, _, _, _, _ := clearLaneFixture(t, db, "SELFHC"+tc.name[:4])

			demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID = "selfhc-" + tc.name
				o.Coordinated = true
				o.Status = tc.status
				if tc.status == StatusDispatched {
					o.VendorOrderID = "sg-selfhc-" + tc.name // `dispatched` names the fleet's job
				}
			})
			if !d.laneLock.TryLock(lane.ID, demand.ID) {
				t.Fatal("the demand could not take the lane it excavated")
			}

			d.maybeReleaseDigOnLastBlockerOut(lane.ID)
			holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
			testutil.MustNoErr(t, err, "read the lane's holders")
			if len(holders) != 0 {
				t.Fatalf("lane %s still holds %+v after a collected demand's release evaluated. A row "+
					"surviving here IS the leak: a mouth hold owned by an order that already took its "+
					"bin out of this lane, excluding every inbound comer until it terminates.",
					lane.Name, holders)
			}
		})
	}
}

// TestSelfHandoff_AHolderMovingWithinTheLaneKeepsIt: an order that picks from a
// lane and sets the bin down again in it needs the corridor while the bin is in
// the gripper, where legStillNeedsLane sees nothing; holderStillOwesTheLane
// reads its plan. Both rows such an order holds are kept: a self-dug lane's
// dig row (the release walk) and the shared source row (sweepSourceRows),
// which keeps a dig out while its robot carries the bin inside. A plan that
// revisits a lane it left is refused at plan time
// (TestLaneGate_ResolveHoldsRefusesAPlanThatRevisitsALaneItLeaves).
// MUTATION: drop the holderStillOwesTheLane question from ownerStillWorksLane;
// both rows go.
func TestSelfHandoff_AHolderMovingWithinTheLaneKeepsIt(t *testing.T) {
	t.Parallel()

	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, wallSlots, _, _ := clearLaneFixture(t, db, "SELFHV")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "selfhv-demand"
		o.Coordinated = true
		o.Status = StatusInTransit // committed: gate 3 alone would hand the lane back
		// Picks from this lane and sets the bin down again inside it. The bin is
		// in the gripper right now, which is why nothing else in the walk can see
		// that the corridor is still owed.
		o.StepsJSON = `[{"action":"pickup","node":"` + wallSlots[0].Name + `"},` +
			`{"action":"dropoff","node":"` + wallSlots[2].Name + `"}]`
		o.DeliveryNode = wallSlots[2].Name
	})
	keptBy := func(what string) {
		t.Helper()
		holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
		testutil.MustNoErr(t, err, "read the lane's holders")
		if len(holders) != 1 || holders[0].OrderID != demand.ID {
			t.Fatalf("lane %s holds %+v after %s, want demand %d's own row kept. It lifted a bin at %s "+
				"and is carrying it to %s IN THIS LANE — the corridor is owed a drop, and the only thing "+
				"that knows is its plan, asked BEFORE gate 3 gets to release a committed holder. If this "+
				"fails, check that ordering first.",
				lane.Name, holders, what, demand.ID, wallSlots[0].Name, wallSlots[2].Name)
		}
	}

	// The dig row of a move that dug its own lane open.
	if !d.laneLock.TryLock(lane.ID, demand.ID) {
		t.Fatal("the demand could not take the lane it is moving a bin within")
	}
	d.maybeReleaseDigOnLastBlockerOut(lane.ID)
	keptBy("a release pass")

	// The shared source row every in-lane move takes.
	d.laneLock.Unlock(lane.ID, demand.ID)
	testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, demand.ID, reservations.ModeOutbound,
		reservations.Anyone, nil, laneGateReservedBy, lane.ID), "the move's source row")
	d.sweepSourceRows()
	keptBy("the floor's sweep of source rows")
}

// TestSelfHandoff_ARelayHolderKeepsItsDugLaneUntilItsDrop: a holder parked at
// its mark whose drop into the dug lane is an interior step (a relay: it sets
// its bin down in the lane, picks it up again and ends at the line) owes the
// lane that drop, though its DeliveryNode is the line and no bin of its is in
// the lane yet. The last blocker's exit must keep its row; a holder check that
// reads DeliveryNode opens the lane in front of the holder's own drop.
func TestSelfHandoff_ARelayHolderKeepsItsDugLaneUntilItsDrop(t *testing.T) {
	t.Parallel()

	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, wallSlots, parkSlots, _ := clearLaneFixture(t, db, "SELFRL")
	line := lineNode(t, db, "SELFRL-LINE")

	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "selfrl-holder"
		o.Status = StatusStaged // parked at its mark: every step after the wait is owed
		o.StepsJSON = `[{"action":"pickup","node":"` + parkSlots[0].Name + `"},` +
			`{"action":"wait","node":"SELFRL-MARK","wait_kind":"lane","wait_lane":` +
			strconv.FormatInt(lane.ID, 10) + `},` +
			`{"action":"dropoff","node":"` + wallSlots[0].Name + `"},` +
			`{"action":"pickup","node":"` + wallSlots[0].Name + `"},` +
			`{"action":"dropoff","node":"` + line.Name + `"}]`
		o.DeliveryNode = line.Name
	})
	if !d.laneLock.TryLock(lane.ID, holder.ID) {
		t.Fatal("the holder could not take the lane it dug")
	}

	d.maybeReleaseDigOnLastBlockerOut(lane.ID)

	holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's holders")
	if len(holders) != 1 || holders[0].OrderID != holder.ID {
		t.Fatalf("lane %s holds %+v after a release pass, want holder %d's own row kept. It is parked "+
			"at its mark and its plan still drops into this lane at %s before it ends at %s: the "+
			"corridor is owed that drop, whatever DeliveryNode names",
			lane.Name, holders, holder.ID, wallSlots[0].Name, line.Name)
	}
}

// TestSelfHandoff_ADispatchedHolderWithItsBinStillInTheLaneKeepsIt: a
// `dispatched` holder may still be driving in with its target at the mouth,
// claimed: legStillNeedsLane, claim-keyed over the order's bins, keeps the
// lane. This drives the whole walk with the bin in the corridor, so moving that
// call or reordering the walk fails here.
func TestSelfHandoff_ADispatchedHolderWithItsBinStillInTheLaneKeepsIt(t *testing.T) {
	t.Parallel()

	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, wallSlots, _, payload := clearLaneFixture(t, db, "SELFHF")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "selfhf-demand"
		o.Coordinated = true
		o.Status = StatusDispatched // committed to the fleet — but not yet arrived
		o.VendorOrderID = "sg-selfhf-demand"
	})
	// Its target is still sitting at the mouth, claimed, waiting to be collected.
	target := testdb.CreateBinAtNode(t, db, payload.Code, wallSlots[0].ID, "SELFHF-TARGET")
	testdb.ClaimBinForTest(t, db, target.ID, demand.ID)

	if !d.laneLock.TryLock(lane.ID, demand.ID) {
		t.Fatal("the demand could not take the lane it resolved onto")
	}

	d.maybeReleaseDigOnLastBlockerOut(lane.ID)

	holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's holders")
	if len(holders) != 1 || holders[0].OrderID != demand.ID {
		t.Fatalf("lane %s holds %+v after a release pass, want demand %d's own row kept. Its bin %d is "+
			"STILL SITTING at %s — the robot has not arrived yet — so there is nothing transported and "+
			"nothing collected, and opening the corridor here lets the next shuffle bury the bin this "+
			"demand is on its way to fetch.",
			lane.Name, holders, demand.ID, target.ID, wallSlots[0].Name)
	}
}
