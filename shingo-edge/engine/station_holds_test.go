// station_holds_test.go — a station stroke the PLC made under a part Shingo
// cannot place by its style draws from no cart, its draw row its record, as
// the cell counter's does.
package engine

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/plc"
	"shingoedge/store/processes"
)

// alsoClaim adds style's consume claim of part at an existing position.
func alsoClaim(t *testing.T, eng *Engine, style int64, core, part string) {
	t.Helper()
	_, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: style, CoreNodeName: core, Role: "consume",
		SwapMode: "simple", PayloadCode: part, UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "claim "+core)
}

// TestStation_OffPlanStrokeHoldsItsShare: the PLC runs a third style's pinned
// part (the running style's set proven). At a station-counted position whose
// cart is the running style's part, the station stroke draws nothing and its
// one off-plan share of that style's part there is its draw row; the cell
// counter's stroke for
// the same assembly leaves the position to its station. Before, the station
// stroke was folded back to the running style and drew its cart.
func TestStation_OffPlanStrokeHoldsItsShare(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := attributeRig(t, "1003", "1001")
	eng.wireEventHandlers()
	s := pinnedStyle(t, eng, pid, "STYLE-S", "1003")
	x := cartNode(t, eng, pid, a, "SX", "PART-A", "PART-A", 9951)
	alsoClaim(t, eng, s, "SX", "PART-S")
	lc := stationCounter(t, eng.db, pid, x)

	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, a)
	if id.Kind != plc.TickOffPlan || id.StyleID != s {
		t.Fatalf("attribution = %+v, want off-plan on S", id)
	}
	stationTick(eng, lc, pid, id, 2)
	if got := runtimeOf(t, eng, x).RemainingUOPCached; got != 40 {
		t.Errorf("the running style's cart after an off-plan station stroke = %d, want 40", got)
	}
	strokeAt(eng, pid, a, 2) // the cell counter's stroke for the same assembly
	want := []ledgerLine{{"SX", protocol.StrokeWrongPart, 2, "PART-S", protocol.PLCPartOther}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Fatalf("draws no cart took = %+v, want one off-plan share of 2 PART-S at SX", got)
	}
	if got := runtimeOf(t, eng, x).RemainingUOPCached; got != 40 {
		t.Errorf("cart after the cell stroke = %d, want 40: the position is its station's", got)
	}
}

// TestStation_HeldStrokeHoldsPerNode: the PLC runs a part no style runs (the
// running style's set proven). The station stroke draws one share per position
// counted at it, no part named, from no cart. Before, it drew both carts.
func TestStation_HeldStrokeHoldsPerNode(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := attributeRig(t, "1007", "1001")
	eng.wireEventHandlers()
	x := cartNode(t, eng, pid, a, "HX", "PART-A", "PART-A", 9961)
	y := cartNode(t, eng, pid, a, "HY", "PART-A", "PART-A", 9962)
	lc := stationCounter(t, eng.db, pid, x, y)

	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, a)
	if id.Kind != plc.TickHeld {
		t.Fatalf("attribution = %+v, want held", id)
	}
	stationTick(eng, lc, pid, id, 3)
	for _, n := range []int64{x, y} {
		if got := runtimeOf(t, eng, n).RemainingUOPCached; got != 40 {
			t.Errorf("cart at node %d = %d, want 40", n, got)
		}
	}
	want := []ledgerLine{{"HX", protocol.StrokeWrongPart, 3, "", protocol.PLCPartUnplaced},
		{"HY", protocol.StrokeWrongPart, 3, "", protocol.PLCPartUnplaced}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Fatalf("draws no cart took = %+v, want each position's held share of 3, no part", got)
	}
}

// TestStation_StrokeNeverWritesTheProductionWholeDraw: a held station stroke
// writes no cell draw (seat 0) — that draw is the cell counter's whole draw —
// only its position's share.
func TestStation_StrokeNeverWritesTheProductionWholeDraw(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := attributeRig(t, "1007", "1001")
	eng.wireEventHandlers()
	x := cartNode(t, eng, pid, a, "WX", "PART-A", "PART-A", 9963)
	lc := stationCounter(t, eng.db, pid, x)
	stationTick(eng, lc, pid, plc.TickIdentity{StyleID: a, CATID: "1007", Kind: plc.TickHeld}, 2)
	want := []ledgerLine{{"WX", protocol.StrokeWrongPart, 2, "", protocol.PLCPartUnplaced}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Errorf("draws no cart took = %+v, want WX's share alone, no cell draw", got)
	}
}

// TestStation_HeldStrokeHoldsAtAPositionOnlyTheTargetClaims: A → B is open and
// a station-counted position only B claims has B's cart. A held station stroke
// draws its share there from no cart, and the landing on B (the CATID pinned
// to B) draws nothing from the cart. Before, the share was resolved under the
// running style, which does not claim the position, and nothing was held.
func TestStation_HeldStrokeHoldsAtAPositionOnlyTheTargetClaims(t *testing.T) {
	t.Parallel()
	eng, pid, a, b, _ := attributeRig(t, "1007", "1001")
	eng.wireEventHandlers()
	coID, err := eng.changeoverService.Create(pid, &a, b, "test", "", nil, nil, nil, nil)
	testutil.MustNoErr(t, err, "open A → B")
	x := cartNode(t, eng, pid, b, "IX", "PART-B", "PART-B", 9991)
	lc := stationCounter(t, eng.db, pid, x)
	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, a)
	if id.Kind != plc.TickHeld {
		t.Fatalf("attribution = %+v, want held", id)
	}
	stationTick(eng, lc, pid, id, 2)
	want := []ledgerLine{{"IX", protocol.StrokeWrongPart, 2, "", protocol.PLCPartUnplaced}}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Fatalf("draws no cart took = %+v, want one held share of 2 at IX", got)
	}
	testutil.MustNoErr(t, eng.db.SetStyleExpectedCATID(b, "1002,1007"), "pin the part to B")
	_, err = eng.completeCutover(pid, coID, triggeredManual, CutoverForced)
	testutil.MustNoErr(t, err, "land on B")
	if got := runtimeOf(t, eng, x).RemainingUOPCached; got != 40 {
		t.Errorf("IX's cart after the landing = %d, want 40: nothing lands a row by itself (decision 55)", got)
	}
	if got := ledgerLines(t, eng.db); !slices.Equal(got, want) {
		t.Errorf("draws no cart took after the landing = %+v, want the one share and no more", got)
	}
}

// TestStation_HeldStrokeNoPositionTakesIsLoggedUnattributed: a held station
// stroke at a bound position neither the running nor the target style claims
// draws nothing, from a cart or none, and says so in the walk's unattributed
// line.
// Before, the held branch returned before the walk's account: no hold, no line.
func TestStation_HeldStrokeNoPositionTakesIsLoggedUnattributed(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := attributeRig(t, "1007", "1001")
	eng.wireEventHandlers()
	var mu sync.Mutex
	var lines []string
	eng.debugFn = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	third := pinnedStyle(t, eng, pid, "STYLE-T", "1009")
	x := cartNode(t, eng, pid, third, "TX", "PART-T", "PART-T", 9993)
	lc := stationCounter(t, eng.db, pid, x)
	stationTick(eng, lc, pid, plc.TickIdentity{StyleID: a, CATID: "1007", Kind: plc.TickHeld}, 2)
	if got := ledgerLines(t, eng.db); len(got) != 0 {
		t.Fatalf("draws no cart took = %+v, want none: no running or target style claims TX", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, l := range lines {
		if strings.Contains(l, "unattributed") && strings.Contains(l, fmt.Sprintf("lc=%d", lc)) && strings.Contains(l, "no_claim=1") {
			return
		}
	}
	t.Errorf("no unattributed line for the held station stroke; lines = %q", lines)
}
