//go:build sim

package engine

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

func newTestSimOperator(clk clock.Clock) *simOperator {
	return &simOperator{
		e:       &Engine{logFn: func(string, ...any) {}, debugFn: func(string, ...any) {}},
		clk:     clk,
		ctx:     context.Background(),
		pending: make(map[int64]bool),
		// The cap's backoff state. A fixture that leaves it nil panics the moment
		// an order reaches the cap, which is exactly the path several of these
		// tests drive — construct the type fully rather than partially.
	}
}

// TestSimOperator_FiresOnceAfterDelay: a delivered event fires the operator
// action after the delay, and a duplicate delivery to the same node while the
// first is pending does not double-fire.
func TestSimOperator_FiresOnceAfterDelay(t *testing.T) {
	m := clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	op := newTestSimOperator(m)
	var calls atomic.Int32
	op.classify = func(int64) (time.Duration, string, func() error, bool) {
		return 5 * time.Second, "load", func() error { calls.Add(1); return nil }, true
	}

	op.schedule(42)
	op.schedule(42) // duplicate while pending — must be dropped (dedup is synchronous)

	// Drive the manual clock until the single worker's delay elapses. Advancing
	// before the worker registers its waiter is harmless; loop until it fires.
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		m.Advance(5 * time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // a wrongly-spawned dup worker would fire here

	if got := calls.Load(); got != 1 {
		t.Fatalf("want exactly 1 action (deduped, after delay), got %d", got)
	}
	op.mu.Lock()
	stillPending := op.pending[42]
	op.mu.Unlock()
	if stillPending {
		t.Fatal("pending[42] should be cleared after the action ran")
	}
}

// TestSimOperator_NoActionWhenNotClassified: a node that does not classify as a
// loader or unloader produces no action.
func TestSimOperator_NoActionWhenNotClassified(t *testing.T) {
	m := clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	op := newTestSimOperator(m)
	var calls atomic.Int32
	op.classify = func(int64) (time.Duration, string, func() error, bool) {
		return 0, "", nil, false
	}
	op.schedule(7)
	m.Advance(10 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("want 0 actions for an unclassified node, got %d", calls.Load())
	}
}

// TestSimOperator_IgnoresNilProcessNode: a delivery with no ProcessNodeID is
// ignored (no panic, no schedule).
func TestSimOperator_IgnoresNilProcessNode(t *testing.T) {
	op := newTestSimOperator(clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	op.classify = func(int64) (time.Duration, string, func() error, bool) {
		t.Fatal("classify must not run for a nil-ProcessNodeID delivery")
		return 0, "", nil, false
	}
	op.onDelivered(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{OrderID: 1}})
	time.Sleep(20 * time.Millisecond)
}

// TestSimOperator_OutboundDeliveryDoesNotScheduleAClear: a manual_swap
// unloader's U2 leg carries the drained carrier away (source FGN_001,
// destination SYN_PRESS_EMPTIES) and is tracked at FGN_001's process node, so
// its delivery schedules no CLEAR at the node the same order just emptied.
//
// Scar: it did, and the worker found nothing, burned its eight retries in about
// three sim-seconds and gave up before the next carrier came; the dedupe then
// let that run swallow the real one. 115 give-ups in one sim run, on a fixture
// whose empty pool refills only when carriers are cleared.
func TestSimOperator_OutboundDeliveryDoesNotScheduleAClear(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: 1, CoreNodeName: "FGN_001", Code: "FG1", Name: "FGN_001", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")

	out, err := db.CreateOrder("u2-empty-out", orders.TypeMove, &nodeID, false, 1,
		"SYN_PRESS_EMPTIES", "", "FGN_001", protocol.Height{}, true, "ASSY", "", "")
	testutil.MustNoErr(t, err, "create U2 order")
	in, err := db.CreateOrder("u1-full-in", orders.TypeRetrieve, &nodeID, false, 1,
		"FGN_001", "", "SYN_MARKET", protocol.Height{}, true, "ASSY", "", "")
	testutil.MustNoErr(t, err, "create U1 order")

	op := newTestSimOperator(clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	op.e = eng

	if op.deliveryLandedHere(OrderDeliveredEvent{OrderID: out, ProcessNodeID: &nodeID}) {
		t.Error("the U2 empty-out leg counted as a delivery TO FGN_001 — it is the carrier leaving, " +
			"and scheduling a clear on it is what burned the retry budget before the real arrival")
	}
	if !op.deliveryLandedHere(OrderDeliveredEvent{OrderID: in, ProcessNodeID: &nodeID}) {
		t.Error("the U1 full-in leg did NOT count as a delivery to FGN_001 — this is the arrival the " +
			"clear exists for, and skipping it would stop every clear instead of the spurious ones")
	}

	// Unreadable inputs keep the old behaviour: this narrows a noisy trigger, it
	// does not add a gate with its own way to fail closed.
	missing := int64(999999)
	if !op.deliveryLandedHere(OrderDeliveredEvent{OrderID: in, ProcessNodeID: &missing}) {
		t.Error("an unresolvable process node must schedule as before, not be silently skipped")
	}
}

// TestSimOperator_ReconcileDrivesEveryScheduler: reconcile, the restart-safety
// net, calls every schedule* helper the operator declares, read from
// sim_operator.go's source. A source scan, not a behaviour test, because the
// property is general: the net covers every action the live handlers drive, and
// a scheduler added with a live-only trigger fails here. The A/B cutover has no
// scheduler: the release commit flips the pair (commitFlip), so it rides every
// release and reconcile's scheduleRelease covers it.
//
// Scar: scheduleFlip had one caller, onOrderCreated, so the cutover was
// live-event-only. A sequential press's evac could not release until the line
// flipped, nothing flipped unless an order was created there, and none could be:
// 444 refusals, five robots pinned, PANEL-B dark for four sim-hours.
//
// MUTATION: remove a schedule* call from reconcile; this names it.
func TestSimOperator_ReconcileDrivesEveryScheduler(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Clean("sim_operator.go"))
	if err != nil {
		t.Fatalf("read sim_operator.go: %v", err)
	}
	body := string(src)

	// Every scheduler the operator declares.
	decl := regexp.MustCompile(`func \(op \*simOperator\) (schedule\w*)\(`)
	var schedulers []string
	for _, m := range decl.FindAllStringSubmatch(body, -1) {
		schedulers = append(schedulers, m[1])
	}
	if len(schedulers) < 3 {
		t.Fatalf("found %d schedule* helpers (%v) — the scan has drifted from the file and this test "+
			"is checking nothing", len(schedulers), schedulers)
	}

	// reconcile's body, from its declaration to the next top-level func.
	start := strings.Index(body, "func (op *simOperator) reconcile()")
	if start < 0 {
		t.Fatal("reconcile() not found — this test has drifted from the file")
	}
	rest := body[start+1:]
	end := strings.Index(rest, "\nfunc ")
	if end < 0 {
		end = len(rest)
	}
	reconcileBody := rest[:end]

	for _, s := range schedulers {
		if !strings.Contains(reconcileBody, "op."+s+"(") {
			t.Errorf("reconcile() never calls %s, so that action fires ONLY on a live event. An "+
				"operator restart, or a cell whose state needs the action before any new order "+
				"arrives, strands it forever — which is the A/B cutover deadlock this test was "+
				"written for. The restart-safety net has to cover every action, not most of them.", s)
		}
	}
}

// TestStageTwoPin_G17_TheSimClearsAtStageTwo is the role census's G17
// (stage_two_window_pins_test.go has the rest): at a stage-2 window the sim's
// auto-operator CLEARs, and its sweep acts on a stocked cart there, never on a
// bare one.
//
// Scar: on the lane-stress rig an unloader took a full bin through Core's
// delivery-node fallback, which binds the bin without a delivered event, so no
// CLEAR was scheduled and the order went terminal before reconcile ran. That
// window produced 41% of the plant's empty carriers; the pool drained and the
// rig stopped for two and a half hours. The sweep asks the node, not an order.
func TestStageTwoPin_G17_TheSimClearsAtStageTwo(t *testing.T) {
	r := newStageTwoRig(t, stageTwoMode('a'))
	op := newTestSimOperator(clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	op.e = r.eng
	if _, label, _, ok := op.classifyFromClaim(r.nodes[s2W1]); !ok || label != "clear" {
		t.Errorf("classifyFromClaim at a stage-2 window = (%q, %v), want a clear", label, ok)
	}

	r.core.set(s2W1, true, "")              // a bare cart
	r.core.setCount(s2W2, true, s2Part, 40) // a stocked one
	seen := make(chan int64, 4)
	op.classify = func(id int64) (time.Duration, string, func() error, bool) {
		seen <- id
		return 0, "", nil, false
	}
	op.sweepManualSwapNodes()
	var got []int64
	for deadline := time.After(300 * time.Millisecond); ; {
		select {
		case id := <-seen:
			got = append(got, id)
			continue
		case <-deadline:
		}
		break
	}
	if len(got) != 1 || got[0] != r.nodes[s2W2] {
		t.Errorf("the sweep scheduled nodes %v, want only %s (%d): the stocked cart, not the bare one",
			got, s2W2, r.nodes[s2W2])
	}
}
