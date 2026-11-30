//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestHandleChildOrderFailure_ReleasesTheLane: HandleChildOrderFailure fires
// once (engine wiring, on the failure event) with no retry, so a compound whose
// child fails must not leave its lane locked. The release works off a snapshot
// taken before the parent is terminalized, because terminalization deletes the
// parent's reservations and a lane read after it would wake nobody. The
// handler's unresolvable-parent arm is defensive and not constructible against
// the schema (reservations FK order_id and node_id), so this pins the release.
//
// Scar: this test once locked a lane and parent that did not exist; the
// reservation was never written, and IsLocked reported a lock never taken.
func TestHandleChildOrderFailure_ReleasesTheLane(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, "CLR-LANE", 3)
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusReshuffling
	})
	// A leg that died, plus one still pending behind it, so the chapter has a
	// leg to cancel and close.
	deadLeg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Status = StatusFailed
		o.ErrorDetail = "the robot stopped responding"
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Status = StatusPending
	})
	_ = child

	if !d.laneLock.TryLock(lane, parent.ID) {
		t.Fatal("TryLock failed")
	}
	if !d.laneLock.IsLocked(lane) {
		t.Fatal("precondition: the lane must actually be locked, or this test is the old one again")
	}

	d.HandleChildOrderFailure(parent.ID, deadLeg.ID)

	// The disposition is the second step, and it releases the lane: the failure
	// closes the chapter, and the corridor stays the parent's until the
	// cancelled legs land (a lane released with a moving leg inside is the
	// re-burial window). In the plant the engine's chapter-end arm makes this
	// call on another goroutine.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "dispose of the closed chapter")

	if d.laneLock.IsLocked(lane) {
		t.Error("lane still locked after the chapter closed; want released")
	}
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload parent")
	// The dissolved parent resumes `reshuffling → pending`.
	if after.Status != StatusPending {
		t.Errorf("parent status = %q, want %q — the demand survives its dig's failure",
			after.Status, StatusPending)
	}
}
