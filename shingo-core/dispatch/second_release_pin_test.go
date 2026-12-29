//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// A release that arrives for a leg Core has already released past its last
// station wait declares nothing. The run's shape (order 337): the first release
// pulled the bin's parts lineside and emptied it; a second press, 160 ms later
// and with no wait echo, arrived once the leg was in transit past its only wait
// and set the emptied bin back to 20, stock that does not exist.
func TestHandleOrderRelease_SecondReleasePastTheWaitDeclaresNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	order, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-second-release", "BIN-SECOND-RELEASE")

	empty := 0
	wait := 0
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-second-release",
		RemainingUOP: &empty,
		Disposition:  &protocol.UOPDisposition{Kind: protocol.DispositionReleaseEmpty},
		CalledBy:     "operator",
		StationWait:  &wait,
	})
	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "get order")
	if got.WaitIndex != 1 {
		t.Fatalf("WaitIndex after the first release = %d, want 1", got.WaitIndex)
	}
	// The release put the leg in transit past its only wait; the robot drives on.
	if got.Status != StatusInTransit {
		t.Fatalf("status after the first release = %s, want in_transit", got.Status)
	}
	first, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	if first.UOPRemaining != 0 {
		t.Fatalf("UOPRemaining after the first release = %d, want 0", first.UOPRemaining)
	}

	partial := 20
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-second-release",
		RemainingUOP: &partial,
		Disposition:  &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial, Count: 20},
		CalledBy:     "operator",
	})

	b, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	if b.UOPRemaining != 0 {
		t.Errorf("UOPRemaining after a second release past the wait = %d, want 0: the release declared a count for a leg Core had already released", b.UOPRemaining)
	}
	msgs, err := db.ListPendingOutbox(20)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == string(protocol.TypeOrderError) {
			t.Errorf("error reply enqueued for a repeat release of a moving leg: %s", m.Payload)
		}
	}
}

// TestHandleOrderRelease_ASecondReleaseAtTheFleetIsRefused: two releases of one
// order at one station wait, the second arriving while the first is at the
// fleet. Core's test-orders page is the door that can send it: its direct tab
// calls HandleOrderRelease on the request's goroutine and its Release button
// stays live, so a double click does. The fleet is called once, and the second
// is refused with invalid_state in a sentence that says why; the page shows it
// as "Error: " and the sentence (apiDirectOrderRelease, refusalDetail).
func TestHandleOrderRelease_ASecondReleaseAtTheFleetIsRefused(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)
	order, _ := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-double-click", "BIN-DOUBLE-CLICK")
	appends := len(backend.ReleaseCalls())

	release := func(envID string) []protocol.OrderError {
		env := testEnvelope()
		env.ID = envID
		return d.RefusalsFor(env, func() {
			d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: "uuid-double-click"})
		})
	}
	var second []protocol.OrderError
	fired := false
	backend.SetOnRelease(func() {
		if fired {
			return
		}
		fired = true
		second = release("env-second-click")
	})
	first := release("env-first-click")

	if n := len(backend.ReleaseCalls()) - appends; n != 1 {
		t.Fatalf("the fleet was sent the release %d times, want 1", n)
	}
	if len(first) != 0 {
		t.Fatalf("the first release was refused: %+v", first)
	}
	const want = "another release of this order is at the fleet now: this one was not sent"
	if len(second) != 1 || second[0].ErrorCode != "invalid_state" || second[0].Detail != want {
		t.Fatalf("the second release's refusals = %+v, want one invalid_state saying %q", second, want)
	}
	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the order")
	if got.WaitIndex != 1 || got.Status != StatusInTransit {
		t.Fatalf("the order is %s at wait index %d, want in_transit at 1: the first release's", got.Status, got.WaitIndex)
	}
}

// TestRelease_ATurnedAwayClaimantWritesNothing: the second of two releases at
// one station wait, arriving while the first is at the fleet, is turned away at
// its claim, before it writes a count. Turned away at the append instead, it
// had already set the bin the first release emptied back to its own count.
func TestRelease_ATurnedAwayClaimantWritesNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-claimant", "BIN-CLAIMANT")

	release := func(envID string, remaining int, kind protocol.UOPDispositionKind) []protocol.OrderError {
		env := testEnvelope()
		env.ID = envID
		return d.RefusalsFor(env, func() {
			d.HandleOrderRelease(env, &protocol.OrderRelease{
				OrderUUID:    "uuid-claimant",
				RemainingUOP: &remaining,
				Disposition:  &protocol.UOPDisposition{Kind: kind, Count: remaining},
				CalledBy:     "operator",
			})
		})
	}
	var second []protocol.OrderError
	fired := false
	backend.SetOnRelease(func() {
		if fired {
			return
		}
		fired = true
		second = release("env-claimant-second", 20, protocol.DispositionReleasePartial)
	})
	if first := release("env-claimant-first", 0, protocol.DispositionReleaseEmpty); len(first) != 0 {
		t.Fatalf("the first release was refused: %+v", first)
	}

	if len(second) != 1 || second[0].ErrorCode != "invalid_state" {
		t.Fatalf("the second release's refusals = %+v, want one invalid_state", second)
	}
	b, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	if b.UOPRemaining != 0 {
		t.Fatalf("the bin holds %d after the turned-away release, want the first release's 0: a release "+
			"turned away wrote its count", b.UOPRemaining)
	}
}
