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

// resolve_lane_lock_docker_test.go — the source-lane lock at resolve. An order
// that resolves on an open or shallow bin locks the lane and the lock clears on
// the pickup; one that resolves on a buried bin summons digs and the lock clears
// once it reaches the target. One lifecycle, one owner, the demand. A bin then
// cannot be placed in front of a target another demand has resolved onto, so
// nothing is paid to dig out what was just put in.

// TestResolveLock_PlacementIntoALockedLaneIsRefused pins that a placement into a
// resolve-locked lane is refused.
//
// MUTATION: put the source hold back to reservations.ModeOutbound in
// resolveOrderLaneHolds: the store is admitted into the lane the retrieve resolved
// into and the "must be refused" assertion fires.
func TestResolveLock_PlacementIntoALockedLaneIsRefused(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, slot := gatedLane(t, db, "RLOCK-CHURN", "")
	line := lineNode(t, db, "RLOCK-CHURN-LINE")

	// A demand resolves onto a bin in the lane and takes its lane.
	retrieve := testdb.CreateOrder(t, db)
	admitted, _, _, err := d.AcquireLanesForOrder(retrieve, slot, line, EntryFreshBin)
	testutil.MustNoErr(t, err, "the retrieve's acquire")
	if !admitted {
		t.Fatal("a free lane must admit the demand that resolved into it")
	}
	if !d.laneLock.IsLocked(laneID) {
		t.Fatal("resolving onto a bin must LOCK its lane, not queue at its mouth — a doorway hold " +
			"shares, and sharing is what lets a bin land in front of a resolved target")
	}

	// And now the churn: a store tries to put a bin into that same lane. Under a
	// doorway hold this is admitted, the bin lands in front of the target, and a
	// dig is raised to take back out what was just put in.
	// Every lane is marked: the store is sent to the mark and the gate refuses
	// its entry while the lane is locked.
	store := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode, o.DeliveryNode, o.Status = line.Name, slot.Name, StatusPending
	})
	heldAtTheMark(t, d, db, store, line, slot)

	// IT IS A WAIT, NOT A WALL. The lock ends and the store goes in.
	if _, err := reservations.ReleaseLanesByOwner(db.DB, retrieve.ID); err != nil {
		t.Fatalf("release the retrieve's lock: %v", err)
	}
	d.EvaluateLaneReleases(laneID)
	if after, _ := db.GetOrder(store.ID); IsGateStaged(after) {
		t.Fatalf("the store is still held at the mark after the lock ended (cause %q) — a refusal with "+
			"no releaser is not a wait", after.QueueCause)
	}
}

// TestResolveLock_ClearsOnThePickupAndNotBefore pins the open-or-shallow half: no
// dig, no legs, and the lock clears on the pickup and nothing else, in particular
// not another order's exit from the same lane, the event that fires the release
// walk.
//
// MUTATION: walk `open` alone in maybeReleaseDigOnLastBlockerOut (drop the holder
// from the walked population): the lock goes while the demand's bin still sits in
// the lane.
func TestResolveLock_ClearsOnThePickupAndNotBefore(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, slot := gatedLane(t, db, "RLOCK-PICKUP", "")
	line := lineNode(t, db, "RLOCK-PICKUP-LINE")
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, slot.ID, "RLOCK-PICKUP-BIN")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = slot.Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusInTransit
	})
	testdb.HoldCart(t, db, demand.ID, bin.ID)

	admitted, _, _, err := d.AcquireLanesForOrder(demand, slot, line, EntryFreshBin)
	testutil.MustNoErr(t, err, "acquire")
	if !admitted || !d.laneLock.IsLocked(laneID) {
		t.Fatalf("the demand must hold its source lane (admitted=%v locked=%v)", admitted, d.laneLock.IsLocked(laneID))
	}

	// The release walk runs, as on every exit event in this lane, while the
	// demand's bin still sits there; a demand with no legs must not look
	// finished.
	d.maybeReleaseDigOnLastBlockerOut(laneID)
	if !d.laneLock.IsLocked(laneID) {
		t.Fatal("the lock was dropped while the demand's bin was still in the lane — the holder is " +
			"in the population, not just its legs; an open resolve has no legs at all")
	}

	// THE PICKUP. The bin leaves the lane by its mover, which is the whole of the
	// release predicate, and the corridor opens.
	testutil.MustNoErr(t, db.MoveBinToTransit(bin.ID, transitNode(t, db, "RLOCK-PICKUP-TRANSIT").ID),
		"the demand picks its bin up")
	d.maybeReleaseDigOnLastBlockerOut(laneID)
	if d.laneLock.IsLocked(laneID) {
		t.Fatal("the lock outlived the pickup — the lane frees when the target leaves by its mover")
	}
}
