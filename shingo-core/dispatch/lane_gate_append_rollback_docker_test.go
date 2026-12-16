//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// appendGateTail's failure rollback gives back only what this call took, per
// lane (AcquireOccupancy's take report, ReleaseOccupancyForLane). A plan-shape
// guard cannot tell a dweller from an inbound order: bindDwellTail binds the
// tail before the append. The refusal is the fleet's answer (errFleetRefused);
// a call with no clear answer keeps its books (settle_docker_test.go).
//
// MUTATION: release order-wide (ReleaseLaneOccupancy) in place of the per-lane
// release; both tests' first arms fail.
// MUTATION: release on every failure (`!appendMayHaveLanded(err)`, no take
// report); the dweller test's source-lane assertion fails.

// TestAppendRollback_DwellerKeepsItsSourceLaneRow: the robot is inside the dug
// lane holding a bin and the fleet refuses its tail; the row that declares the
// dug corridor occupied survives, since the failed append never took it, and
// the release's own take on the destination lane goes. The destination is a
// sibling-lane slot, which makes the take real: a direct group child takes no
// row (dig_dwell.go).
//
// Scar: the order-wide rollback once dropped every occupancy row a refused
// dweller held, the table said the lane was empty, and the next leg met the
// robot nose to tail in a single-file corridor.
func TestAppendRollback_DwellerKeepsItsSourceLaneRow(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	_, dug, sib, _, dugSlots, _, bp := setupDwellGroup(t, db, "APPRB-DW", 2, false)
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "APPRB-DW-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "APPRB-DW-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "apprb-dw"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "APPRB-DW-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	if legs[0].VendorOrderID == "" {
		t.Fatalf("the dig leg was never dispatched (queue_cause %q)", legs[0].QueueCause)
	}

	// The robot lifted its blocker and dwells at the shallowest slot; its
	// dispatch-time occupancy row on the dug lane says it is inside.
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "APPRB-DW-TRANSIT"))
	if !occupies(t, db, dug.ID, legs[0].ID) {
		t.Fatalf("premise failed: the dwelling leg holds no occupancy row on %s, so there is "+
			"nothing whose survival this test can pin", dug.Name)
	}

	// The fleet refuses the tail: the dwell's release chooses a sibling-lane
	// slot, binds the tail into the plan, takes the sibling lane's row, and
	// the append fails while the robot still stands in the dug lane.
	backend.SetReleaseError(errFleetRefused)
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)

	// The robot never got its tail, so it still stands in the dug lane holding
	// the blocker, and the row that says so is still there.
	if !occupies(t, db, dug.ID, legs[0].ID) {
		t.Errorf("lane %s no longer records leg %d inside it after a REFUSED tail append. The robot "+
			"is still standing in that corridor holding its blocker; the failed append's rollback "+
			"dropped a row it never took (the dispatch-time source-lane one), and the lane now reads "+
			"empty to the next leg — two robots nose to tail in a single-file lane. This is the "+
			"phantom-absence twin of §R.54's phantom row, from the same order-wide release",
			dug.Name, legs[0].ID)
	}

	// And the row it did take is given back: a rollback that released nothing
	// would wall the sibling lane behind a robot that never entered it.
	if occupies(t, db, sib.ID, legs[0].ID) {
		t.Errorf("lane %s still records the leg inside it after a REFUSED tail append — the release "+
			"took that row moments before the fleet refused, and the robot is not going there. The "+
			"rollback must give back the taken row while keeping the pre-existing one, not choose "+
			"between releasing everything and nothing", sib.Name)
	}

	// And the retry is live: the fleet comes back, the next firing re-asks, and
	// the leg releases. The destination is bound already, so only the row
	// moving past its wait says it did.
	backend.SetReleaseError(nil)
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	released, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the retry")
	if IsGateStaged(released) {
		t.Fatalf("the dwelling leg never released after the fleet recovered (cause %q). A rollback "+
			"that leaves the leg releasable is the whole point; one that strands it is just a "+
			"different corridor held", released.QueueCause)
	}
}

// TestAppendRollback_InboundFailureReleasesOnlyTheTakenLane: a gated order at a
// mark whose append fails loses the row this append took on this lane and
// nothing else; its other-lane row tells the per-lane release from the
// order-wide one.
func TestAppendRollback_InboundFailureReleasesOnlyTheTakenLane(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// Pick out of an ungated lane (a row the robot's dispatch took), place into
	// a gated one (deferred to the append).
	wall, park, w, p, bp := clearLaneFixture(t, db, "APPRB-IN")
	createTestBinAtNode(t, db, bp.Code, p[0].ID, "APPRB-IN-BIN")

	// Contend the gated lane so the leg dwells at the mark: an undispatched
	// deeper store parks it on Tier-2 ordering, as in
	// TestGatedLeg_TakesNoOccupancyOnTheLaneItStandsOutsideOf.
	deeper := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusQueued
		o.DeliveryNode = w[2].Name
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
		o.SourceNode = p[0].Name
		o.DeliveryNode = w[0].Name
	})
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "dispatch the leg")
	sent, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if !IsGateStaged(sent) {
		t.Fatalf("the leg is not gate-staged (status %q wait_index=%d) — it drove straight in, so "+
			"the deferred-append moment this test is about never happened", sent.Status, sent.WaitIndex)
	}

	// The ungated source lane holds the robot's dispatch-time row, not this
	// append's to touch.
	if !occupies(t, db, park.ID, leg.ID) {
		t.Fatalf("premise failed: the leg holds no occupancy row on its ungated source lane %s",
			park.Name)
	}

	// Clear the contention so the evaluator will release, then refuse the
	// append: the take on the GATED lane happens, the fleet says no, and the
	// rollback fires with took=true.
	_, termErr := db.TerminalizeOrder(deeper.ID, protocol.StatusCancelled, "test: contention cleared")
	testutil.MustNoErr(t, termErr, "clear the deeper store")
	backend.SetReleaseError(errFleetRefused)
	d.EvaluateLaneReleases(wall.ID)

	// The row this append took is gone: the robot is still at the mark, outside
	// the gated lane.
	if occupies(t, db, wall.ID, leg.ID) {
		t.Errorf("lane %s still records the leg inside it after a REFUSED entry append — the robot "+
			"never got its tail and stands at the mark, so the row this append took is a leftover "+
			"that walls every other entrant", wall.Name)
	}

	// And the other lane's row stands: the robot is in its ungated source lane,
	// and dropping that row is the order-wide release's signature.
	if !occupies(t, db, park.ID, leg.ID) {
		t.Errorf("the leg's source-lane row on %s was dropped by the failure of a DIFFERENT lane's "+
			"append. Presence is per-lane; a rollback that reaches across lanes declares a corridor "+
			"the robot is standing in empty — the order-wide release firing through the one door "+
			"every append funnels through", park.Name)
	}

	// And the retry is live.
	backend.SetReleaseError(nil)
	d.EvaluateLaneReleases(wall.ID)
	fresh, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload after recovery")
	if IsGateStaged(fresh) {
		t.Fatalf("the gated leg never released after the fleet recovered (status %q cause %q) — "+
			"a rollback that strands the robot at the mark forever is congestion turned permanent",
			fresh.Status, fresh.QueueCause)
	}
}
