//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// Release and MarkInTransit both target in_transit. appendSegmentAndAdvance
// hands the segment to the fleet first, so the fleet poll can see the robot
// running and call MarkInTransit before the staged-to-in_transit write lands;
// the release's CAS then finds in_transit and refuses. A refused CAS whose
// order already stands at the release's target is not a failure.
// append_fails_closed_docker_test.go holds the other direction: a release that
// did not land stays an error.

// concurrentWriter moves the row without touching the caller's struct, which is
// the race's shape: the in-memory order still says staged. It writes as the
// fleet poll does (MarkInTransit, MarkDelivered), and terminal statuses take
// TerminalizeOrder, as a concurrent cancel does.
func concurrentWriter(t *testing.T, db *store.DB, lc *LifecycleService, id int64, to protocol.Status) {
	t.Helper()
	if protocol.IsTerminal(to) {
		if _, err := db.TerminalizeOrder(id, to, "concurrent writer"); err != nil {
			t.Fatalf("stage the concurrent terminal write to %s: %v", to, err)
		}
		return
	}
	cur, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "the concurrent writer's own read")
	switch to {
	case protocol.StatusInTransit:
		err = lc.MarkInTransit(cur, "", "fleet", protocol.OrderUpdate{})
	case protocol.StatusDelivered:
		err = lc.MarkDelivered(cur, "fleet", protocol.OrderUpdate{})
	default:
		t.Fatalf("no fleet report writes %s", to)
	}
	if err != nil {
		t.Fatalf("stage the concurrent write to %s: %v", to, err)
	}
}

// TestAppendSegment_ConcurrentInTransitIsNotAFailure: the fleet poll wrote the
// status the release wanted first, so the release completed.
//
// Scar: the refused CAS was once reported as a failed release while the robot
// drove on: Edge marked the order failed and Core had it confirmed, seen at
// Springfield and ten times across the fleet in ten days.
func TestAppendSegment_ConcurrentInTransitIsNotAFailure(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
		o.VendorOrderID = "sg-appendconc-benign"
	})
	// MarkInTransit lands between the fleet append and our transition.
	backend.SetOnRelease(func() { concurrentWriter(t, db, d.lifecycle, ord.ID, protocol.StatusInTransit) })

	err := d.appendSegmentAndAdvance(ord, aDropoffSegment(), false, 0, "concurrent probe")
	if err != nil {
		t.Fatalf("a release whose order is already in_transit has met its postcondition and must "+
			"report success; got %v", err)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the append must still have gone out exactly once; release calls = %d", n)
	}
	// The caller keeps using this struct — the gate path reads WaitIndex off it,
	// and a stale `staged` here is the next frame's bug.
	if ord.Status != protocol.StatusInTransit {
		t.Fatalf("the struct must adopt the status we lost the race to write; got %s", ord.Status)
	}
	if ord.WaitIndex != 1 {
		t.Fatalf("the durable witness advanced, so the struct must agree; wait_index = %d", ord.WaitIndex)
	}
	testdb.RequireOrderStatus(t, db, ord.EdgeUUID, protocol.StatusInTransit)
}

// TestAppendSegment_ConcurrentCancelStaysAFailure: the concurrent writer
// cancelled the order, so the release did not land; the caller hears an error,
// and the error still says the fleet has the blocks.
func TestAppendSegment_ConcurrentCancelStaysAFailure(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
		o.VendorOrderID = "sg-appendconc-cancel"
	})
	backend.SetOnRelease(func() { concurrentWriter(t, db, d.lifecycle, ord.ID, protocol.StatusCancelled) })

	err := d.appendSegmentAndAdvance(ord, aDropoffSegment(), false, 0, "concurrent probe")
	if err == nil {
		t.Fatal("a release onto a cancelled order did not complete and must not report success")
	}
	if !IsAppendLanded(err) {
		t.Fatalf("the error must carry that the fleet already has the blocks, or a rollback arm "+
			"frees a corridor the robot is driving into; got %v", err)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the append itself must still have gone out; release calls = %d", n)
	}
}

// TestAppendSegment_ConcurrentDeliveredStaysAFailure: a concurrent write to any
// other non-target status is the same failure. `delivered` is the one a "someone
// moved it" reading would most plausibly wave through, since it looks like
// progress.
func TestAppendSegment_ConcurrentDeliveredStaysAFailure(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
		o.VendorOrderID = "sg-appendconc-delivered"
	})
	backend.SetOnRelease(func() { concurrentWriter(t, db, d.lifecycle, ord.ID, protocol.StatusDelivered) })

	err := d.appendSegmentAndAdvance(ord, aDropoffSegment(), false, 0, "concurrent probe")
	if err == nil {
		t.Fatal("delivered is not the status this release was writing; it must not report success")
	}
	if !IsAppendLanded(err) {
		t.Fatalf("the error must carry that the fleet already has the blocks; got %v", err)
	}
}
