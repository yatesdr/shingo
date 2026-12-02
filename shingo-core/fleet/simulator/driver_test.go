//go:build sim

package simulator

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/fleet"
)

var driverStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// seqResolver maps "sim-N" → N so the driver can resolve distinct order IDs.
type seqResolver struct{}

func (seqResolver) ResolveVendorOrderID(vid string) (int64, error) {
	var n int64
	fmt.Sscanf(vid, "sim-%d", &n)
	return n, nil
}

// runTicks advances the manual clock one second at a time and steps the driver
// each tick — the same cadence StartDriver's goroutine uses, but synchronous.
func runTicks(d *Driver, m *clock.Manual, n int) {
	for i := 0; i < n; i++ {
		m.Advance(time.Second)
		d.step(m.Now())
	}
}

func newTestDriver(t *testing.T, cfg config.SimConfig, seed int64) (*Driver, *SimulatorBackend, *clock.Manual, *captureEmitter) {
	t.Helper()
	m := clock.NewManual(driverStart)
	em := &captureEmitter{}
	s := New(WithClock(m))
	s.InitTracker(em, seqResolver{})
	d := NewDriver(s, cfg, m, rand.New(rand.NewSource(seed)))
	return d, s, m, em
}

// TestDriverAdvancesToFinished: an order advances CREATED → RUNNING → (blocks)
// → FINISHED, and each block fires EmitBlockCompleted, the final delivery's
// just ahead of FINISHED (TestDriverReportsTheLastBlockBeforeTheOrderFinishes).
func TestDriverAdvancesToFinished(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	d, s, m, em := newTestDriver(t, cfg, 1)

	vid := mkTransport(t, s, "o1") // JackLoad@A, JackUnload@B
	runTicks(d, m, 20)

	if got := s.GetOrder(vid).State; got != "FINISHED" {
		t.Fatalf("want FINISHED, got %s", got)
	}
	if len(em.blocks) != 2 {
		t.Fatalf("want 2 block-completed (the pickup, then the delivery), got %d: %+v", len(em.blocks), em.blocks)
	}
	if em.blocks[0].binTask != "JackLoad" || em.blocks[0].location != "A" {
		t.Fatalf("pickup block wrong: %+v", em.blocks[0])
	}
	if em.blocks[1].binTask != "JackUnload" || em.blocks[1].location != "B" {
		t.Fatalf("delivery block wrong: %+v", em.blocks[1])
	}
	// Status sequence should reach RUNNING then FINISHED.
	if !contains(em.status, vid+":RUNNING") || !contains(em.status, vid+":FINISHED") {
		t.Fatalf("status sequence missing RUNNING/FINISHED: %v", em.status)
	}
}

// TestDriverFailRateOneAlwaysFails: fail_rate=1.0 faults every roll, so the
// order ends FAILED, never FINISHED.
func TestDriverFailRateOneAlwaysFails(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 1.0}
	d, s, m, _ := newTestDriver(t, cfg, 7)

	vid := mkTransport(t, s, "o1")
	runTicks(d, m, 20)

	if got := s.GetOrder(vid).State; got != "FAILED" {
		t.Fatalf("want FAILED, got %s", got)
	}
}

// TestDriverStagedOrderWaitsForRelease: a staged order does not advance past
// its released blocks until ReleaseOrder marks it complete.
func TestDriverStagedOrderWaitsForRelease(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	d, s, m, em := newTestDriver(t, cfg, 3)

	res, err := s.CreateOrder(fleet.CreateOrderRequest{
		ExternalID: "staged",
		Blocks:     []fleet.OrderBlock{{BlockID: "b0", Location: "P", BinTask: "JackLoad", Action: protocol.ActionPickup}},
		Complete:   false,
	})
	testutil.MustNoErr(t, err, "CreateOrder")
	vid := res.VendorOrderID

	runTicks(d, m, 20)
	if got := s.GetOrder(vid).State; got == "FINISHED" {
		t.Fatalf("staged order must not finish before release; state=%s", got)
	}
	if len(em.blocks) != 1 || em.blocks[0].binTask != "JackLoad" {
		t.Fatalf("expected the one released block to complete, got %+v", em.blocks)
	}

	// Release the final leg.
	testutil.MustNoErr(t, s.ReleaseOrder(vid, []fleet.OrderBlock{{BlockID: "b1", Location: "Q", BinTask: "JackUnload", Action: protocol.ActionDropoff}}, true), "ReleaseOrder")
	runTicks(d, m, 20)
	if got := s.GetOrder(vid).State; got != "FINISHED" {
		t.Fatalf("want FINISHED after release, got %s", got)
	}
}

// TestReleaseOrderIdempotentForSettledOrder: a release for an order that has
// reached a terminal state (cancelled, still held) returns nil, so a late
// release (Core's complex release racing a fault's FAILED) does not fail the
// order a second time on the Edge. Settled orders only: a release for an ID the
// backend never issued is an error (TestReleaseOrderNeverIssuedIsAnError).
func TestReleaseOrderIdempotentForSettledOrder(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	_, s, _, _ := newTestDriver(t, cfg, 7)

	// Settled (terminal) order still in the map → no-op. Create, cancel (→ STOPPED),
	// then release.
	res, err := s.CreateOrder(fleet.CreateOrderRequest{
		ExternalID: "settled", Blocks: []fleet.OrderBlock{{BlockID: "b0", Location: "P", BinTask: "JackLoad", Action: protocol.ActionPickup}},
		Complete: false,
	})
	testutil.MustNoErr(t, err, "CreateOrder")
	testutil.MustNoErr(t, s.CancelOrder(res.VendorOrderID), "CancelOrder")
	if err := s.ReleaseOrder(res.VendorOrderID, []fleet.OrderBlock{{BlockID: "b1", Location: "Q", BinTask: "JackUnload", Action: protocol.ActionDropoff}}, true); err != nil {
		t.Errorf("release of a settled (STOPPED) order should be a no-op, got %v", err)
	}
}

// TestDriverDeterministicWithSeed: two runs with one seed and config produce
// the same transition sequence, faults and jitter included.
func TestDriverDeterministicWithSeed(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0.2, FailRate: 0.15}
	run := func() []string {
		d, s, m, em := newTestDriver(t, cfg, 99)
		for i := 0; i < 6; i++ {
			mkTransport(t, s, fmt.Sprintf("o%d", i))
		}
		runTicks(d, m, 120)
		return em.status
	}
	a, b := run(), run()
	if len(a) == 0 {
		t.Fatal("expected some transitions")
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("non-deterministic transition sequence:\n a=%v\n b=%v", a, b)
	}
	// With fail_rate>0 six orders normally mix FINISHED and FAILED; logged
	// only, not asserted.
	if !contains(a, "sim-1:FINISHED") && !contains(a, "sim-2:FINISHED") {
		t.Logf("no FINISHED in %v (unusual but not necessarily wrong)", a)
	}
}

// TestDriverEvictsFinishedOrders: eviction runs on the tick; a finished order
// is reaped after the retention window, its progress bookkeeping with it.
func TestDriverEvictsFinishedOrders(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	d, s, m, _ := newTestDriver(t, cfg, 5)

	vid := mkTransport(t, s, "o1")
	runTicks(d, m, 20) // drive to FINISHED (terminalAt stamped)
	if s.GetOrder(vid).State != "FINISHED" {
		t.Fatalf("setup: order should be FINISHED")
	}
	// Advance past the retention window; the next tick's sweep reaps it.
	runTicks(d, m, int(defaultRetention/time.Second)+2)
	if s.HasOrder(vid) {
		t.Fatalf("order should have been evicted after retention")
	}
	if _, leaked := d.progress[vid]; leaked {
		t.Fatalf("driver leaked progress bookkeeping for evicted order")
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// The tests below pin the driver's side of a deferred transition: held, not
// dropped, and retried as the RDS poller retries a resolver miss.

// flakyResolver misses until flipped, then maps "sim-N" → N like seqResolver.
type flakyResolver struct {
	seq    seqResolver
	resist bool
}

func (r *flakyResolver) ResolveVendorOrderID(vid string) (int64, error) {
	if r.resist {
		return 0, errors.New("UpdateOrderVendor has not landed yet")
	}
	return r.seq.ResolveVendorOrderID(vid)
}

// TestDriverDeferredRunningRetriesToInTransit: the first RUNNING defers (the
// window between CreateOrder and the vendor ID landing on Core's order), the
// driver stays in phaseCreated with nothing emitted, and once the resolver
// resolves the retry drives RUNNING with the robot on it (in_transit on Core).
//
// Scar: the simulator once committed the state before resolving and dropped
// the emission on a miss. The order then sat at acknowledged on the Edge for
// the rest of the run, and nothing logged the loss.
func TestDriverDeferredRunningRetriesToInTransit(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	m := clock.NewManual(driverStart)
	em := &captureEmitter{}
	s := New(WithClock(m))
	res := &flakyResolver{resist: true}
	s.InitTracker(em, res)
	d := NewDriver(s, cfg, m, rand.New(rand.NewSource(3)))

	vid := mkTransport(t, s, "o1")
	// First tick (t=1): the driver schedules the advance (deadline =
	// createdFraction × transit = 1.5 s). The t=2 tick is still before the
	// deadline; the t=3 tick fires the first RUNNING attempt, whose report
	// defers while resist holds.
	runTicks(d, m, 3)
	if got := s.GetOrder(vid).State; got != "CREATED" {
		t.Fatalf("a deferred first RUNNING must leave the order CREATED; got %q", got)
	}
	if len(em.status) != 0 {
		t.Fatalf("nothing may emit on a deferral; emitted %v", em.status)
	}
	if p := d.progress[vid]; p.phase != phaseCreated {
		t.Fatalf("the driver must stay in phaseCreated across a deferral; phase=%v", p.phase)
	}

	// The resolver resolves; the next tick's retry carries it the rest of the
	// way — including to in_transit on Core (the waybill went out with the
	// robot id).
	res.resist = false
	runTicks(d, m, 1)
	if got := s.GetOrder(vid).State; got != "RUNNING" {
		t.Fatalf("the retry must drive RUNNING; got %q", got)
	}
	if len(em.assigned) != 1 || em.assigned[0] != vid+":AMR-01" {
		t.Fatalf("the waybill must carry the robot on the retried RUNNING; got %v", em.assigned)
	}
	if got := s.MapState(s.GetOrder(vid).State); got != "in_transit" {
		t.Fatalf("RUNNING maps to in_transit; got %q", got)
	}
}

// TestDriverDeferredWaitingDoesNotLatchStaged: a deferred WAITING leaves
// p.staged unlatched, and the retry drives WAITING and latches it once the
// report lands. A latched staged with no WAITING committed is an order frozen
// at in_transit.
func TestDriverDeferredWaitingDoesNotLatchStaged(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, JitterPct: 0, FailRate: 0}
	m := clock.NewManual(driverStart)
	em := &captureEmitter{}
	s := New(WithClock(m))
	res := &flakyResolver{resist: true}
	s.InitTracker(em, res)
	d := NewDriver(s, cfg, m, rand.New(rand.NewSource(11)))

	// A staged-shape order: one pickup block, Complete=false — the driver
	// drains it and dwells at the wait point, where it drives WAITING.
	created, err := s.CreateOrder(fleet.CreateOrderRequest{
		ExternalID: "waiter",
		Blocks:     []fleet.OrderBlock{{BlockID: "b0", Location: "P", BinTask: "JackLoad", Action: protocol.ActionPickup}},
		Complete:   false,
	})
	testutil.MustNoErr(t, err, "CreateOrder")
	vid := created.VendorOrderID

	// The resolver resolves from the start.
	res.resist = false
	// Step to the tick the pickup block completes (its EmitBlockCompleted).
	// The WAITING attempt is due a transit (5 s) later.
	for i := 0; i < 20; i++ {
		runTicks(d, m, 1)
		if len(em.blocks) == 1 {
			break
		}
	}
	if len(em.blocks) != 1 {
		t.Fatalf("setup: the pickup block never completed; blocks=%v", em.blocks)
	}
	if got := s.GetOrder(vid).State; got != "RUNNING" {
		t.Fatalf("setup: order should dwell RUNNING after its released block, got %q", got)
	}

	// Resist across the WAITING attempt, due 5 ticks after the completion:
	// it defers, and p.staged must not latch.
	res.resist = true
	runTicks(d, m, 5)
	if got := s.GetOrder(vid).State; got != "RUNNING" {
		t.Fatalf("a deferred WAITING must not advance the state; got %q", got)
	}
	if p := d.progress[vid]; p.staged {
		t.Fatalf("a deferred WAITING must not latch p.staged")
	}
	if contains(em.status, vid+":WAITING") {
		t.Fatalf("no WAITING may emit on the deferral; emitted %v", em.status)
	}

	// Resolve: the retried WAITING lands (the deferral re-armed the deadline
	// at +1 s) and the staged latch lands with it.
	res.resist = false
	runTicks(d, m, 1)
	if got := s.GetOrder(vid).State; got != "WAITING" {
		t.Fatalf("the retried WAITING must land; got %q", got)
	}
	if p := d.progress[vid]; !p.staged {
		t.Fatalf("the landed WAITING must latch p.staged")
	}
}
