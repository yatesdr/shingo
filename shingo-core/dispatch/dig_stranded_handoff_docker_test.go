//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// dig_stranded_handoff_docker_test.go — maybeReleaseStrandedHandoff, one arm per
// test. A coordinated demand excavates a lane and keeps the corridor as its own
// outbound row tagged `dighandoff` (handOffDugLane), then may go where the walk
// that made the row cannot see: the row's only other releasers are the demand's
// block progress at a node in this lane and its terminalization. A demand that
// re-resolves elsewhere produces neither, and without this releaser the corridor
// stays shut for the rest of that order's life.

// strandedHandoffFixture builds that state: a marked lane whose only reservation
// is one `dighandoff` row owned by a coordinated demand. The demand is created
// gate-staged (sent, standing at the lane's mark, acknowledged), the one state
// handOffDugLane converts in: a committed or faulted holder is released, and a
// demand not yet sent is released with its soft hold covering the bin. A test
// wanting a stranded owner in another status seeds it after the conversion, the
// order production produces too. `shape` (nil for most tests) gets the lane's
// slots as well as the order, since DeliveryNode names a node made here.
func strandedHandoffFixture(t *testing.T, name string, shape func(*orders.Order, []*nodes.Node)) (
	*Dispatcher, *store.DB, *nodes.Node, []*nodes.Node, *payloads.Payload, *orders.Order,
) {
	t.Helper()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, wallSlots, _, payload := clearLaneFixture(t, db, name)

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "stranded-" + name
		o.Coordinated = true // only a coordinated demand keeps its corridor
		o.Status = StatusAcknowledged
		if shape != nil {
			shape(o, wallSlots)
		}
	})
	// Sent, and parked at this lane's mark.
	testutil.MustNoErr(t, db.UpdateOrderVendor(demand.ID, "v-stranded-"+name, "RUNNING", ""), "send the demand")
	demand = setSteps(t, db, demand, []resolvedStep{
		{Action: protocol.ActionWait, Node: name + "-WAIT", WaitKind: WaitKindLane, WaitLane: lane.ID},
		{Action: protocol.ActionPickup, Node: wallSlots[1].Name},
	})

	if !d.laneLock.TryLock(lane.ID, demand.ID) {
		t.Fatal("the demand could not take the lane it is about to excavate")
	}
	if handed := d.handOffDugLane(demand, lane.ID); !handed {
		t.Fatal("the fixture produced no dighandoff row — the setup is wrong, not the code under test")
	}
	if h := mouthHolders(t, db, lane.ID); len(h) != 1 || h[0].ReservedBy != reservations.ByDigHandoff {
		t.Fatalf("fixture: lane holds %+v, want one dighandoff row", h)
	}
	return d, db, lane, wallSlots, payload, demand
}

func mouthHolders(t *testing.T, db *store.DB, laneID int64) []reservations.MouthHold {
	t.Helper()
	holders, err := reservations.ActiveMouthRows(db.DB, laneID)
	testutil.MustNoErr(t, err, "read the lane's holders")
	return holders
}

// TestStrandedHandoff_AReshufflingOwnerKeepsIt pins the arm the exception exists
// for: the dig has finished a leg but the demand is not yet handed back to the
// scanner, so its uncovered bin stands at an open mouth with the freshly emptied
// slots the cheapest shuffle candidates in the group. Releasing here re-buries the
// bin the excavation was run to expose.
func TestStrandedHandoff_AReshufflingOwnerKeepsIt(t *testing.T) {
	t.Parallel()

	d, db, lane, _, _, demand := strandedHandoffFixture(t, "STRRE", nil)
	testdb.SeedOrderStatus(t, db, demand.ID, string(StatusReshuffling), "")

	d.maybeReleaseStrandedHandoff(lane.ID)

	if h := mouthHolders(t, db, lane.ID); len(h) != 1 || h[0].OrderID != demand.ID {
		t.Fatalf("lane %s holds %+v after a stranded walk, want demand %d's row KEPT. It is still "+
			"`reshuffling` — the dig has not finished and the demand has not been handed back to the "+
			"scanner — which is the naked-target gap this row exists to cover.",
			lane.Name, h, demand.ID)
	}
}

// TestStrandedHandoff_ACollectedOwnerReleases pins that a demand that dispatched,
// lifted and drove off releases the row: nothing at the mouth is left to protect,
// its route may never return here, and otherwise the row lives to terminalization
// and excludes every inbound comer from an empty corridor.
//
// Scar: on a sim an order held a lane as dighandoff while its own route had re-
// resolved to other nodes, and the evac that needed a slot in that lane queued
// behind it until three cells had stopped. A converted row leaves the dig walk,
// so nothing looked at it again until this releaser.
func TestStrandedHandoff_ACollectedOwnerReleases(t *testing.T) {
	t.Parallel()

	d, db, lane, _, _, demand := strandedHandoffFixture(t, "STRCO", nil)
	testdb.SeedOrderStatus(t, db, demand.ID, string(StatusInTransit), "")

	d.maybeReleaseStrandedHandoff(lane.ID)

	if h := mouthHolders(t, db, lane.ID); len(h) != 0 {
		t.Fatalf("lane %s still holds %+v. Demand %d is in_transit with its bin out of the corridor — "+
			"the row now pins an empty aisle until the order terminates, and the swap partner that "+
			"needs to drop INTO this lane is refused by it.", lane.Name, h, demand.ID)
	}
}

// TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt pins the second
// question the stranded walk asks, as the dig arm does: legStillNeedsLane, then
// holderStillOwesTheLane. An order that dug a lane open to drop into it carries its
// bin in the gripper, so no bin of its is in the corridor and every claim-keyed
// predicate reports the visit finished; its DeliveryNode, naming this lane, says
// otherwise. Releasing opens the lane before its own robot arrives: the re-burial
// window entered from the inbound side.
func TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt(t *testing.T) {
	t.Parallel()

	d, db, lane, wallSlots, _, demand := strandedHandoffFixture(t, "STRDB",
		func(o *orders.Order, slots []*nodes.Node) {
			// Picks somewhere, and sets the bin down INSIDE this lane. Right now
			// the bin is in the gripper, which is why nothing claim-keyed can see
			// that the corridor is still owed a drop.
			o.DeliveryNode = slots[2].Name
		})
	testdb.SeedOrderStatus(t, db, demand.ID, string(StatusInTransit), "")

	d.maybeReleaseStrandedHandoff(lane.ID)

	if h := mouthHolders(t, db, lane.ID); len(h) != 1 || h[0].OrderID != demand.ID {
		t.Fatalf("lane %s holds %+v, want demand %d's row KEPT. It still owes this lane a drop at %s — "+
			"its bin is in the gripper, not in the corridor — so no claim-keyed read can see it and "+
			"only DeliveryNode can. Releasing here opens the lane in the gap before its own robot "+
			"drives down it. The stranded walk must ask holderStillOwesTheLane, the same second "+
			"question the dig arm asks.", lane.Name, h, demand.ID, wallSlots[2].Name)
	}
}

// TestStrandedHandoff_AFaultedOwnerReleases pins that the stranded walk releases a
// faulted holder, as the handoff does: `faulted` is post-dispatch by construction
// (every inbound edge comes from acknowledged, dispatched, in_transit or staged),
// so its bin is out of this lane and a jammed aisle is jammed by the robot, not a
// row. swapLegCommittedToFleet rules faulted not-committed for its swap caller, so
// a keep keyed on it would re-keep this holder; and faulted is non-terminal,
// unreaped and outside the runtime-stuck population, so nothing would alarm.
func TestStrandedHandoff_AFaultedOwnerReleases(t *testing.T) {
	t.Parallel()

	d, db, lane, _, _, demand := strandedHandoffFixture(t, "STRFA", nil)
	testdb.SeedOrderStatus(t, db, demand.ID, string(StatusFaulted), "stranded-handoff pin")

	d.maybeReleaseStrandedHandoff(lane.ID)

	if h := mouthHolders(t, db, lane.ID); len(h) != 0 {
		t.Fatalf("lane %s still holds %+v. Demand %d is FAULTED — post-dispatch by construction, past "+
			"the claim walk, so its bin is out of this corridor — and gate 3 releases exactly this "+
			"holder at conversion time. Keeping it here re-keeps what the first asking released, on a "+
			"status that never terminates and that nothing alarms on.", lane.Name, h, demand.ID)
	}
}

// TestStrandedHandoff_TheFloorReleasesAQuiescedLane pins that the 60-second floor
// reaches maybeReleaseStrandedHandoff with nothing else happening: no waiter, no
// event, no traffic. Every other path to it is a lane-exit or teardown event, and
// the wedge it exists for is a corridor whose stranded row refuses every inbound
// comer, so no admit and no exit ever fires. One sweep must find the row and drop
// it, though the floor's lane set comes from the waiting population and that
// population is empty.
func TestStrandedHandoff_TheFloorReleasesAQuiescedLane(t *testing.T) {
	t.Parallel()

	d, db, lane, _, _, demand := strandedHandoffFixture(t, "STRFL", nil)
	testdb.SeedOrderStatus(t, db, demand.ID, string(StatusInTransit), "")

	d.SweepLaneWaiters()

	if h := mouthHolders(t, db, lane.ID); len(h) != 0 {
		t.Fatalf("lane %s still holds %+v after a floor sweep. Nothing enters or leaves this corridor — "+
			"the stranded row itself is what refuses every comer — so no exit event will ever fire and "+
			"the event-driven door cannot reach it. The floor is the level-triggered releaser, and it "+
			"must visit a lane carrying a dighandoff row whether or not anybody is queued on it.",
			lane.Name, h)
	}
}
