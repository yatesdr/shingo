//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound names
// handOffDugLane's converting arm: a coordinated demand sent and standing at
// the lane's mark that finishes excavating its own lane keeps it as an outbound
// row, excluding a drop into the lane while the uncovered bin stands at an open
// mouth. A demand not yet sent keeps no corridor: its dig soft-reserved the
// uncovered bin at birth, which both burial guards read (the second sub-test).
//
// MUTATION: make handOffDugLane return false unconditionally; the first
// sub-test reports the lane holding nothing.
//
// Scar: the arm was once listed for deletion as a no-op, yet this mutation
// failed four tests, two of them end-to-end tests named for something else
// (TestServiceDig_BuriedComplexDemand_DigsThenDispatchesItsOwnPlan,
// TestStacked_BuriedIrreplaceableNeed_InALockedLane_InAFullGroup).
func TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound(t *testing.T) {
	t.Parallel()

	t.Run("gate-staged: the dig row becomes the picker's own outbound hold", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
		lane, _, w, _, _ := clearLaneFixture(t, db, "SELFHO")

		demand := gateStagedPicker(t, db, "selfho-demand", lane.ID, w[2].Name)
		if !d.laneLock.TryLock(lane.ID, demand.ID) {
			t.Fatal("the demand could not take the lane it is about to excavate")
		}

		if handed := d.handOffDugLane(demand, lane.ID); !handed {
			t.Fatalf("demand %d finished its own excavation of %s and handOffDugLane said it had "+
				"nothing to hand over. The caller reads that as 'the lane is mine to release', and "+
				"releasing it opens the corridor with the uncovered bin standing at the mouth — the "+
				"naked-target re-burial window this arm exists to close.", demand.ID, lane.Name)
		}

		holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
		testutil.MustNoErr(t, err, "read the lane's holders")
		if len(holders) != 1 || holders[0].OrderID != demand.ID ||
			holders[0].Mode != reservations.ModeOutbound {
			t.Fatalf("lane %s holds %+v, want ONE OUTBOUND row for the demand %d itself. Outbound is "+
				"the mode because what must be excluded is a DROP into this lane; it also makes the "+
				"demand's own dispatch idempotent, since AcquireLanes asks for outbound and finds "+
				"this row.", lane.Name, holders, demand.ID)
		}
	})

	t.Run("pending: the lane is released and the soft hold covers the bin", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
		lane, _, w, _, bp := clearLaneFixture(t, db, "SELFHS")

		demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "selfhs-demand"
			o.Coordinated = true
		})
		// What the dig's birth leaves behind: a leg under the demand, and the
		// demand's pending row on the bin the dig uncovered (digLaneTake.aim).
		testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "selfhs-leg"
			o.ParentOrderID = &demand.ID
			o.Status = StatusConfirmed
		})
		target := createTestBinAtNode(t, db, bp.Code, w[2].ID, "BIN-SELFHS-TGT")
		if !d.laneLock.TryLock(lane.ID, demand.ID) {
			t.Fatal("the demand could not take the lane it is about to excavate")
		}
		testutil.MustNoErr(t, reservations.Acquire(db.DB, demand.ID, demand.ID, target.ID, "reserveForDispatch"),
			"the dig's soft hold on its target")

		if handed := d.handOffDugLane(demand, lane.ID); handed {
			t.Fatalf("demand %d has not been sent and handOffDugLane kept lane %s as its hold — a "+
				"hold at rest; its soft hold on the bin is what covers the window", demand.ID, lane.Name)
		}
		d.maybeReleaseDigOnLastBlockerOut(lane.ID)
		holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
		testutil.MustNoErr(t, err, "read the lane's holders")
		if len(holders) != 0 {
			t.Fatalf("lane %s holds %+v after the release evaluated, want nothing", lane.Name, holders)
		}
		requireSoftHoldCovers(t, db, demand.ID, w[2].ID)
	})

	t.Run("plain: a demand whose fetch was its own leg has nothing standing", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
		lane, _, _, _, _ := clearLaneFixture(t, db, "SELFHOP")

		demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "selfhop-demand"
			o.Coordinated = false
		})
		if !d.laneLock.TryLock(lane.ID, demand.ID) {
			t.Fatal("the demand could not take the lane")
		}

		if handed := d.handOffDugLane(demand, lane.ID); handed {
			t.Fatalf("a PLAIN demand kept the corridor on lane %s. Its fetch is one of its own legs — "+
				"the bin leaves the lane inside the compound — so nothing is left standing at the "+
				"mouth to protect, and holding here is a lane shut with nothing running in it.",
				lane.Name)
		}
	})
}

// TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting: a demand that
// dispatched and lifted its bin before the release evaluates is released, not
// converted. legStillNeedsLane is claim-keyed and returns false both for a
// naked target (not dispatched, no claim yet: must hold) and for a collected
// one (lifted: nothing at the mouth), so handOffDugLane keys on dispatch state
// (swapLegCommittedToFleet, or faulted). A demand dispatching between the
// status read and the conversion is converted; the per-block handoff at its
// pickup (ReleaseLaneHandoff) reaps that row unless the lift also lands in
// that window.
//
// Scar: on the houseserver the conversion fired with the holder in_transit and
// pinned a lane for its whole drive; on the collision draw a swap sibling that
// had to deliver into the held lane waited on it, each on the other, with
// nothing in the corridor.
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
		t.Run(tc.name+": the corridor is released, not converted", func(t *testing.T) {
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

			if handed := d.handOffDugLane(demand, lane.ID); handed {
				t.Fatalf("demand %d is %s — it has already collected and its bin is out of lane %s — "+
					"yet handOffDugLane kept the corridor as its own outbound hold. There is no naked "+
					"target left to protect: the row now pins an empty corridor for the whole transport "+
					"leg, and forever when the holder cannot terminate.", demand.ID, tc.status, lane.Name)
			}

			// AND THE LANE ENDS HELD BY NOBODY. handOffDugLane only reports; the
			// caller's release arm is what acts on the report, so the end state is
			// the claim that matters to the plant.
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
// lane and sets its bin down again in the same lane (the operator bin-move
// door's two-step shape) needs the corridor throughout, though between lift and
// drop its bin is in the gripper and legStillNeedsLane sees nothing; its
// DeliveryNode names the lane. The holder is in_transit, so the dispatch-state
// release would free the lane; the caller asks holderStillOwesTheLane first and
// returns before it. This drives the caller, so reordering the walk or its
// questions fails here. A plan that leaves a lane and revisits it is refused at
// plan time (TestLaneGate_ResolveHoldsRefusesAPlanThatRevisitsALaneItLeaves).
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
	if !d.laneLock.TryLock(lane.ID, demand.ID) {
		t.Fatal("the demand could not take the lane it is moving a bin within")
	}

	d.maybeReleaseDigOnLastBlockerOut(lane.ID)

	holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's holders")
	if len(holders) != 1 || holders[0].OrderID != demand.ID {
		t.Fatalf("lane %s holds %+v after a release pass, want demand %d's own row kept. It lifted a "+
			"bin at %s and is carrying it to %s IN THIS LANE — the corridor is owed a drop, and the "+
			"only thing that knows is DeliveryNode, asked BEFORE gate 3 gets to release a committed "+
			"holder. If this fails, check that ordering first.",
			lane.Name, holders, demand.ID, wallSlots[0].Name, wallSlots[2].Name)
	}
}

// TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated:
// maybeReleaseDigOnLastBlockerOut runs outside the lane evaluator's mutex
// (waking a lane from inside it self-deadlocks), so two blocker-out events can
// both walk; only the conversion is serialized (HandOffLaneToPicker's advisory
// lock). The second arrival finds no dig row and reports the lane handed, so
// its caller does not release: LaneLock.Unlock's ReleaseLane is mode-blind and
// would delete the outbound row the first arrival created. The calls are
// ordered rather than raced, as the advisory lock orders them.
func TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated(t *testing.T) {
	t.Parallel()

	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, w, _, _ := clearLaneFixture(t, db, "SELFHR")

	// The arm that converts: a gate-staged picker, sent and standing at the mark.
	demand := gateStagedPicker(t, db, "selfhr-demand", lane.ID, w[2].Name)
	if !d.laneLock.TryLock(lane.ID, demand.ID) {
		t.Fatal("the demand could not take the lane it excavated")
	}

	if handed := d.handOffDugLane(demand, lane.ID); !handed {
		t.Fatalf("the first arrival did not convert lane %s — the fixture is wrong, not the code "+
			"under test", lane.Name)
	}

	// THE SECOND ARRIVAL. It finds no dig row, because the first arrival's
	// conversion took it.
	if handed := d.handOffDugLane(demand, lane.ID); !handed {
		t.Fatalf("a second release pass over lane %s reported the lane as the caller's to release. "+
			"There is no dig row left because the FIRST pass converted it into demand %d's outbound "+
			"hold — so releasing here deletes that fresh row (ReleaseLane is mode-blind and matches "+
			"the same owner), and the bin the excavation uncovered is left standing at an open mouth.",
			lane.Name, demand.ID)
	}

	// AND THE ROW IS STILL THERE. The return value is the mechanism; this is the
	// consequence, and it is the one the plant feels.
	holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's holders")
	if len(holders) != 1 || holders[0].OrderID != demand.ID ||
		holders[0].Mode != reservations.ModeOutbound {
		t.Fatalf("lane %s holds %+v after a second release pass, want the ONE OUTBOUND row the first "+
			"pass created for demand %d. A second pass must not be able to undo the handoff it finds.",
			lane.Name, holders, demand.ID)
	}
}

// TestSelfHandoff_ADispatchedHolderWithItsBinStillInTheLaneKeepsIt: a
// `dispatched` holder may still be driving in with its target at the mouth.
// The dispatch-state release is safe only because control reaches
// handOffDugLane after legStillNeedsLane, claim-keyed over the order's bins,
// returned false; this drives the whole walk with the bin in the corridor, so
// moving those calls, reordering the walk, or adding a caller of
// handOffDugLane fails here.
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

// gateStagedPicker is a coordinated order sent to the fleet and parked at a
// lane's mark, waiting to pick inside it: the one holder handOffDugLane still
// converts. `acknowledged` is a sent status the dispatch-state release does not
// free.
func gateStagedPicker(t *testing.T, db *store.DB, uuid string, laneID int64, pick string) *orders.Order {
	t.Helper()
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.Coordinated = true
		o.Status = StatusAcknowledged
	})
	testutil.MustNoErr(t, db.UpdateOrderVendor(o.ID, "v-"+uuid, "RUNNING", ""), "send the picker")
	o = setSteps(t, db, o, []resolvedStep{
		{Action: protocol.ActionWait, Node: uuid + "-WAIT", WaitKind: WaitKindLane, WaitLane: laneID},
		{Action: protocol.ActionPickup, Node: pick},
	})
	if !IsGateStaged(o) {
		t.Fatalf("fixture: order %d is not gate-staged (vendor %q, wait %d)", o.ID, o.VendorOrderID, o.WaitIndex)
	}
	return o
}
