//go:build sim

package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
)

// ---------------------------------------------------------------------------
// The sim operator can push the RELEASE BUTTON, not just release one leg.
//
// ReleaseOrderWithLineside is the per-ORDER API door; ReleaseStagedOrders is
// the per-NODE one, and it is the only thing an operator can actually press.
// While the per-leg path was the only one a sim ran, everything the pair path
// owns had no sim coverage at all: the lift hold on a placing leg while its
// sibling is still coming, the press paperwork, the held leg's intent, and the
// disposition split.
// ---------------------------------------------------------------------------

// TestSimOperator_SwapReleaseDelayIsConfigurable pins the knob: unset, the
// delay is the default; set, it is the configured one.
//
// Scar: a scenario built to observe a HELD release had three seconds to look
// before the operator released anyway; a run against a collision gate lost
// that window 480 times to this timer and reported the gate as never firing.
func TestSimOperator_SwapReleaseDelayIsConfigurable(t *testing.T) {
	t.Parallel()
	op := newTestSimOperator(nil)
	if got := op.swapReleaseDelay(); got != defaultSwapReleaseDelay {
		t.Errorf("unset delay = %s, want the %s default", got, defaultSwapReleaseDelay)
	}
	op.ops = config.SimOperatorsConfig{SwapRelease: 90 * time.Second}
	if got := op.swapReleaseDelay(); got != 90*time.Second {
		t.Errorf("configured delay = %s, want 90s — a window the scenario can actually look through", got)
	}
}

// TestSimOperator_PairReleaseDrivesTheNodeDoor is the mode itself: with
// pair_release on, a staged leg releases through ReleaseStagedOrders and the
// whole pair goes.
func TestSimOperator_PairReleaseDrivesTheNodeDoor(t *testing.T) {
	t.Parallel()
	eng, nodeID, evacID, supplyID := seedSwapPairAt(t,
		protocol.SwapModeTwoRobotPressIndex, protocol.StatusStaged, protocol.StatusStaged)

	op := &simOperator{
		e:   eng,
		ops: config.SimOperatorsConfig{PairRelease: true},
	}
	op.releaseAsPair(evacID)

	// BOTH legs moved. The per-leg path would have released one and left the
	// other for its own staged event, which is the difference under test.
	for _, id := range []int64{evacID, supplyID} {
		o, err := eng.db.GetOrder(id)
		testutil.MustNoErr(t, err, "read leg back")
		if o.Status == protocol.StatusStaged {
			t.Errorf("leg %d is still staged — the node door releases the PAIR", id)
		}
	}
	_ = nodeID
}

// TestSimOperator_PairReleaseSendsCaptureLinesideOnProduce pins the computed
// disposition.
//
// A blank disposition is what the per-leg path sends, and it is exactly what
// keeps the U1 side-cycle trigger dormant: the trigger fires on
// capture_lineside, so a sim that always sends "" can never observe it. A
// produce node's operator is declaring a full bin.
func TestSimOperator_PairReleaseSendsCaptureLinesideOnProduce(t *testing.T) {
	t.Parallel()
	// Real steps: isSupplyLeg refuses a leg it cannot classify,
	// so a stepless fixture would exercise the refusal instead of the path.
	eng, nodeID, evacID, _ := seedStagedPressIndexPair(t, "uuid-simpair")

	rec := &recordingLoaderStore{}
	eng.loaderStore = rec

	op := &simOperator{e: eng, ops: config.SimOperatorsConfig{PairRelease: true}}
	op.releaseAsPair(evacID)

	// The U1 lookup happening at all is the observable: it is reached only from
	// the capture_lineside branch on a produce claim.
	if len(rec.asked) == 0 {
		t.Errorf("the pair release sent no capture_lineside disposition — with a blank one the "+
			"U1 side-cycle trigger is unreachable, which is how it stayed unobservable on every "+
			"sim run so far (node %d)", nodeID)
	}
}

// TestSimOperator_PairReleaseReportsAHoldAsAHold: a release that holds (the
// supply waits on the evac's lift, G7) is the layer WORKING. A run that logs
// every hold as a rejection is a run nobody can tell a wedge from.
func TestSimOperator_PairReleaseReportsAHoldAsAHold(t *testing.T) {
	t.Parallel()
	eng, _, evacID, _ := seedSwapPairAt(t,
		protocol.SwapModeTwoRobotPressIndex, protocol.StatusQueued, protocol.StatusStaged)

	var lines []string
	eng.logFn = func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }

	op := &simOperator{e: eng, ops: config.SimOperatorsConfig{PairRelease: true}}
	op.releaseAsPair(evacID)

	found := false
	for _, l := range lines {
		if containsAll(l, "HELD") {
			found = true
		}
	}
	if !found {
		t.Errorf("a held release was not reported as HELD; log was %v", lines)
	}
}

// pressCountingOperator is a sim operator over the harness's engine with the
// given settings, and a count of the RELEASE presses it sends to a door
// (accepted, held or refused), read from its own log lines.
func pressCountingOperator(h *relHarness, ops config.SimOperatorsConfig) (*simOperator, func() int, func() []string) {
	var mu sync.Mutex
	presses := 0
	var lines []string
	count := func(f string, a ...any) {
		line := fmt.Sprintf(f, a...)
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
		if strings.Contains(line, "operator pair-release node") || strings.Contains(line, "operator auto-release order") {
			presses++
		}
	}
	h.eng.logFn, h.eng.debugFn = count, count
	ops.SwapRelease = time.Millisecond
	op := &simOperator{
		e: h.eng, ops: ops, clk: clock.Real(), ctx: context.Background(),
		pending: make(map[int64]bool), releasing: make(map[int64]bool), confirming: make(map[int64]bool),
	}
	return op, func() int { mu.Lock(); defer mu.Unlock(); return presses },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), lines...) }
}

// TestSimOperator_PressesOnlyALegTheScreenOffers: the operator's RELEASE on a
// two-robot pair Core holds staged at version 2 leaves both legs staged with
// their release sent, or held while Core is away, and the screen lights no
// RELEASE for either (isStationReleasable). The operator's next look at either
// leg presses nothing: a second press sends nothing.
func TestSimOperator_PressesOnlyALegTheScreenOffers(t *testing.T) {
	t.Parallel()
	for _, away := range []bool{false, true} {
		t.Run(fmt.Sprintf("Core away %v", away), func(t *testing.T) {
			t.Parallel()
			h := versionedPairAtItsWaits(t)
			if away {
				testutil.MustNoErr(t, coreDown(h), "Core away")
			}
			op, presses, lines := pressCountingOperator(h, config.SimOperatorsConfig{})

			op.release(h.leg("evac"), false)
			if presses() != 1 {
				t.Fatalf("control: the operator's first look pressed %d time(s), want the pair's one press; log %v", presses(), lines())
			}
			for _, leg := range []string{"evac", "supply"} {
				if o := h.order(leg); o.Status != protocol.StatusStaged || o.ReleaseSent == away || o.ReleaseWaits != away {
					t.Fatalf("fixture: after the press %s reads %s, release_sent %v, release_waits %v", leg, o.Status, o.ReleaseSent, o.ReleaseWaits)
				}
			}
			h.mark()
			op.release(h.leg("evac"), false)
			op.release(h.leg("supply"), false)
			if n := presses() - 1; n != 0 {
				t.Errorf("the operator pressed %d more time(s) for legs released already; the screen offers no "+
					"RELEASE there, want none (simOperator.release, WHAT THE SCREEN OFFERS); log %v", n, lines())
			}
			if rel := h.releasedSinceMark(); len(rel) != 0 {
				t.Errorf("released %v again; want nothing", rel)
			}
		})
	}
}

// TestSimOperator_PressesAPairOnlyOnSwapReady: a two-robot pair's one RELEASE
// shows on swap_ready (store.ComputeSwapReady: the staged-slot leg parked with
// its release not sent, or for press-index either leg), and the operator
// presses it only then. A two_robot pair whose supply parks first is pressed
// once its evac parks; a press-index pair with either leg parked.
func TestSimOperator_PressesAPairOnlyOnSwapReady(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode protocol.SwapMode
		// first is the presses at the operator's look with only the supply parked.
		first int
	}{
		{mode: protocol.SwapModeTwoRobot, first: 0},
		{mode: protocol.SwapModeTwoRobotPressIndex, first: 1},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			pairAt(pairSpec{mode: c.mode, role: protocol.ClaimRoleConsume},
				"evac", protocol.StatusInTransit, "supply", protocol.StatusStaged)(h)
			op, presses, lines := pressCountingOperator(h, config.SimOperatorsConfig{})
			op.release(h.leg("supply"), false)
			if got := presses(); got != c.first {
				t.Fatalf("%s with only the supply parked: the operator pressed the pair %d time(s), want %d; "+
					"the screen offers the pair's RELEASE on swap_ready alone (simOperator.releaseAsPair); log %v",
					c.mode, got, c.first, lines())
			}
			if c.first != 0 {
				return
			}
			statuses(h, "evac", protocol.StatusStaged)
			op.release(h.leg("evac"), false)
			if got := presses(); got != 1 {
				t.Errorf("control: with the evac parked too the operator pressed %d time(s), want the pair's one press; log %v",
					got, lines())
			}
		})
	}
}

// TestSimOperator_ReleaseOncePressesARolledBackReleaseOnce pins both settings
// of release_once. Core refuses a pressed release (invalid_state) and the Edge
// rolls it back, so the screen offers RELEASE again at the same wait. Off, the
// operator presses it again on each look; on, it presses once and says so. On
// the pair, the press covered both legs, so neither is pressed again; per leg,
// six looks with Core's refusal after each.
func TestSimOperator_ReleaseOncePressesARolledBackReleaseOnce(t *testing.T) {
	t.Parallel()
	for _, once := range []bool{false, true} {
		t.Run(fmt.Sprintf("pair/release_once=%v", once), func(t *testing.T) {
			t.Parallel()
			h := versionedPairAtItsWaits(t)
			op, presses, lines := pressCountingOperator(h, config.SimOperatorsConfig{ReleaseOnce: once})
			op.release(h.leg("evac"), false)
			if presses() != 1 {
				t.Fatalf("control: the first look pressed %d time(s), want 1; log %v", presses(), lines())
			}
			for _, leg := range []string{"evac", "supply"} {
				h.coreRefuses(leg, "invalid_state")
				if o := h.order(leg); o.Status != protocol.StatusStaged || o.ReleaseSent {
					t.Fatalf("fixture: after Core's refusal %s reads %s, release_sent %v; want staged, RELEASE offered again",
						leg, o.Status, o.ReleaseSent)
				}
			}
			op.release(h.leg("evac"), false)
			op.release(h.leg("supply"), false)
			want := 2
			if once {
				want = 1
			}
			if presses() != want {
				t.Errorf("release_once=%v: %d press(es) over the refused release and two more looks, want %d; log %v",
					once, presses(), want, lines())
			}
			told := 0
			for _, l := range lines() {
				if strings.Contains(l, "again at station wait 0 (release_once)") {
					told++
				}
			}
			if wantTold := map[bool]int{false: 0, true: 2}[once]; told != wantTold {
				t.Errorf("release_once=%v: %d line(s) saying a press was held back, want %d (one per leg)", once, told, wantTold)
			}
		})
		t.Run(fmt.Sprintf("leg/release_once=%v", once), func(t *testing.T) {
			t.Parallel()
			got := simPressesAt(t, protocol.WaitKindStation, config.SimOperatorsConfig{SwapRelease: time.Millisecond, ReleaseOnce: once})
			want := 6
			if once {
				want = 1
			}
			if got != want {
				t.Errorf("release_once=%v: %d press(es) over six looks with Core refusing each, want %d", once, got, want)
			}
		})
	}
}
