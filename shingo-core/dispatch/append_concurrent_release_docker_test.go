//go:build docker

package dispatch

import (
	"errors"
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

// mustClaim takes o's claim at its wait (waitClaim), as a releaser does before
// it appends, and gives it up when the test ends. The claim's order is the row
// read under it: the struct the append keeps in step.
func mustClaim(t *testing.T, d *Dispatcher, o *orders.Order) *waitClaim {
	t.Helper()
	c, err := d.claimWait(o.ID, o.WaitIndex)
	testutil.MustNoErr(t, err, "claim the order at its wait")
	t.Cleanup(c.release)
	return c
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

	c := mustClaim(t, d, ord)
	ord = c.order
	err := d.appendSegmentAndAdvance(c, aDropoffSegment(), false, 0, "concurrent probe")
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

	err := d.appendSegmentAndAdvance(mustClaim(t, d, ord), aDropoffSegment(), false, 0, "concurrent probe")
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

	err := d.appendSegmentAndAdvance(mustClaim(t, d, ord), aDropoffSegment(), false, 0, "concurrent probe")
	if err == nil {
		t.Fatal("delivered is not the status this release was writing; it must not report success")
	}
	if !IsAppendLanded(err) {
		t.Fatalf("the error must carry that the fleet already has the blocks; got %v", err)
	}
}

// TestAppendSegment_ASecondAppendAtOneWaitIsTurnedAway: a second releaser of one
// order at one wait, arriving while the first is at the fleet, is turned away
// at its claim (waitClaim). ClaimAppend's UPDATE changes nothing its own WHERE
// reads, and wait_index advances after the fleet call, so without the claim
// both pass and the robot is sent the segment twice. Nobody waits: the second
// returns at once, inside the first's fleet call, on the same goroutine.
func TestAppendSegment_ASecondAppendAtOneWaitIsTurnedAway(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
		o.VendorOrderID = "sg-appendconc-second"
	})
	second := *ord
	var inner error
	fired := false
	backend.SetOnRelease(func() {
		if fired {
			return
		}
		fired = true
		_, inner = d.claimWait(second.ID, second.WaitIndex)
	})

	c := mustClaim(t, d, ord)
	ord = c.order
	if err := d.appendSegmentAndAdvance(c, aDropoffSegment(), false, 0, "first probe"); err != nil {
		t.Fatalf("the first append must land; got %v", err)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1: two appends at one wait both passed the claim", n)
	}
	if !errors.Is(inner, errAppendInFlight) || !errors.Is(inner, ErrAppendNotOwed) {
		t.Fatalf("the second claim's error = %v, want errAppendInFlight, which matches ErrAppendNotOwed", inner)
	}
	if second.WaitIndex != 0 || ord.WaitIndex != 1 {
		t.Fatalf("wait indexes: second %d, first %d; want 0 and 1: only the first advanced", second.WaitIndex, ord.WaitIndex)
	}
	got, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload the order")
	if got.WaitIndex != 1 {
		t.Fatalf("the row's wait_index = %d, want 1", got.WaitIndex)
	}
}

// TestAppendSegment_AStaleCopyDoesNotTurnAwayTheNextWait: the claim's key is the
// order and the wait, not the order. A caller holding a stale copy at wait N-1
// holds its key until its read finds the row moved; a caller at wait N arriving
// then is not turned away by it. The test holds the stale caller's key for the
// whole call, and a second caller at N still meets the first, so the claim is
// not off.
func TestAppendSegment_AStaleCopyDoesNotTurnAwayTheNextWait(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusStaged
		o.VendorOrderID = "sg-appendconc-stale"
	})
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(ord.ID, 0, 1), "stand the order at wait 1")
	ord.WaitIndex = 1
	stale := appendKey{order: ord.ID, wait: 0}
	d.appending.Store(stale, struct{}{})
	defer d.appending.Delete(stale)

	second := *ord
	var inner error
	fired := false
	backend.SetOnRelease(func() {
		if fired {
			return
		}
		fired = true
		_, inner = d.claimWait(second.ID, second.WaitIndex)
	})

	c := mustClaim(t, d, ord)
	ord = c.order
	if err := d.appendSegmentAndAdvance(c, aDropoffSegment(), false, 0, "probe at wait 1"); err != nil {
		t.Fatalf("an append at wait 1 was refused while a stale caller held wait 0: %v", err)
	}
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("the fleet was sent the segment %d times, want 1", n)
	}
	if !errors.Is(inner, errAppendInFlight) {
		t.Fatalf("a second claim at wait 1 during the first's fleet call: error %v, want errAppendInFlight", inner)
	}
	if ord.WaitIndex != 2 {
		t.Fatalf("wait_index after the append = %d, want 2", ord.WaitIndex)
	}
}

// TestAppendSegment_ACancelTakesNoClaimOnTheWait: a cancel of an order whose
// wait a releaser has claimed (waitClaim) is not turned away by the claim: it
// asks the fleet to stop the job and ends the order while the claim is held.
// The releaser's append, made after, is refused by ClaimAppend (the order has
// ended) and sends the fleet nothing. A cancel that lands inside the fleet
// call instead is TestAppendSegment_ConcurrentCancelStaysAFailure.
func TestAppendSegment_ACancelTakesNoClaimOnTheWait(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	ord := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = protocol.StatusStaged })
	testutil.MustNoErr(t, db.UpdateOrderVendor(ord.ID, "sg-appendconc-claimed-cancel", "WAITING", ""), "the fleet's job")
	ord = prReload(t, db, ord.ID)
	c := mustClaim(t, d, ord)

	d.lifecycle.CancelOrder(prReload(t, db, ord.ID), ord.StationUID, "cancelled by an operator", CancelCause{})
	if got := prReload(t, db, ord.ID); got.Status != StatusCancelled {
		t.Fatalf("the cancel under a releaser's claim left the order %s, want cancelled: a cancel takes no claim", got.Status)
	}
	if stops := backend.CancelRequests(); len(stops) != 1 || stops[0] != ord.VendorOrderID {
		t.Errorf("the cancel's fleet stops = %v, want the job %s once", stops, ord.VendorOrderID)
	}

	err := d.appendSegmentAndAdvance(c, aDropoffSegment(), false, 0, "a release under its claim")
	if !errors.Is(err, ErrAppendNotOwed) {
		t.Fatalf("the release after the cancel: %v, want ErrAppendNotOwed (ClaimAppend refuses an ended order)", err)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("the release after the cancel sent the fleet %d segment(s), want none", n)
	}
}
