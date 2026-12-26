package engine

// release_matrix_test.go: the characterisation matrix, door × gate × order
// kind. One row per cell: a cell builds a plant-shaped fixture, drives one door,
// and compares the whole outcome (release_harness_test.go) against what the
// cell says. The doors:
//
//	1  operator pair click          ReleaseStagedOrders
//	2  operator per-order click     ReleaseOrderWithLineside
//	3  Material page                ReleaseNodeWithRemainingUOP (releaseNodeWithClaim)
//	4  (deleted)                    the changeover position evac: no door sent its fallback claim
//	5  changeover sweep             ReleaseChangeoverWait / ReleaseChangeoverWaitForNode
//	6  single-leg changeover node   ReleaseStagedOrders → releaseSingleLegChangeoverNode
//	7  drop-situation evac          the trunk's drop fast path
//	8  the intent worker            a held leg re-planned on a wake (staged, lift, sibling end, floor)
//	9  (deleted)                    the swap survivor: a leg's own intent replaces it
//	10 (deleted)                    the changeover supply at pickup: the lift is a wake (8)
//	11 sim auto-operator            release_matrix_sim_test.go (-tags sim)
//
// RELEASE_MATRIX_RECORD=1 prints every cell's observed outcome instead of
// asserting, so a new cell's `today` comes from the code. RELEASE_MATRIX_WANT=1
// asserts every cell's corrected outcome, ignoring the bug tags: where a bug is
// live, its cells and only its cells fail.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// relCell is one characterised cell.
type relCell struct {
	name  string
	build func(h *relHarness) // fixture, statuses, curtain — everything before the act
	act   func(h *relHarness) error
	// probe adds cell-specific fields to the outcome after the act (task state,
	// piles, envelope contents, the chip).
	probe func(h *relHarness) []string
	// gate names the gate-table row the cell exercises when its outcome does
	// not already say (TestEveryGateHasAMatrixRow reads the verdict class).
	gate  string
	bug   string // known defect id while the cell holds today's outcome
	today string // the outcome while the bug stands, when bug is set
	want  string // the correct outcome
}

func runRelCells(t *testing.T, cells []relCell) {
	t.Helper()
	record := os.Getenv("RELEASE_MATRIX_RECORD") != ""
	wantOnly := os.Getenv("RELEASE_MATRIX_WANT") != ""
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			h.mark()
			err := c.act(h)
			if c.probe != nil {
				h.extra = append(h.extra, c.probe(h)...)
			}
			got := h.outcome(err)
			if record {
				t.Logf("RECORD %s\n  %q", c.name, got)
				return
			}
			if wantOnly {
				// The RED evidence: every tagged cell must fail here, and no
				// untagged one may.
				if got != c.want {
					t.Errorf("RED (bug:%s)\n got  %q\n want %q", c.bug, got, c.want)
				}
				return
			}
			pinOutcome(t, c.bug, got, c.today, c.want)
		})
	}
}

// ── Dispositions the doors are driven with ───────────────────────────────

var (
	dispEmpty   = ReleaseDisposition{Mode: DispositionCaptureLineside, CalledBy: "operator"}
	dispNone    = ReleaseDisposition{CalledBy: "operator"}
	dispFull    = ReleaseDisposition{CalledBy: "operator", DeclareFull: true}
	dispPartial = func(n int) ReleaseDisposition {
		return ReleaseDisposition{Mode: DispositionSendPartialBack, PartialCount: &n, CalledBy: "operator"}
	}
	dispPull = func(q int) ReleaseDisposition {
		return ReleaseDisposition{Mode: DispositionCaptureLineside, LinesideCapture: map[string]int{fxPart: q}, CalledBy: "operator"}
	}
	// dispUnder is BIN EMPTY (UNDER COUNT): no count typed, the bin declared
	// empty below the count the seat held (handlers_api_orders.go
	// releaseDispositionForMode).
	dispUnder = ReleaseDisposition{Mode: DispositionReleaseUnderpack, CalledBy: "operator"}
)

// ── Small builders the cells share ───────────────────────────────────────

func statuses(h *relHarness, pairs ...any) {
	h.t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		h.setStatus(pairs[i].(string), pairs[i+1].(protocol.Status))
	}
}

func pairAt(s pairSpec, st ...any) func(h *relHarness) {
	return func(h *relHarness) {
		h.steadyPair(s)
		statuses(h, st...)
	}
}

func coAt(s coSpec, st ...any) func(h *relHarness) {
	return func(h *relHarness) {
		h.changeover(s)
		statuses(h, st...)
	}
}

// heldAtToolingDone is a part change held for the tooling as a plant reaches
// its TOOLING DONE: the tile's READY released the node's legs with a typed
// count, Core lifted the line's cart, and the leg waiter is parked at its
// Tooling done wait, station wait ordinal 1. One robot: the evac pointer's one
// leg did all of it (holdComplexInbound puts the Tooling done wait after its
// Ready). Two robots: the evac left with the cart and the supply waits. The
// READY's own outcome is not the cell's.
func heldAtToolingDone(s coSpec, waiter string) func(h *relHarness) {
	return func(h *relHarness) {
		if waiter == "evac" {
			coAt(s, "evac", protocol.StatusStaged)(h)
		} else {
			coAt(s, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
		}
		if err := tileClick(release.PurposeReady, dispPartial(30))(h); err != nil {
			h.t.Fatalf("held part change: the READY before TOOLING DONE: %v", err)
		}
		h.pickedUp("evac")
		h.coreStagesAt(waiter, 1)
		h.extra = nil
	}
}

// factsStoredBeforeReleases rewrites a leg's stored release facts as a row
// written before release.Facts.Releases holds them: the same facts, no
// per-release answers.
func factsStoredBeforeReleases(h *relHarness, leg string) {
	h.t.Helper()
	f, err := release.DecodeFacts(h.order(leg).ReleaseFacts)
	testutil.MustNoErr(h.t, err, "decode "+leg+"'s facts")
	f.Releases = nil
	raw, err := f.Encode()
	testutil.MustNoErr(h.t, err, "encode")
	_, err = h.db.DB.Exec(`UPDATE orders SET release_facts=? WHERE id=?`, raw, h.leg(leg))
	testutil.MustNoErr(h.t, err, "store "+leg+"'s facts as before Releases")
}

func withCurtain(reading bool, b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		h.armCurtain(reading)
	}
}

func pairClick(d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.nodeID, d) }
}

func orderClick(leg string, d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error { return h.eng.ReleaseOrderWithLineside(h.leg(leg), d) }
}

func sweepClick(d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error {
		res, err := h.eng.ReleaseChangeoverWait(h.processID, d)
		h.extra = append(h.extra, fmt.Sprintf("sweep released=%d pending=%d deferred=%d flip=%v", res.Released, res.Pending, res.Deferred, res.NeedsFlip))
		return err
	}
}

func nodeCOClick(d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error {
		res, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, d)
		h.extra = append(h.extra, fmt.Sprintf("node released=%d pending=%d deferred=%d flip=%v", res.Released, res.Pending, res.Deferred, res.NeedsFlip))
		return err
	}
}

// tileClick is the station tile's changeover RELEASE: its button posts the
// node and the purpose of the wait a leg there is parked at
// (operator-modal.js changeoverReleaseAction), which the handler hands to
// ReleaseChangeoverWaitFor. The cell names the purpose; a purpose no leg
// stands at or heads to covers nothing (release.PlanAct's scope), and the
// outcome's counts show it.
func tileClick(purpose release.Purpose, d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error {
		res, err := h.eng.ReleaseChangeoverWaitFor(h.processID, h.nodeID, purpose, d)
		h.extra = append(h.extra, fmt.Sprintf("tile %s released=%d pending=%d deferred=%d flip=%v", purpose, res.Released, res.Pending, res.Deferred, res.NeedsFlip))
		return err
	}
}

// deferred reports whether a leg holds a release intent not yet sent: the
// act remembered it for its robot (S5; the in-memory deferral before).
func deferred(h *relHarness, leg string) bool {
	in, err := release.DecodeIntent(h.order(leg).ReleaseIntent)
	return err == nil && in != nil && !in.Sent()
}

// chipOf is what the position's panel says of a leg's release: its release_held
// sentence, cut at its first colon.
func chipOf(h *relHarness, leg string) string {
	h.t.Helper()
	c := h.order(leg).ReleaseHeld
	if c == "" {
		return "-"
	}
	if i := strings.Index(c, ":"); i > 0 {
		return c[:i]
	}
	return c
}

// uopOf is the node's cached count.
func uopOf(h *relHarness) string {
	return fmt.Sprintf("uop=%d", remainingUOP(h.t, h.db, h.nodeID))
}

// envOf renders the manifest half of each release envelope since mark().
func envOf(h *relHarness) []string {
	var out []string
	envs := h.releaseEnvelopes()
	for _, l := range h.legs {
		for _, e := range envs[l.name] {
			uop := "nil"
			if e.RemainingUOP != nil {
				uop = fmt.Sprint(*e.RemainingUOP)
			}
			kind := "-"
			if e.Disposition != nil {
				kind = string(e.Disposition.Kind)
				if e.Disposition.Count != 0 {
					kind += fmt.Sprintf("/%d", e.Disposition.Count)
				}
			}
			out = append(out, fmt.Sprintf("env:%s uop=%s kind=%s", l.name, uop, kind))
		}
	}
	return out
}

func probes(ps ...func(h *relHarness) []string) func(h *relHarness) []string {
	return func(h *relHarness) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p(h)...)
		}
		return out
	}
}

func pUOP(h *relHarness) []string { return []string{uopOf(h)} }
func pEnv(h *relHarness) []string { return envOf(h) }
func pDeferred(h *relHarness) []string {
	var out []string
	for _, l := range h.legs {
		if deferred(h, l.name) {
			out = append(out, "deferred="+l.name)
		}
	}
	return out
}
func pChip(leg string) func(h *relHarness) []string {
	return func(h *relHarness) []string { return []string{"chip:" + leg + "=" + chipOf(h, leg)} }
}

// pSeat is the carrier bound at the front node's seat after a release
// (store.DB.ReleaseCount writes the count alone).
func pSeat(h *relHarness) []string {
	h.t.Helper()
	var bound *int64
	err := h.db.DB.QueryRow(`SELECT active_bin_id FROM process_node_runtime_states WHERE process_node_id=?`,
		h.nodeID).Scan(&bound)
	testutil.MustNoErr(h.t, err, "read seat")
	if bound == nil {
		return []string{"seat bound=-"}
	}
	return []string{fmt.Sprintf("seat bound=%d", *bound)}
}

// pNotes is each leg's count of history sentences for a count its release did
// not apply (orders.Manager.NoteRelease), by leg name; none reads "notes=-".
func pNotes(h *relHarness) []string {
	h.t.Helper()
	var out []string
	for _, l := range h.legs {
		var n int
		err := h.db.DB.QueryRow(`SELECT COUNT(*) FROM order_history WHERE order_id=? AND detail LIKE 'count not applied:%'`,
			l.id).Scan(&n)
		testutil.MustNoErr(h.t, err, "read history")
		if n > 0 {
			out = append(out, fmt.Sprintf("%s=%d", l.name, n))
		}
	}
	if len(out) == 0 {
		return []string{"notes=-"}
	}
	return []string{"notes:" + strings.Join(out, ",")}
}

// ── Gates before side effects ────────────────────────────────────────────

// TestReleasePathsGateBeforeSideEffects holds every door to the rule the
// release code states at its gates: a refusal is reachable without having
// changed anything. For every characterised cell whose correct outcome is a
// refusal, that outcome must show no release envelope and no paperwork; a hold
// sends no envelope, and may carry the press's own paperwork (the held press:
// the count splits at the operator's RELEASE whether the robot goes now or
// later). The matrix then proves each cell reaches its outcome.
func TestReleasePathsGateBeforeSideEffects(t *testing.T) {
	t.Parallel()
	cells := append(releaseMatrixCells(), releasePinCells()...)
	refusals := 0
	for _, c := range cells {
		verdict, _, _ := strings.Cut(c.want, " | ")
		switch {
		case strings.HasPrefix(verdict, "refuse:"):
			refusals++
			if !strings.Contains(c.want, "| rel=- |") || !strings.Contains(c.want, "| ingest=0 capred=0") {
				t.Errorf("%s: a %s must leave no trace, but its outcome is %q", c.name, verdict, c.want)
			}
		case strings.HasPrefix(verdict, "hold:"):
			if !strings.Contains(c.want, "| rel=- |") || strings.Contains(c.want, "capred=-") {
				t.Errorf("%s: a %s sends no envelope and captures nothing, but its outcome is %q", c.name, verdict, c.want)
			}
		}
	}
	if refusals == 0 {
		t.Fatal("no refusal cells found — the matrix lost its refusal rows")
	}
}

// TestEveryGateHasAMatrixRow: every row of the gate table (release.Gates) is
// exercised by at least one characterised cell — by the verdict class its
// outcome prints, or by the gate the cell names. Adding a gate without a cell
// fails here.
func TestEveryGateHasAMatrixRow(t *testing.T) {
	t.Parallel()
	byClass := map[string]string{}
	for _, g := range release.Gates {
		for _, v := range g.Verdicts {
			byClass[v] = g.ID
		}
	}
	covered := map[string][]string{}
	for _, c := range append(releaseMatrixCells(), releasePinCells()...) {
		for _, outcome := range []string{c.want, c.today} {
			verdict := strings.SplitN(outcome, " | ", 2)[0]
			if id, ok := byClass[verdict]; ok {
				covered[id] = append(covered[id], c.name)
			}
			if strings.Contains(outcome, "deferred=") && !strings.Contains(outcome, "deferred=0") {
				covered[byClass["deferred"]] = append(covered[byClass["deferred"]], c.name)
			}
		}
		if c.gate != "" {
			covered[c.gate] = append(covered[c.gate], c.name)
		}
	}
	for _, g := range release.Gates {
		if len(covered[g.ID]) == 0 {
			t.Errorf("gate %s (%s) has no matrix cell: add the cells that exercise it", g.ID, g.Name)
		}
	}
}

// ── The matrix ───────────────────────────────────────────────────────────

func TestReleaseMatrix(t *testing.T) {
	t.Parallel()
	runRelCells(t, releaseMatrixCells())
}

func releaseMatrixCells() []relCell {
	twoRobot := pairSpec{mode: protocol.SwapModeTwoRobot}
	twoRobotConsume := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	pi2 := pairSpec{mode: protocol.SwapModeTwoRobotPressIndex}
	pi2f := pairSpec{mode: protocol.SwapModeTwoRobotPressIndex, flipped: true}
	pi2Consume := pairSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume}
	coConsume := coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	coConsumeDrop := coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume, drop: true}
	coOne := coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume}
	coIndex := coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume}
	coPosition := coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, perPosition: true}
	coDirect := coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume, direct: true}
	coTool := coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, tooling: true}
	coCarry := coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, carryover: true}
	coMarked := coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, marked: true}
	coHeldOne := coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume, heldPart: true}
	coHeldTwo := coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume, heldPart: true}
	S, Q, D, T := protocol.StatusStaged, protocol.StatusQueued, protocol.StatusDispatched, protocol.StatusInTransit
	// coToolLifted is the tool change as a plant reaches its release: the
	// leg lifts the line's cart at START (planClearingAction), so the lift
	// is delivered in transit, and then the leg stands at its one wait.
	coToolLifted := func(h *relHarness) {
		coAt(coTool, "supply", T)(h)
		h.pickedUp("supply")
		statuses(h, "supply", S)
	}

	return []relCell{
		// ── Door 1: the operator's pair click ─────────────────────────────
		{name: "d1/two_robot/both staged",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0", build: pairAt(twoRobot, "evac", S, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP, pDeferred)},
		{name: "d1/two_robot/supply still dispatched",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | uop=0 | deferred=supply", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: pairClick(dispEmpty), probe: probes(pUOP, pDeferred)},
		{name: "d1/pi2 unflipped/both staged",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0", build: pairAt(pi2, "evac", S, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2 unflipped/R2 staged R1 queued",
			want: "hold:wait | evac=queued supply=staged | rel=- | ingest=1 capred=0 | uop=0", build: pairAt(pi2, "evac", Q, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2 unflipped/R2 staged R1 in_transit",
			want: "hold:lift | evac=in_transit supply=staged | rel=- | ingest=1 capred=0 | uop=0", build: pairAt(pi2, "evac", T, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2 unflipped/R1 staged R2 in_transit",
			want: "hold:lift | evac=staged supply=in_transit | rel=- | ingest=1 capred=0 | uop=0", build: pairAt(pi2, "evac", S, "supply", T),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2 flipped/R2 staged R1 in_transit",
			want: "ok | evac=in_transit supply=staged | rel=evac | ingest=1 capred=0 | uop=0", build: pairAt(pi2f, "evac", T, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2 flipped/R1 staged R2 queued",
			want: "ok | evac=in_transit supply=queued | rel=evac | ingest=1 capred=0 | uop=0 | deferred=supply", build: pairAt(pi2f, "evac", S, "supply", Q),
			act: pairClick(dispEmpty), probe: probes(pUOP, pDeferred)},
		{name: "d1/two_robot/curtain live",
			want: "hold:curtain | evac=staged supply=staged | rel=- | ingest=1 capred=0 | uop=0", build: withCurtain(curtainLive, pairAt(twoRobot, "evac", S, "supply", S)),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		// G3: Core's point for the act cannot be read — both legs hold, waiting
		// for Core; the press still splits the count.
		{name: "d1/two_robot/Core unreachable",
			want: "hold:core | evac=staged supply=staged | rel=- | ingest=1 capred=0 | uop=0",
			build: func(h *relHarness) {
				pairAt(twoRobot, "evac", S, "supply", S)(h)
				h.core.mu.Lock()
				h.core.pointsDown = true
				h.core.mu.Unlock()
			},
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/two_robot/curtain safe",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0", build: withCurtain(curtainSafe, pairAt(twoRobot, "evac", S, "supply", S)),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/two_robot/first cycle curtain live",
			want: "hold:curtain | evac=staged supply=staged | rel=- | ingest=1 capred=0 | uop=0",
			build: withCurtain(curtainLive, func(h *relHarness) {
				pairAt(twoRobot, "evac", S, "supply", S)(h)
				testutil.MustNoErr(h.t, seatClaimCount(h.db, h.nodeID, nil, fxCount), "unstamp")
			}),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2/curtain goes live after the top reads",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0",
			build: func(h *relHarness) {
				withCurtain(curtainSafe, pairAt(pi2, "evac", S, "supply", S))(h)
				h.wl.seq = []any{curtainSafe, curtainSafe, curtainLive}
			},
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/pi2/curtain goes live between the legs",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0",
			build: func(h *relHarness) {
				withCurtain(curtainSafe, pairAt(pi2, "evac", S, "supply", S))(h)
				h.wl.seq = []any{curtainSafe, curtainSafe, curtainSafe, curtainLive}
			},
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/co pi swap/curtain live",
			want: "hold:curtain | evac=staged supply=staged | rel=- | ingest=1 capred=0 | uop=0", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex}, "evac", S, "supply", S)),
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		{name: "d1/co two_robot/both staged",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | uop=0", build: coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP)},

		// ── Door 2: the operator's per-order click ───────────────────────
		{name: "d2/two_robot/evac staged",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | uop=0 | env:evac uop=nil kind=-", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP, pEnv)},
		{name: "d2/two_robot/supply alone, evac not staged",
			want: "hold:lift | evac=dispatched supply=staged | rel=- | ingest=0 capred=0 | uop=42", build: pairAt(twoRobot, "evac", D, "supply", S),
			act: orderClick("supply", dispNone), probe: probes(pUOP, pEnv)},
		{name: "d2/two_robot/queued leg",
			want: "refuse:not-releasable | evac=queued supply=queued | rel=- | ingest=0 capred=0 | uop=42", build: pairAt(twoRobot, "evac", Q, "supply", Q),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP)},
		{name: "d2/two_robot/curtain live",
			want: "hold:curtain | evac=staged supply=dispatched | rel=- | ingest=1 capred=0 | uop=0", build: withCurtain(curtainLive, pairAt(twoRobot, "evac", S, "supply", D)),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP)},
		{name: "d2/two_robot/first cycle curtain live",
			want: "hold:curtain | evac=staged supply=dispatched | rel=- | ingest=1 capred=0 | uop=0",
			build: withCurtain(curtainLive, func(h *relHarness) {
				pairAt(twoRobot, "evac", S, "supply", D)(h)
				testutil.MustNoErr(h.t, seatClaimCount(h.db, h.nodeID, nil, fxCount), "unstamp")
			}),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP)},
		// The claim a release resets against is the one its offer is decided
		// against (service.OfferClaim): at a Switch to a style that does not
		// claim the node, the pointer's; at a fanned-out press position, the
		// parent's; at a Core loader's window, the loader's.
		{name: "d2/switch to a style not claiming the node",
			want: "ok | swap=in_transit | rel=swap | ingest=0 capred=0 | uop=5 | env:swap uop=5 kind=release_partial/5 | notes=-", build: switchedOff(consumeSwap),
			act: orderClick("swap", dispPartial(5)), probe: probes(pUOP, pEnv, pNotes)},
		{name: "d2/a fanned-out press position",
			want: "ok | supply=submitted position=in_transit | rel=position | ingest=0 capred=0 | uop=5 | env:position uop=5 kind=release_partial/5 | notes=-",
			build: func(h *relHarness) {
				coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, perPosition: true})(h)
				atPressPosition(h, fxPressB)
			},
			act: orderClick("position", dispPartial(5)), probe: probes(pUOP, pEnv, pNotes)},
		{name: "d2/a Core loader's window",
			want: "ok | call=in_transit | rel=call | ingest=0 capred=0 | uop=0 | env:call uop=nil kind=- | notes=-", build: atLoaderWindow,
			act: orderClick("call", dispPartial(5)), probe: probes(pUOP, pEnv, pNotes)},
		{name: "d2/co two_robot/evac, curtain live",
			want: "hold:curtain | evac=staged supply=dispatched | rel=- | ingest=1 capred=0 | uop=0", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", D)),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP)},
		{name: "d2/co drop/evac, curtain live",
			want: "hold:curtain | evac=staged | rel=- | ingest=1 capred=0 | uop=0", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobot, drop: true}, "evac", S)),
			act: orderClick("evac", dispEmpty), probe: probes(pUOP, pEnv)},
		{name: "d2/co drop/evac",
			want: "ok | evac=in_transit | rel=evac | ingest=1 capred=0 | uop=0 | env:evac uop=nil kind=- | notes:evac=1", build: coAt(coSpec{mode: protocol.SwapModeTwoRobot, drop: true}, "evac", S),
			act: orderClick("evac", dispPartial(7)), probe: probes(pUOP, pEnv, pNotes)},
		{name: "d2/two_robot consume/send partial 0",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=0 capred=0 | uop=0 | env:evac uop=0 kind=release_empty", build: pairAt(twoRobotConsume, "evac", S, "supply", D),
			act: orderClick("evac", dispPartial(0)), probe: probes(pUOP, pEnv)},
		{name: "d2/two_robot consume/send partial 5",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=0 capred=0 | uop=5 | env:evac uop=5 kind=release_partial/5", build: pairAt(twoRobotConsume, "evac", S, "supply", D),
			act: orderClick("evac", dispPartial(5)), probe: probes(pUOP, pEnv)},
		{name: "d1/two_robot consume/send partial 0",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | uop=0 | env:evac uop=0 kind=release_empty | env:supply uop=nil kind=-", build: pairAt(twoRobotConsume, "evac", S, "supply", S),
			act: pairClick(dispPartial(0)), probe: probes(pUOP, pEnv)},

		// ── G4: configuration that cannot be read or does not resolve ─────
		// The supply leg's steps gone: the leg cannot be classified, and
		// guessing "evac" wipes a supply bin's manifest (ALN_002).
		{name: "d2/two_robot/supply leg cannot be classified",
			want: "refuse:unclassifiable | evac=dispatched supply=staged | rel=- | ingest=0 capred=0 | uop=42",
			build: func(h *relHarness) {
				pairAt(twoRobot, "evac", D, "supply", S)(h)
				_, err := h.db.Exec(`UPDATE orders SET steps_json = '', release_facts = NULL WHERE id = ?`, h.leg("supply"))
				testutil.MustNoErr(h.t, err, "clear supply steps")
			},
			act: orderClick("supply", dispNone), probe: probes(pUOP)},
		// The node's claim no longer resolves (no active style).
		{name: "d1/two_robot/no active claim",
			want: "refuse:no-claim | evac=staged supply=staged | rel=- | ingest=0 capred=0 | uop=42",
			build: func(h *relHarness) {
				pairAt(twoRobot, "evac", S, "supply", S)(h)
				testutil.MustNoErr(h.t, h.db.SetActiveStyle(h.processID, nil), "clear active style")
			},
			act: pairClick(dispEmpty), probe: probes(pUOP)},
		// No leg to release: the runtime slots, the staged legs and the task
		// name nothing.
		{name: "d1/two_robot/no tracked legs",
			want:  "refuse:no-pair |  | rel=- | ingest=0 capred=0 | uop=42",
			build: func(h *relHarness) { h.seedNode(twoRobot) },
			act:   pairClick(dispEmpty), probe: probes(pUOP)},

		// ── Door 5: the changeover sweep and per-node click ──────────────
		{name: "d5/co two_robot/both staged",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | sweep released=2 pending=0 deferred=0 flip=[] | uop=0", build: coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S),
			act: sweepClick(dispNone), probe: probes(pUOP)},
		{name: "d5/co two_robot/curtain live",
			want: "ok | evac=staged supply=staged | rel=- | ingest=1 capred=0 | sweep released=0 pending=0 deferred=2 flip=[] | uop=0", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S)),
			act: sweepClick(dispNone), probe: probes(pUOP)},
		{name: "d5/co pi tool change/leg staged at tooling done",
			want: "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | sweep released=1 pending=1 deferred=0 flip=[] | uop=0", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, tooling: true}, "supply", S),
			act: sweepClick(dispNone), probe: probes(pUOP)},
		{name: "d5/co pi tool change/node click",
			want: "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | uop=0", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, tooling: true}, "supply", S),
			act: nodeCOClick(dispNone), probe: probes(pUOP)},

		// ── Door 6: the station button on a single-leg changeover node ────
		{name: "d6/co pi marked/single leg",
			want: "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | uop=0", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, marked: true}, "supply", S),
			act: pairClick(dispNone), probe: probes(pUOP)},
		{name: "d6/co carryover/round trip at its hold",
			want: "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | uop=42", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, carryover: true}, "supply", S),
			act: pairClick(dispNone), probe: probes(pUOP)},
		{name: "d6/co carryover/round trip at its hold, curtain live",
			want: "hold:curtain | supply=staged | rel=- | ingest=0 capred=0 | uop=42", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, carryover: true}, "supply", S)),
			act: pairClick(dispNone), probe: probes(pUOP)},
		// The per-position fan-out: one order per position, and no station wait
		// anywhere in it — the robot lifts the press's bin at dispatch. Nothing
		// is left for a release door to gate (the S7 population).
		{name: "d6/co per-position/no wait to release",
			want: "ok | supply=dispatched | rel=- | ingest=0 capred=0 | uop=42", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, perPosition: true}, "supply", protocol.StatusDispatched),
			act: pairClick(dispNone), probe: probes(pUOP)},
		{name: "d6/co pi marked/single leg, curtain live",
			want: "hold:curtain | supply=staged | rel=- | ingest=0 capred=0 | uop=0", build: withCurtain(curtainLive, coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, marked: true}, "supply", S)),
			act: pairClick(dispNone), probe: probes(pUOP)},

		// ── G9: this release pulls no parts ───────────────────────────────
		// G9 asks whether an active changeover's task names the leg, under
		// either pointer, at every door, whatever the release lifts; a leg the
		// press sends no disposition of its own is asked with the press's pull,
		// so a tool change's tile, sweep and node click refuse as its d2 does.
		{name: "g9/d1 co two_robot pair, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged supply=staged | rel=- | ingest=0 capred=0 | uop=42", build: coAt(coConsume, "evac", S, "supply", S),
			act: pairClick(dispPull(5)), probe: probes(pUOP)},
		{name: "g9/d2 co two_robot evac, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged supply=dispatched | rel=- | ingest=0 capred=0 | uop=42", build: coAt(coConsume, "evac", S, "supply", D),
			act: orderClick("evac", dispPull(5)), probe: probes(pUOP)},
		{name: "g9/d2 co drop evac, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | uop=42", build: coAt(coConsumeDrop, "evac", S),
			act: orderClick("evac", dispPull(5)), probe: probes(pUOP)},
		{name: "g9/d5 co two_robot node click, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42", build: coAt(coConsume, "evac", S, "supply", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP)},
		{name: "g9/d5 co two_robot node click, RELEASE PARTIAL",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | node released=2 pending=0 deferred=0 flip=[] | uop=30", build: coAt(coConsume, "evac", S, "supply", S),
			act: nodeCOClick(dispPartial(30)), probe: probes(pUOP)},
		{name: "g9/d5 co drop node click, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coConsumeDrop, "evac", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co one_robot evac, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coOne, "evac", S),
			act: orderClick("evac", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co one_robot node click, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coOne, "evac", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co index supply, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coIndex, "supply", S),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co index node click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coIndex, "supply", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co sequential supply, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: seqCO(protocol.ClaimRoleConsume),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co sequential node click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: seqCO(protocol.ClaimRoleConsume),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co press position supply, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coPosition, "supply", S),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co press position node click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coPosition, "supply", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co direct trip supply, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coDirect, "supply", S),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co direct trip node click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coDirect, "supply", S),
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co tool change supply, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0", build: coToolLifted,
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co tool change node click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | uop=0 | pile=0", build: coToolLifted,
			act: nodeCOClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d6 co tool change pair click, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0", build: coToolLifted,
			act: pairClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co tool change sweep, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | sweep released=0 pending=0 deferred=0 flip=[] | uop=0 | pile=0", build: coToolLifted,
			act: sweepClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co tool change carry-over, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coCarry, "supply", S),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 co tool change marked press, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0", build: coAt(coMarked, "supply", S),
			act: orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d8 co tool change held under the curtain, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0 | chip:supply=-", build: withCurtain(curtainLive, coToolLifted),
			act: func(h *relHarness) error {
				err := orderClick("supply", dispPull(5))(h)
				h.wl.set(curtainSafe)
				h.eng.fireIntents(h.nodeID, "floor")
				return err
			},
			probe: probes(pUOP, pPile, pEnv, pDeferred, pChip("supply"))},
		// The tile: the station's changeover RELEASE, the node's act with its
		// button's purpose.
		{name: "g9/d5 co two_robot tile, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged supply=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coConsume, "evac", S, "supply", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co drop tile, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coConsumeDrop, "evac", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co one_robot tile, PULL PARTS",
			want: "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coOne, "evac", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co index tile, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coIndex, "supply", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co sequential tile, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: seqCO(protocol.ClaimRoleConsume),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co press position tile, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coPosition, "supply", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co direct trip tile, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile ready released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0", build: coAt(coDirect, "supply", S),
			act: tileClick(release.PurposeReady, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d5 co tool change tile, PULL PARTS",
			want: "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile tooling_done released=0 pending=0 deferred=0 flip=[] | uop=0 | pile=0", build: coToolLifted,
			act: tileClick(release.PurposeToolingDone, dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		// ── TOOLING DONE, the held part change, and the pair click ────────
		// What each release ships and refuses, with a count, BIN EMPTY (UNDER
		// COUNT) and a pull, and the seat as it left it (pSeat). The
		// carry-over's one wait is its Tooling done, at the out-staging spot
		// the line's own cart went to.
		{name: "co carry-over tile TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=42 | pile=0 | env:supply uop=nil kind=- | seat bound=9001 | notes:supply=1",
			build: coAt(coCarry, "supply", S),
			act:   tileClick(release.PurposeToolingDone, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co carry-over tile TOOLING DONE, BIN EMPTY (UNDER COUNT)",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=42 | pile=0 | env:supply uop=nil kind=- | seat bound=9001 | notes:supply=1",
			build: coAt(coCarry, "supply", S),
			act:   tileClick(release.PurposeToolingDone, dispUnder), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co carry-over tile TOOLING DONE, no count",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=42 | pile=0 | env:supply uop=nil kind=- | seat bound=9001 | notes=-",
			build: coAt(coCarry, "supply", S),
			act:   tileClick(release.PurposeToolingDone, dispNone), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d5 co carry-over tile TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | tile tooling_done released=0 pending=0 deferred=0 flip=[] | uop=42 | pile=0 | seat bound=9001 | notes=-",
			build: coAt(coCarry, "supply", S),
			act:   tileClick(release.PurposeToolingDone, dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "d6 co carry-over pair click, RELEASE PARTIAL",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | uop=42 | pile=0 | env:supply uop=nil kind=- | seat bound=9001 | notes:supply=1",
			build: coAt(coCarry, "supply", S),
			act:   pairClick(dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d6 co carry-over pair click, PULL PARTS",
			want:  "refuse:pulls-no-parts | supply=staged | rel=- | ingest=0 capred=0 | uop=42 | pile=0 | seat bound=9001 | notes=-",
			build: coAt(coCarry, "supply", S),
			act:   pairClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		// A part change held for the tooling, one robot: one leg, READY at
		// the line (it lifts the line's cart) and then Tooling done at the
		// in-staging spot before it sets the new bin down.
		{name: "co held one_robot tile READY, RELEASE PARTIAL",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile ready released=1 pending=0 deferred=0 flip=[] | uop=30 | pile=0 | env:evac uop=30 kind=release_partial/30 | seat bound=9001 | notes=-",
			build: coAt(coHeldOne, "evac", S),
			act:   tileClick(release.PurposeReady, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co held one_robot tile TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | env:evac uop=nil kind=- | seat bound=- | notes:evac=1",
			build: heldAtToolingDone(coHeldOne, "evac"),
			act:   tileClick(release.PurposeToolingDone, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		// An order created before Facts.Releases, in flight across the
		// upgrade: its stored facts carry no per-release answer.
		{name: "co held one_robot tile TOOLING DONE, RELEASE PARTIAL, facts stored before Releases",
			want: "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | env:evac uop=nil kind=- | seat bound=- | notes:evac=1",
			build: func(h *relHarness) {
				heldAtToolingDone(coHeldOne, "evac")(h)
				factsStoredBeforeReleases(h, "evac")
			},
			act: tileClick(release.PurposeToolingDone, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co held one_robot tile TOOLING DONE, no count",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | env:evac uop=nil kind=- | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldOne, "evac"),
			act:   tileClick(release.PurposeToolingDone, dispNone), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d5 co held one_robot tile TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | tile tooling_done released=0 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldOne, "evac"),
			act:   tileClick(release.PurposeToolingDone, dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co held one_robot order TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | uop=0 | pile=0 | env:evac uop=nil kind=- | seat bound=- | notes:evac=1",
			build: heldAtToolingDone(coHeldOne, "evac"),
			act:   orderClick("evac", dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d2 co held one_robot order TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0 | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldOne, "evac"),
			act:   orderClick("evac", dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		// Two robots: the evac lifts the line's cart at READY; the supply
		// waits at READY and again at Tooling done, and lifts nothing at the
		// line.
		{name: "co held two_robot tile READY, RELEASE PARTIAL",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | tile ready released=2 pending=0 deferred=0 flip=[] | uop=30 | pile=0 | env:evac uop=30 kind=release_partial/30 | env:supply uop=nil kind=- | seat bound=9001 | notes=-",
			build: coAt(coHeldTwo, "evac", S, "supply", S),
			act:   tileClick(release.PurposeReady, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co held two_robot tile TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | evac=in_transit supply=in_transit | rel=supply | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | env:supply uop=nil kind=- | seat bound=- | notes:supply=1",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   tileClick(release.PurposeToolingDone, dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d5 co held two_robot tile TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=in_transit supply=staged | rel=- | ingest=0 capred=0 | tile tooling_done released=0 pending=0 deferred=0 flip=[] | uop=0 | pile=0 | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   tileClick(release.PurposeToolingDone, dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "co held two_robot order TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | evac=in_transit supply=in_transit | rel=supply | ingest=0 capred=0 | uop=0 | pile=0 | env:supply uop=nil kind=- | seat bound=- | notes:supply=1",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   orderClick("supply", dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d2 co held two_robot order TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=in_transit supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0 | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "d1 co held two_robot pair click at TOOLING DONE, RELEASE PARTIAL",
			want:  "ok | evac=in_transit supply=in_transit | rel=supply | ingest=0 capred=0 | uop=0 | pile=0 | env:supply uop=nil kind=- | seat bound=- | notes:supply=1",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   pairClick(dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		{name: "g9/d1 co held two_robot pair click at TOOLING DONE, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=in_transit supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0 | seat bound=- | notes=-",
			build: heldAtToolingDone(coHeldTwo, "supply"),
			act:   pairClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		// The pair click at an ordinary changeover node, with a typed count.
		{name: "d1 co two_robot pair click, RELEASE PARTIAL",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | uop=30 | pile=0 | env:evac uop=30 kind=release_partial/30 | env:supply uop=nil kind=- | seat bound=9001 | notes=-",
			build: coAt(coConsume, "evac", S, "supply", S),
			act:   pairClick(dispPartial(30)), probe: probes(pUOP, pPile, pEnv, pSeat, pNotes)},
		// A changeover leg that brings the new cart and lifts none is refused
		// all the same.
		{name: "g9/d2 co two_robot supply, PULL PARTS",
			want:  "refuse:pulls-no-parts | evac=in_transit supply=staged | rel=- | ingest=0 capred=0 | uop=0 | pile=0",
			build: func(h *relHarness) { coAt(coConsume, "evac", T, "supply", S)(h); h.pickedUp("evac") },
			act:   orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		// The steady state is unchanged: a pull on an ordinary swap goes, on
		// every swap type. The pull takes its 5 off the seat's cart in the
		// station log's capture row, though the order names no bin.
		{name: "g9/d2 two_robot evac, PULL PARTS (steady state)",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=0 capred=-5 | uop=0", build: pairAt(twoRobotConsume, "evac", S, "supply", D),
			act: orderClick("evac", dispPull(5)), probe: probes(pUOP)},
		{name: "g9/d1 two_robot pair, PULL PARTS (steady state)",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=-5 | uop=0 | pile=5 | env:evac uop=0 kind=pull_parts | env:supply uop=nil kind=-", build: pairAt(twoRobotConsume, "evac", S, "supply", S),
			act: pairClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 two_robot supply, PULL PARTS (steady state)",
			want:  "ok | evac=in_transit supply=in_transit | rel=supply | ingest=0 capred=0 | uop=0 | pile=0 | env:supply uop=nil kind=pull_parts",
			build: func(h *relHarness) { pairAt(twoRobotConsume, "evac", T, "supply", S)(h); h.pickedUp("evac") },
			act:   orderClick("supply", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 one_robot swap, PULL PARTS (steady state)",
			want:  "ok | swap=in_transit | rel=swap | ingest=0 capred=-5 | uop=0 | pile=5 | env:swap uop=0 kind=pull_parts",
			build: func(h *relHarness) { h.singleRobot(protocol.ClaimRoleConsume); statuses(h, "swap", S) },
			act:   orderClick("swap", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d1 index pair, PULL PARTS (steady state)",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=-5 | uop=0 | pile=5 | env:evac uop=0 kind=pull_parts | env:supply uop=nil kind=-", build: pairAt(pi2Consume, "evac", S, "supply", S),
			act: pairClick(dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
		{name: "g9/d2 sequential removal, PULL PARTS (steady state)",
			want:  "ok | removal=in_transit | rel=removal | ingest=0 capred=-5 | uop=0 | pile=5 | env:removal uop=0 kind=pull_parts",
			build: func(h *relHarness) { h.sequentialAB(protocol.ClaimRoleConsume, true); statuses(h, "removal", S) },
			act:   orderClick("removal", dispPull(5)), probe: probes(pUOP, pPile, pEnv)},
	}
}

// ── Strict-pack characterisation: U1 ─────────────────────────────────────
//
// U1 is the unloader side-cycle a produce release fires: release.PlanLeg sets
// LegPlan.U1 when the leg's arm is ArmProduce (the release's to-claim is
// produce; in a changeover, the incoming style's), the leg is not a supply leg,
// and its disposition is capture_lineside; applyLeg then calls
// MaybeCreateUnloaderFullIn(order.PayloadCode). Doors 1, 2, 5, 6 and the intent
// worker plan legs through PlanLeg; door 3 plans none; door 7 is ArmDrop.
// A station's HMI posts a bare body on a produce node, so its RELEASE never
// sets U1 (the d1 bare-body cell).

const charSPUnloaderNode = "SYN-UNL"

// charSPArmUnloader configures a consume unloader serving fxPart with an AMR
// inbound source, gives its window a process node on this Edge, and holds a
// bins table that shows the window free, so a U1 that fires creates its order.
func charSPArmUnloader(h *relHarness) { charSPArmUnloaderFor(h, fxPart) }

// charSPArmUnloaderFor is charSPArmUnloader for an unloader serving part.
func charSPArmUnloaderFor(h *relHarness, part string) {
	h.t.Helper()
	h.loaderAsks = answerLoaderAsks(h.t, h.eng)
	seedCoreLoader(h.t, h.eng, protocol.LoaderInfo{
		Name: charSPUnloaderNode, LoaderKey: "loader:" + charSPUnloaderNode, Role: "consume", Layout: "shared_window",
		Replenishment: "operator", InboundSource: "SYN-FG-SUPER", OutboundDest: "SYN-EMPTY-OUT",
		Positions: []protocol.LoaderPosition{{CoreNodeName: charSPUnloaderNode}},
		Payloads:  []protocol.LoaderPayloadInfo{{PayloadCode: part}},
	})
	pid, err := h.db.CreateProcess("SYN-UNL-PROC", "", "", "", false)
	testutil.MustNoErr(h.t, err, "create unloader process")
	_, err = h.db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: charSPUnloaderNode, Code: charSPUnloaderNode, Name: charSPUnloaderNode, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(h.t, err, "create unloader window node")
	holdActableBins(h.t, h.eng, protocol.NodeBinsRow{Node: charSPUnloaderNode})
}

// pU1 counts the U1 full-ins (retrieve, not retrieve_empty) at the unloader
// window, by payload.
func pU1(h *relHarness) []string {
	awaitAsks(h.t, h.eng)
	active, err := h.db.ListActiveOrdersByDeliveryNodeSet([]string{charSPUnloaderNode})
	testutil.MustNoErr(h.t, err, "list unloader orders")
	n, pays := 0, []string{}
	for _, o := range active {
		if o.OrderType == orders.TypeRetrieve && !o.RetrieveEmpty {
			n++
			pays = append(pays, o.PayloadCode)
		}
	}
	return []string{fmt.Sprintf("u1=%d%v", n, pays)}
}

// TestCharSP_U1FiresOnAProduceCaptureLinesideRelease pins which releases fire
// the unloader full-in today. The outcome strings are the release harness's,
// with u1=N[payloads] appended.
func TestCharSP_U1FiresOnAProduceCaptureLinesideRelease(t *testing.T) {
	t.Parallel()
	twoRobot := pairSpec{mode: protocol.SwapModeTwoRobot}
	coTwoRobot := coSpec{mode: protocol.SwapModeTwoRobot}
	S, D := protocol.StatusStaged, protocol.StatusDispatched
	armed := func(b func(h *relHarness)) func(h *relHarness) {
		return func(h *relHarness) { b(h); charSPArmUnloader(h) }
	}
	// armedNext arms an unloader serving the INCOMING part.
	armedNext := func(b func(h *relHarness)) func(h *relHarness) {
		return func(h *relHarness) { b(h); charSPArmUnloaderFor(h, fxPartNext) }
	}
	atZero := func(b func(h *relHarness)) func(h *relHarness) {
		return func(h *relHarness) {
			b(h)
			testutil.MustNoErr(h.t, seatCount(h.db, h.nodeID, 0), "the evac's bin at 0")
		}
	}
	for _, c := range []struct {
		name  string
		build func(h *relHarness)
		act   func(h *relHarness) error
		want  string
	}{
		// The sim's auto-operator posts capture_lineside at door 2.
		{"d2/two_robot evac, capture_lineside",
			armed(pairAt(twoRobot, "evac", S, "supply", D)), orderClick("evac", dispEmpty),
			"ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | u1=1[PART-X]"},
		// The HMI's produce release is a bare body.
		{"d1/two_robot pair, bare body",
			armed(pairAt(twoRobot, "evac", S, "supply", S)), pairClick(dispNone),
			"ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | u1=0[]"},
		{"d1/two_robot pair, capture_lineside",
			armed(pairAt(twoRobot, "evac", S, "supply", S)), pairClick(dispEmpty),
			"ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | u1=1[PART-X]"},
		// A changeover evac of a produce bin at count 0: evacDispositionForTask
		// synthesises capture_lineside, the to-claim is produce, and U1 fires for
		// the evac order's (outgoing) part. No ingest: a zero count ships nothing.
		{"d5/co two_robot evac at 0, bare body",
			armed(atZero(coAt(coTwoRobot, "evac", S, "supply", S))), sweepClick(dispNone),
			"ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | sweep released=2 pending=0 deferred=0 flip=[] | u1=1[PART-X]"},
		// The same evac at its count: send_partial_back, no U1.
		{"d5/co two_robot evac at 42, bare body",
			armed(coAt(coTwoRobot, "evac", S, "supply", S)), sweepClick(dispNone),
			"ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | sweep released=2 pending=0 deferred=0 flip=[] | u1=0[]"},
		// A sequential press's one changeover order lifts the line's bin, but a
		// produce release ships no count (the ingest is the bin's count), so the
		// leg keeps what its supply pointer gives it: no disposition, no U1.
		// Not the two-robot evac's U1 above (G applies the lift to the consume
		// arm alone).
		{"d6/co sequential lifter at 0, bare body",
			armed(atZero(seqCO(protocol.ClaimRoleProduce))), nodeCOClick(dispNone),
			"ok | supply=in_transit | rel=supply | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | u1=0[]"},
		// The parked side of the same press holds an on-deck empty at 0, and its
		// order's part is the INCOMING style's (left blank by its builder and
		// backfilled from the to-claim): a U1 there would ask the incoming
		// part's unloader for a full.
		{"d6/co sequential parked side at 0, incoming part armed",
			armedNext(seqParkedProduceCO), parkedCOClick(dispNone),
			"ok | supply=submitted parked=in_transit | rel=parked | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | u1=0[]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			h.mark()
			err := c.act(h)
			h.extra = append(h.extra, pU1(h)...)
			if got := h.outcome(err); got != c.want {
				t.Errorf("\n got  %q\n want %q", got, c.want)
			}
		})
	}
}

// ── Strict pack (P3): the stamp is a station's alone ─────────────────────
//
// A station's RELEASE (doors 1 and 2: the pair click, the per-order click, the
// sim's auto-operator) of a strict bin counted short of its pack, within the
// claim's pack tolerance of it, ships the count with the pack declared beside
// it; Core stamps it. A bin further short, a claim with no tolerance (0, the
// default), every other door, every changeover's evac (whatever door it goes
// through), a count at or above the pack, and a claim without strict_pack ship
// the count alone. The finalize never clamps. stamp: renders each ingest since
// the mark.

// withTolerance sets pack_tolerance_pct on every live claim at the harness's
// node, after the fixture is built.
func withTolerance(pct int, b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		_, err := h.db.DB.Exec(`UPDATE style_node_claims SET pack_tolerance_pct = ? WHERE retired_at IS NULL
			AND core_node_name = (SELECT core_node_name FROM process_nodes WHERE id = ?)`, pct, h.nodeID)
		testutil.MustNoErr(h.t, err, "pack_tolerance_pct")
	}
}

// strictPackAt gives the node's parts a catalog pack (the claim's pack is
// catalog-resolved) and, when on, sets strict_pack on every live claim at the
// harness's node, after the fixture is built.
func strictPackAt(pack int, on bool, b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		for _, part := range []string{fxPart, fxPartNext} {
			testutil.MustNoErr(h.t, seedClaimCapacity(h.db, processes.NodeClaimInput{PayloadCode: part, UOPCapacity: pack}), "catalog pack")
		}
		flag := 0
		if on {
			flag = 1
		}
		_, err := h.db.DB.Exec(`UPDATE style_node_claims SET strict_pack = ? WHERE retired_at IS NULL
			AND core_node_name = (SELECT core_node_name FROM process_nodes WHERE id = ?)`, flag, h.nodeID)
		testutil.MustNoErr(h.t, err, "strict_pack")
	}
}

// consumeSwap is a steady single_robot consume node with its one order staged.
func consumeSwap(h *relHarness) {
	h.singleRobot(protocol.ClaimRoleConsume)
	statuses(h, "swap", protocol.StatusStaged)
}

// switchedOff runs b, then the admin's switch to a style that claims nothing
// at the node: the flip keeps the runtime pointer on the old claim
// (pointNodesAtStyle).
func switchedOff(b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		other, err := h.db.CreateStyle("SYN-UNCLAIMED", "", h.processID)
		testutil.MustNoErr(h.t, err, "a style with no claim at the node")
		testutil.MustNoErr(h.t, h.eng.SetProcessActiveStyle(h.processID, &other), "switch")
	}
}

// tickClaimMoved is a two-robot produce pair whose seat names its claim
// while the active style moves to another style's claim of the same part at
// the node, so a tick matches that claim and not the seat's.
func tickClaimMoved(h *relHarness) {
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", protocol.StatusStaged, "supply", protocol.StatusDispatched)(h)
	other, err := h.db.CreateStyle("SYN-OTHER", "", h.processID)
	testutil.MustNoErr(h.t, err, "other style")
	_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, pairSpec{mode: protocol.SwapModeTwoRobot}.claimInput(other, fxPart))
	testutil.MustNoErr(h.t, err, "other style's claim")
	testutil.MustNoErr(h.t, h.db.SetActiveStyle(h.processID, &other), "active style moves, the seat's pointer does not")
}

// atCount puts the front node's bound bin at n.
func atCount(n int, b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		testutil.MustNoErr(h.t, seatCount(h.db, h.nodeID, n), "count")
	}
}

// atTheUnchanged is the harness at the position its changeover leaves as it is
// (coSpec.neighbour), its steady pair staged: what is built over it and tapped
// is that position's.
func atTheUnchanged(h *relHarness) {
	h.changeover(coSpec{mode: protocol.SwapModeTwoRobot, neighbour: true})
	statuses(h, "nevac", protocol.StatusStaged, "nsupply", protocol.StatusStaged)
	h.nodeID = h.partnerID
}

// offered runs b, then puts the answers the node's tile offers on a leg's own
// RELEASE (NodeReleaseOffers) in the outcome.
func offered(leg string, b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		_, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
		testutil.MustNoErr(h.t, err, "the node's offers")
		h.extra = append(h.extra, fmt.Sprintf("offers=%v", offers[fmt.Sprint(h.leg(leg))].Buttons))
	}
}

// pStamp renders each ingest since the mark: its count, and the declaration
// (declared pack, who, which leg) when it carries one.
func pStamp(h *relHarness) []string {
	h.t.Helper()
	byUUID := map[string]string{}
	for _, l := range h.legs {
		byUUID[h.order(l.name).UUID] = l.name
	}
	var out []string
	for _, m := range h.sinceMark() {
		if m.MsgType != protocol.TypeOrderIngest {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(h.t, json.Unmarshal(m.Payload, &env), "ingest envelope")
		var req protocol.OrderIngestRequest
		testutil.MustNoErr(h.t, env.DecodePayload(&req), "ingest")
		s := fmt.Sprintf("q=%d", req.Quantity)
		if req.DeclaredQty != 0 || req.CalledBy != "" || req.OrderID != "" {
			leg := byUUID[req.OrderID]
			if leg == "" {
				leg = "?" + req.OrderID
			}
			s += fmt.Sprintf(" declared=%d by=%s order=%s", req.DeclaredQty, req.CalledBy, leg)
		}
		out = append(out, "stamp:"+s)
	}
	if len(out) == 0 {
		return []string{"stamp:none"}
	}
	return out
}

func TestStrictPack_TheStampIsAStationsAlone(t *testing.T) {
	t.Parallel()
	S, D := protocol.StatusStaged, protocol.StatusDispatched
	twoRobot := pairSpec{mode: protocol.SwapModeTwoRobot}
	co := coSpec{mode: protocol.SwapModeTwoRobot}
	drop := coSpec{mode: protocol.SwapModeTwoRobot, drop: true}
	strict := func(b func(h *relHarness)) func(h *relHarness) { return strictPackAt(100, true, b) }
	// within is a strict bin short of its pack and inside the claim's
	// tolerance: 95 of 100 at 5% (T 5), the count a station's RELEASE
	// declares full.
	within := func(b func(h *relHarness)) func(h *relHarness) { return withTolerance(5, atCount(95, strict(b))) }
	// at is a strict two-robot pair of the given pack, counted at n, its
	// claim's tolerance pct.
	at := func(pack, pct, n int) func(h *relHarness) {
		return withTolerance(pct, atCount(n, strictPackAt(pack, true, pairAt(twoRobot, "evac", S, "supply", S))))
	}
	runRelCells(t, []relCell{
		// ── Station doors, a strict bin within its tolerance: stamped ───────
		{name: "d1/two_robot pair, bare body (the HMI)",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: within(pairAt(twoRobot, "evac", S, "supply", S)), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/two_robot pair, curtain live: the press declares while the legs hold",
			want:  "hold:curtain | evac=staged supply=staged | rel=- | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: within(withCurtain(curtainLive, pairAt(twoRobot, "evac", S, "supply", S))), act: pairClick(dispNone), probe: pStamp},
		{name: "d2/two_robot evac, capture_lineside",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: within(pairAt(twoRobot, "evac", S, "supply", D)), act: orderClick("evac", dispEmpty), probe: pStamp},
		{name: "d2/single_robot swap, bare body",
			want:  "ok | swap=in_transit | rel=swap | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=swap",
			build: within(func(h *relHarness) { h.singleRobot(protocol.ClaimRoleProduce); statuses(h, "swap", S) }),
			act:   orderClick("swap", dispNone), probe: pStamp},

		// ── The tolerance: T = max(1, floor(pack × pct / 100)) ─────────────
		// 0 (the default) is no tolerance: the real count ships, one short or
		// fifty-eight.
		{name: "d1/pct 0: 42 of 100 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=42",
			build: at(100, 0, 42), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pct 0: 99 of 100 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=99",
			build: at(100, 0, 99), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pct 5 (T 5): 94 of 100 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=94",
			build: at(100, 5, 94), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pct 10 (T 10): 90 of 100 declared",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=90 declared=100 by=operator order=evac",
			build: at(100, 10, 90), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pct 10 (T 10): 89 of 100 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=89",
			build: at(100, 10, 89), act: pairClick(dispNone), probe: pStamp},
		// A small pack: 5% of 10 floors to 0, and the tolerance is at least one.
		{name: "d1/pack 10 at pct 5 (T 1): 9 declared",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=9 declared=10 by=operator order=evac",
			build: at(10, 5, 9), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 10 at pct 5 (T 1): 8 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=8",
			build: at(10, 5, 8), act: pairClick(dispNone), probe: pStamp},
		// The plant's three releases of the 132-pack part (T 6 at 5%, 13 at 10%).
		{name: "d1/pack 132 at pct 5: 37 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=37",
			build: at(132, 5, 37), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 132 at pct 10: 37 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=37",
			build: at(132, 10, 37), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 132 at pct 5: 113 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=113",
			build: at(132, 5, 113), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 132 at pct 10: 113 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=113",
			build: at(132, 10, 113), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 132 at pct 5: 124 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=124",
			build: at(132, 5, 124), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 132 at pct 10: 124 declared",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=124 declared=132 by=operator order=evac",
			build: at(132, 10, 124), act: pairClick(dispNone), probe: pStamp},

		// ── Station doors, not a short strict bin: the count alone ──────────
		{name: "d1/two_robot pair, count above the pack ships unclamped",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=130",
			build: at(100, 10, 130), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/two_robot pair, count at the pack",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=100",
			build: at(100, 10, 100), act: pairClick(dispNone), probe: pStamp},
		// A tolerance on a claim without strict pack has no reader.
		{name: "d1/two_robot pair, claim not strict",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=95",
			build: withTolerance(5, atCount(95, strictPackAt(100, false, pairAt(twoRobot, "evac", S, "supply", S)))),
			act:   pairClick(dispNone), probe: pStamp},
		{name: "d1/two_robot pair, empty strict bin ships nothing",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | stamp:none",
			build: at(100, 10, 0), act: pairClick(dispNone), probe: pStamp},
		// The seat names its strict claim, but a tick now matches another
		// style's claim (the active style moved and the seat's pointer did
		// not). The cap is the tick's claim's, whatever the seat names, so the
		// bin is declared at that claim's pack.
		{name: "d2/two_robot evac, the tick's claim is not the seat's: the tick's claim declares",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: within(tickClaimMoved), act: orderClick("evac", dispEmpty), probe: pStamp},
		// The same, with the seat's own claim not strict: the per-order door
		// still reads the tick's claim, which is.
		{name: "d2/two_robot evac, the seat's claim is not strict and the tick's is",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: func(h *relHarness) {
				within(tickClaimMoved)(h)
				_, err := h.db.DB.Exec(`UPDATE style_node_claims SET strict_pack=0 WHERE id=
					(SELECT active_claim_id FROM process_node_runtime_states WHERE process_node_id=?)`, h.nodeID)
				testutil.MustNoErr(h.t, err, "the seat's claim not strict")
			},
			act: orderClick("evac", dispEmpty), probe: pStamp},

		// ── A changeover's evac, at any door: the real count, within the
		// tolerance or not ───────────────────────────────────────────────────
		{name: "d1/co two_robot pair (door 1 on a changeover task)",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=95",
			build: within(coAt(co, "evac", S, "supply", S)), act: pairClick(dispNone), probe: pStamp},
		{name: "d2/co two_robot evac",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=95",
			build: within(coAt(co, "evac", S, "supply", D)), act: orderClick("evac", dispEmpty), probe: pStamp},
		{name: "d2/co drop evac (door 7's arm)",
			want:  "ok | evac=in_transit | rel=evac | ingest=1 capred=0 | stamp:q=95",
			build: within(coAt(drop, "evac", S)), act: orderClick("evac", dispNone), probe: pStamp},
		{name: "d5/co two_robot sweep",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | sweep released=2 pending=0 deferred=0 flip=[] | stamp:q=95",
			build: within(coAt(co, "evac", S, "supply", S)), act: sweepClick(dispNone), probe: pStamp},
		{name: "d6/co drop at the station button (to door 5, the drop arm)",
			want:  "ok | evac=in_transit | rel=evac | ingest=1 capred=0 | stamp:q=95",
			build: within(coAt(drop, "evac", S)), act: pairClick(dispNone), probe: pStamp},

		// ── RELEASE FULL: the person declares the pack, however short ──────
		// The other answer to RELEASE SHORT. The count ships beside the pack
		// (Core keeps it on the stamp's row); the same doors as the
		// tolerance, and never a changeover's evac.
		{name: "d1/RELEASE FULL at pct 0: 42 of 100 declared",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=42 declared=100 by=operator order=evac",
			build: at(100, 0, 42), act: pairClick(dispFull), probe: pStamp},
		{name: "d1/RELEASE FULL within the tolerance: the same pack",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=evac",
			build: at(100, 5, 95), act: pairClick(dispFull), probe: pStamp},
		// SPR ALN_011: 1990 of a 2400 pack at 5%. RELEASE SHORT ships the count;
		// RELEASE FULL declares the pack.
		{name: "d1/pack 2400 at pct 5: 1990 ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=1990",
			build: at(2400, 5, 1990), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/pack 2400 at pct 5: 1990 RELEASE FULL declared",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=1990 declared=2400 by=operator order=evac",
			build: at(2400, 5, 1990), act: pairClick(dispFull), probe: pStamp},
		{name: "d2/RELEASE FULL on the per-order door",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=42 declared=100 by=operator order=evac",
			build: withTolerance(0, atCount(42, strict(pairAt(twoRobot, "evac", S, "supply", D)))), act: orderClick("evac", dispFull), probe: pStamp},
		{name: "d1/RELEASE FULL at the pack declares nothing",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=100",
			build: at(100, 0, 100), act: pairClick(dispFull), probe: pStamp},
		{name: "d1/RELEASE FULL above the pack ships unclamped",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=130",
			build: at(100, 0, 130), act: pairClick(dispFull), probe: pStamp},
		{name: "d1/RELEASE FULL on a claim not strict declares nothing",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | stamp:q=42",
			build: atCount(42, strictPackAt(100, false, pairAt(twoRobot, "evac", S, "supply", S))),
			act:   pairClick(dispFull), probe: pStamp},
		{name: "d1/RELEASE FULL of an empty bin ships nothing",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | stamp:none",
			build: at(100, 0, 0), act: pairClick(dispFull), probe: pStamp},
		{name: "d1/co RELEASE FULL on a changeover's evac ships its count",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | offers=[release] | stamp:q=42",
			build: offered("evac", withTolerance(0, atCount(42, strict(coAt(co, "evac", S, "supply", S))))), act: pairClick(dispFull), probe: pStamp},
		{name: "d2/co RELEASE FULL on a changeover's evac ships its count",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | stamp:q=42",
			build: withTolerance(0, atCount(42, strict(coAt(co, "evac", S, "supply", D)))), act: orderClick("evac", dispFull), probe: pStamp},

		// ── A position the open changeover does not change: as with none ───
		// Its tile offers RELEASE FULL, and the release declares it.
		{name: "d1/co unchanged position, RELEASE FULL declared",
			want:  "ok | nevac=in_transit nsupply=in_transit evac=submitted supply=submitted | rel=nevac,nsupply | ingest=1 capred=0 | offers=[release_full] | stamp:q=42 declared=100 by=operator order=nevac",
			build: offered("nevac", withTolerance(0, atCount(42, strict(atTheUnchanged)))), act: pairClick(dispFull), probe: pStamp},
		{name: "d1/co unchanged position, within the tolerance declared",
			want:  "ok | nevac=in_transit nsupply=in_transit evac=submitted supply=submitted | rel=nevac,nsupply | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=nevac",
			build: within(atTheUnchanged), act: pairClick(dispNone), probe: pStamp},
		{name: "d1/co unchanged position, short of the tolerance ships its count",
			want:  "ok | nevac=in_transit nsupply=in_transit evac=submitted supply=submitted | rel=nevac,nsupply | ingest=1 capred=0 | stamp:q=94",
			build: withTolerance(5, atCount(94, strict(atTheUnchanged))), act: pairClick(dispNone), probe: pStamp},
		{name: "d2/co unchanged position, RELEASE FULL declared",
			want:  "ok | nevac=in_transit nsupply=staged evac=submitted supply=submitted | rel=nevac | ingest=1 capred=0 | offers=[release_full] | stamp:q=42 declared=100 by=operator order=nevac",
			build: offered("nevac", withTolerance(0, atCount(42, strict(atTheUnchanged)))), act: orderClick("nevac", dispFull), probe: pStamp},
		{name: "d2/co unchanged position, within the tolerance declared",
			want:  "ok | nevac=in_transit nsupply=staged evac=submitted supply=submitted | rel=nevac | ingest=1 capred=0 | stamp:q=95 declared=100 by=operator order=nevac",
			build: within(atTheUnchanged), act: orderClick("nevac", dispEmpty), probe: pStamp},

		// ── Door 3 never finalizes ──────────────────────────────────────────
		{name: "d3/material release of a strict bin within its tolerance",
			want:  "ok |  | rel=- | ingest=0 capred=0 | stamp:none",
			build: within(func(h *relHarness) { h.seedNode(twoRobot) }), act: materialTap(0), probe: pStamp},
	})
}
