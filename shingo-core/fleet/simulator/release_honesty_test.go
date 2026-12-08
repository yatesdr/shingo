package simulator

import (
	"errors"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/fleet"
)

// TestReleaseOrderNeverIssuedIsAnError: a release for an ID this backend never
// issued is an error naming it, unlike a settled order's (moot, nil): there is
// no mission to append to, and Core must not record the append. The error is
// fleet.ErrOrderEnded: no mission holds anyone, so a caller finding it with
// errors.Is may carry on (a maintenance release still closes the call).
func TestReleaseOrderNeverIssuedIsAnError(t *testing.T) {
	s := New()

	err := s.ReleaseOrder("sim-does-not-exist", []fleet.OrderBlock{
		{BlockID: "b1", Location: "A", BinTask: "JackUnload", Action: protocol.ActionDropoff},
	}, true)
	if err == nil {
		t.Fatal("release of a never-issued mission must fail, not report success")
	}
	if !strings.Contains(err.Error(), "never issued") {
		t.Fatalf("the error must name what is wrong; got %q", err)
	}
	if !errors.Is(err, fleet.ErrOrderEnded) {
		t.Fatalf("a never-issued mission is an ended one: errors.Is(err, fleet.ErrOrderEnded) = false, err %q", err)
	}
}

// The idempotent arm is the one that has to keep working: an order that reached
// a terminal state and was evicted still absorbs a late release without error,
// because the release genuinely is moot and a hard error there cascades a
// spurious second failure onto the Edge.
func TestReleaseOrderSettledAndEvictedStaysIdempotent(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := clock.NewManual(start)
	s := New(WithClock(m))

	id := mkTransport(t, s, "settled")
	s.DriveState(id, "FINISHED")
	m.Advance(10 * time.Minute)
	if n := s.EvictTerminalBefore(m.Now()); n != 1 {
		t.Fatalf("want 1 evicted, got %d", n)
	}
	if s.HasOrder(id) {
		t.Fatalf("%s should have been evicted", id)
	}

	testutil.MustNoErr(t, s.ReleaseOrder(id, []fleet.OrderBlock{
		{BlockID: "late", Location: "B", BinTask: "JackUnload", Action: protocol.ActionDropoff},
	}, true), "release of a settled-and-evicted order must stay idempotent")
}

// A terminal order still in the map is the same moot case one step earlier, and
// keeps the same answer.
func TestReleaseOrderTerminalButUnevictedStaysIdempotent(t *testing.T) {
	s := New()

	id := mkTransport(t, s, "terminal")
	s.DriveState(id, "FINISHED")

	testutil.MustNoErr(t, s.ReleaseOrder(id, []fleet.OrderBlock{
		{BlockID: "late", Location: "B", BinTask: "JackUnload", Action: protocol.ActionDropoff},
	}, true), "release of a terminal order must stay idempotent")
}

// TestReleaseOrderRefusesAfterTheBackendForgets: a live staged mission takes
// its release; a fresh backend, which is what a Core restart hands the
// in-process fleet, refuses the same release.
//
// Scar: when the simulator answered nil to every miss, Core restarted
// mid-run, the fleet forgot its three in-flight missions, and every later
// append to them was acknowledged. Core's error arm for a failed append
// (dispatch's dig dwell keeps the source-lane hold) never fired, and a whole
// measured window was unreadable.
func TestReleaseOrderRefusesAfterTheBackendForgets(t *testing.T) {
	s := New()
	res, err := s.CreateOrder(fleet.CreateOrderRequest{
		ExternalID: "staged",
		Blocks:     []fleet.OrderBlock{{BlockID: "head", Location: "A", BinTask: "JackLoad", Action: protocol.ActionPickup}},
		Complete:   false,
	})
	testutil.MustNoErr(t, err, "CreateOrder")
	tail := []fleet.OrderBlock{{BlockID: "tail", Location: "B", BinTask: "JackUnload", Action: protocol.ActionDropoff}}
	testutil.MustNoErr(t, s.ReleaseOrder(res.VendorOrderID, tail, true), "release against a live mission must succeed")

	restarted := New() // the fleet a restarted Core wakes up next to
	testutil.MustNoErr(t, s.ReleaseOrder(res.VendorOrderID, tail, true), "sanity: the original backend still holds the mission")
	if err := restarted.ReleaseOrder(res.VendorOrderID, tail, true); err == nil {
		t.Fatal("a backend that never issued the mission must refuse the append")
	}
}
