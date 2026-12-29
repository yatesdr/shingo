//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestWaitEndsWhenTheOrderMoves: the live queue columns say what an order is
// waiting for NOW, so a transition into a moving status clears them in the same
// write — and a transition between waiting statuses does not.
//
// Scar: at Springfield orders that had waited for an empty bin were dispatched,
// and every board that prints queue_reason went on saying "Waiting for an empty
// bin" beside a robot that was driving; a released station wait read "Waiting
// for partner robot" mid-unload.
func TestWaitEndsWhenTheOrderMoves(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	// The waiting-to-waiting move is pending → queued, the park.
	o := newPendingOrder("uuid-wait-ends-on-move")
	testutil.MustNoErr(t, orders.Create(db, o), "create")
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for an empty bin in AMR Supermarket", string(protocol.QueueWaitingForMaterial), "finder-group-empty"),
		"park")

	wait := func(step string) (reason, code, cause string) {
		t.Helper()
		got, err := orders.Get(db, o.ID)
		testutil.MustNoErr(t, err, step+": reload")
		return got.QueueReason, got.QueueCode, got.QueueCause
	}

	// Still waiting: pending→queued keeps the wait.
	_, moved, err := orders.UpdateStatusFromWithReason(db, o.ID, string(protocol.StatusPending), string(protocol.StatusQueued),
		"Waiting for an empty bin in AMR Supermarket", string(protocol.QueueWaitingForMaterial), "", nil)
	testutil.MustNoErr(t, err, "pending→queued")
	if !moved {
		t.Fatal("pending→queued was refused")
	}
	if r, _, _ := wait("queued"); r == "" {
		t.Error("pending→queued cleared the wait — the order is still waiting")
	}

	// Moving: queued→in_transit ends it. (The CAS writes the status alone, and
	// `dispatched` names the fleet's job, written by the fleet's yes
	// (orders_dispatched_names_its_job), so the CAS's moving status here is
	// in_transit, the other moving status reachable from queued.)
	moved, err = orders.UpdateStatusFrom(db, o.ID, string(protocol.StatusQueued), string(protocol.StatusInTransit), "robot moving")
	testutil.MustNoErr(t, err, "queued→in_transit")
	if !moved {
		t.Fatal("queued→in_transit was refused")
	}
	if r, c, k := wait("in_transit"); r != "" || c != "" || k != "" {
		t.Errorf("in-transit order still carries its wait: reason=%q code=%q cause=%q", r, c, k)
	}

	// The history keeps the wait it had.
	var sawCode bool
	for _, row := range episodeCodes(t, db, o.ID) {
		if row[1] == string(protocol.QueueWaitingForMaterial) {
			sawCode = true
		}
	}
	if !sawCode {
		t.Errorf("the wait's code left the history: %v", episodeCodes(t, db, o.ID))
	}

	// A station wait on a staged robot, released: staged→in_transit ends it too
	// (the CAS writer carries waitEndsSQL).
	moved, err = orders.UpdateStatusFrom(db, o.ID, string(protocol.StatusInTransit), string(protocol.StatusStaged), "at the station")
	testutil.MustNoErr(t, err, "→staged")
	if !moved {
		t.Fatal("in_transit→staged was refused")
	}
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for partner robot", string(protocol.QueueWaitingForPartner), "station-wait"), "station wait")
	if r, _, _ := wait("staged"); r == "" {
		t.Fatal("setup: the staged order holds no wait")
	}
	moved, err = orders.UpdateStatusFrom(db, o.ID, string(protocol.StatusStaged), string(protocol.StatusInTransit), "released")
	testutil.MustNoErr(t, err, "staged→in_transit")
	if !moved {
		t.Fatal("staged→in_transit was refused")
	}
	if r, c, k := wait("in_transit"); r != "" || c != "" || k != "" {
		t.Errorf("released order still carries its station wait: reason=%q code=%q cause=%q", r, c, k)
	}
}

// TestF1Pin_AWaitIndexAdvanceEndsTheWaitItLeft pins that leaving a wait ends it
// as much as a status move does (waitEndsSQL's rule): the wait_index write
// clears the live wait columns in its own statement, at no statement more.
//
// Scar: the columns were once left to lifecycle.Release, one statement after
// dispatch's appendSegmentAndAdvance wrote wait_index, and in that gap a lane waiter
// carried the station wait's `station-wait`; a floor pass recorded it so.
func TestF1Pin_AWaitIndexAdvanceEndsTheWaitItLeft(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-f1-wait-index")
	testutil.MustNoErr(t, orders.Create(db, o), "create")
	moved, err := orders.UpdateStatusFrom(db, o.ID, string(protocol.StatusPending), string(protocol.StatusStaged), "at the station")
	testutil.MustNoErr(t, err, "→staged")
	if !moved {
		t.Fatal("pending→staged was refused")
	}
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for partner robot", string(protocol.QueueWaitingForPartner), "station-wait"), "the station wait")

	testutil.MustNoErr(t, orders.UpdateWaitIndex(db, o.ID, 0, 1), "advance to the lane wait")

	got, err := orders.Get(db, o.ID)
	testutil.MustNoErr(t, err, "reload")
	if got.WaitIndex != 1 {
		t.Fatalf("wait_index = %d, want 1", got.WaitIndex)
	}
	if got.QueueReason != "" || got.QueueCode != "" || got.QueueCause != "" {
		t.Errorf("the order left wait 0 still carrying its wait: reason=%q code=%q cause=%q — a lane "+
			"waiter labelled with the station wait it already left", got.QueueReason, got.QueueCode, got.QueueCause)
	}
}
