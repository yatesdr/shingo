// stroke_charged_or_logged_test.go — the no-cart rule: a stroke of part P
// charges the P cart standing at its position, into the negative if the count
// goes there; with no P cart there it is logged in the ledger against the
// position and the part, with the last cart released there, and stays.
package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/plc"
	"shingoedge/store/processes"
)

// noCart is the strokes a position's draw rows logged with no cart of their
// part: the parts, the draws and the part each draw was of.
type noCartLog struct {
	qty, draws int
	parts      []string
}

func noCartAt(t *testing.T, eng *Engine, nodeID int64) noCartLog {
	t.Helper()
	var out noCartLog
	for _, d := range drawsAt(t, eng.db, nodeID) {
		if d.Out.Logged > 0 {
			out.qty += d.Out.Logged
			out.draws++
			out.parts = append(out.parts, d.In.Part)
		}
	}
	return out
}

// TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull: two strokes
// at an empty seat are one "no cart" row of 2 and the seat holds nothing. The
// next cart lands at its full count and takes its own stroke, and the row
// stays.
func TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	pid, nodeID, styleID, _ := emptySeat(t, eng, "NC-A", "PART-NA", 100)
	tickConsume(eng, pid, styleID, 1)
	tickConsume(eng, pid, styleID, 1)
	if got := noCartAt(t, eng, nodeID); got.qty != 2 || got.draws != 2 || got.parts[0] != "PART-NA" || got.parts[1] != "PART-NA" {
		t.Fatalf("logged %+v, want 2 parts in 2 draws of PART-NA", got)
	}
	if rt := runtimeOf(t, eng, nodeID); rt.PendingUOPDelta != 0 {
		t.Errorf("the seat holds %d, want nothing", rt.PendingUOPDelta)
	}
	eng.HandleBinLanded(landing("NC-A-NODE", 8701, 1, 50, "PART-NA", 7))
	tickConsume(eng, pid, styleID, 1)
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 49 {
		t.Errorf("the next cart after one stroke = %d, want 49: it lands at its full count", got)
	}
	if got := noCartAt(t, eng, nodeID); got.qty != 2 {
		t.Errorf("logged after the landing %+v, want the 2 alone: the cart's stroke is charged", got)
	}
}

// TestPinNoCart_AStrokeAtAKnownCartOfAnotherPartIsLoggedTheCartUnchanged: an
// ALT stroke at a cart known MIRROR-L is logged under MIRROR-R; the cart and
// Core's record of it are untouched.
func TestPinNoCart_AStrokeAtAKnownCartOfAnotherPartIsLoggedTheCartUnchanged(t *testing.T) {
	t.Parallel()
	eng, pid, _, alt, nodeID := otherPartRig(t, false, "MIRROR-L", true, nil)
	mark := deltaMark(eng)
	tickConsume(eng, pid, alt, 1)
	if got := noCartAt(t, eng, nodeID); got.qty != 1 || got.draws != 1 || got.parts[0] != "MIRROR-R" {
		t.Errorf("logged %+v, want 1 part in one draw of MIRROR-R", got)
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 30 {
		t.Errorf("the MIRROR-L cart = %d, want 30", got)
	}
	if d := deltasSince(eng, mark); len(d) != 0 {
		t.Errorf("deltas %+v, want none", d)
	}
}

// TestPinNoCart_AnIncomingStrokeAtAnUnknownCartBoundBeforeTheStartIsLogged:
// under an open changeover, a cart its bind assumed the departing part, bound
// before the start at a position whose part changes: the incoming stroke is
// logged, the cart untouched and nothing sent for Core to refuse.
func TestPinNoCart_AnIncomingStrokeAtAnUnknownCartBoundBeforeTheStartIsLogged(t *testing.T) {
	t.Parallel()
	eng, pid, _, alt, nodeID := assumedUnderAChangeover(t, "before")
	mark := deltaMark(eng)
	tickConsume(eng, pid, alt, 1)
	if got := noCartAt(t, eng, nodeID); got.qty != 1 || got.draws != 1 || got.parts[0] != "MIRROR-R" {
		t.Errorf("logged %+v, want 1 part in one draw of MIRROR-R", got)
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 30 {
		t.Errorf("the cart = %d, want 30", got)
	}
	if d := deltasSince(eng, mark); len(d) != 0 {
		t.Errorf("deltas %+v, want none", d)
	}
}

// TestPinNoCart_AStrokePastZeroAndTheReleaseRecordsIt: a stroke at the cart
// standing at 0 takes it to -1 and draws it; the release from the seat declares
// -1 there (no floor), and the envelope and the disposition carry -1 (Core
// records the overpack; the wire is not clamped to 0). The next stroke draws
// the released cart too: a released cart, at any count, is charged until its
// lift.
func TestPinNoCart_AStrokePastZeroAndTheReleaseRecordsIt(t *testing.T) {
	t.Parallel()
	eng, nodeID, _, binID := fenceFixture(t, "NC-NEG")
	testutil.MustNoErr(t, seatCount(eng.db, nodeID, 0), "the cart at 0")
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	claim := &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: "PART-A"}
	tick := tickScope{processID: node.ProcessID, delta: 1, source: "test"}
	eng.handleConsumeTick(node, runtimeOf(t, eng, nodeID), claim, tick)
	if got := runtimeCount(t, eng, nodeID); got != -1 {
		t.Fatalf("the cart after a stroke at 0 = %d, want -1: no floor", got)
	}
	if got := chargedToBin(t, eng, binID); got != -1 {
		t.Errorf("charged to the bin %d, want -1", got)
	}
	wire := &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial}
	sent := eng.declareReleaseCount(node, runtimeOf(t, eng, nodeID), binID, 0, ReleaseDisposition{Mode: DispositionSendPartialBack}, wire)
	rt := runtimeOf(t, eng, nodeID)
	if rt.RemainingUOPCached != -1 {
		t.Errorf("after the release: seat %d, want -1 (the release records what the cart reads)", rt.RemainingUOPCached)
	}
	if sent == nil || *sent != -1 || wire.Count != -1 {
		t.Errorf("the envelope's count %v, the disposition's %d; want -1 both: the release sends what the cart reads", sent, wire.Count)
	}
	eng.handleConsumeTick(node, rt, claim, tick)
	if got := runtimeCount(t, eng, nodeID); got != -2 {
		t.Errorf("the released cart after a stroke = %d, want -2: it is charged until its lift", got)
	}
	if got := chargedToBin(t, eng, binID); got != -2 {
		t.Errorf("charged to the bin %d, want -2: both strokes drew it", got)
	}
}

// TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift: a cart released
// empty stays bound and takes the strokes after its release until the robot
// lifts it: a cart being emptied is charged until its lift. Nothing is logged
// with no cart.
func TestPinNoCart_ACartReleasedAtZeroIsChargedUntilItsLift(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	pid, nodeID, styleID, claimID := emptySeat(t, eng, "NC-Z", "PART-NZ", 100)
	releaseEmptyAt(t, eng, nodeID, claimID, "NC-Z-NODE", 8711, 4)
	tickConsume(eng, pid, styleID, 1)
	tickConsume(eng, pid, styleID, 1)
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != -2 {
		t.Errorf("the cart released at 0 = %d after two strokes, want -2", got)
	}
	if got := chargedToBin(t, eng, 8711); got != -2 {
		t.Errorf("charged to bin 8711: %d, want -2", got)
	}
}

// TestPinNoCart_TheRowsStayOpenAcrossACompletionAndALanding: a no-cart row
// and an off-plan share stay open through the changeover's completion onto
// the CATID's style and a landing of the part at the position: nothing lands
// a row by itself.
func TestPinNoCart_TheRowsStayOpenAcrossACompletionAndALanding(t *testing.T) {
	t.Parallel()
	eng, pid, a, b, _ := holdRig(t, "1002")
	node := mirrorNode(t, eng, pid, a, b, "NC-MIRROR", "MIRROR-L", "MIRROR-R", 9771)
	if id := strokeAt(eng, pid, a, 3); id.Kind != plc.TickOffPlan {
		t.Fatalf("attribution = %+v, want off-plan", id)
	}
	testutil.MustNoErr(t, eng.carrierLeft(node, "NC-MIRROR"), "the MIRROR-L cart lifted")
	coID, err := eng.changeoverService.Create(pid, &a, b, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "the changeover onto B")
	if id := strokeAt(eng, pid, a, 2); id.Kind != plc.TickTarget {
		t.Fatalf("attribution = %+v, want the target's", id)
	}
	before := openQty(t, eng, pid)
	if before != 5 {
		t.Fatalf("open before = %d, want 5 (3 off-plan, 2 with no cart)", before)
	}
	_, err = eng.completeCutover(pid, coID, triggeredManual, CutoverForced)
	testutil.MustNoErr(t, err, "the completion onto B")
	eng.HandleBinLanded(landing("NC-MIRROR", 9772, 1, 40, "MIRROR-R", 1<<40))
	if got := openQty(t, eng, pid); got != before {
		t.Errorf("open after the completion and the landing = %d, want %d: the rows stay", got, before)
	}
	if got := runtimeOf(t, eng, node).RemainingUOPCached; got != 40 {
		t.Errorf("the MIRROR-R cart = %d, want 40: it lands at its full count", got)
	}
}

// TestPinNoCart_TheOtherPartRuleIsTheStrokes: the seat's other-part rule
// (RuntimeState.RecordsOtherPart), which auto-reorder reads, is the count
// rule's: at a seat with a cart bound, recorded or not, as the claim's part,
// an alternate, another part or empty, it records another part exactly when a
// consume stroke of the claim's part would not draw that cart (cartOfThePart).
func TestPinNoCart_TheOtherPartRuleIsTheStrokes(t *testing.T) {
	t.Parallel()
	bin := int64(7)
	claim := &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: "PART-A",
		AllowedPayloadCodes: []string{"PART-A", "PART-ALT"}}
	for _, part := range []string{"PART-A", "PART-ALT", "PART-B", ""} {
		for _, source := range []string{"known", string(domain.CarrierAssumed), "unrecorded"} {
			rt := &processes.RuntimeState{ActiveBinID: &bin, RemainingUOPCached: 40,
				LinesidePayloadCode: domain.LinesidePayloadCode(part)}
			switch source {
			case "known":
				rt.LinesidePayloadKnown = true
			case string(domain.CarrierAssumed):
				rt.LinesideSource = source
			}
			if other, drawn := rt.RecordsOtherPart(claim), cartOfThePart(rt, claim); other == drawn {
				t.Errorf("a cart %s as %q: records another part %v, drawn by a consume stroke %v, want exactly one",
					source, part, other, drawn)
			}
		}
	}
}

// TestConsumeStroke_AnotherPartsCartKeepsItsRecord: a consume stroke at a
// position whose bin the seat records as another part draws nothing from it,
// at 0 or with parts in it: the seat's record and count stand.
func TestConsumeStroke_AnotherPartsCartKeepsItsRecord(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 10} {
		e, db, f := otherPartsPosition(t, protocol.ClaimRoleConsume, "PART-OLD", count)
		e.handleCounterDelta(CounterDeltaEvent{ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: 1})
		rt, _ := seatAndClaim(t, db, f)
		if rt.RemainingUOPCached != count || string(rt.LinesidePayloadCode) != "PART-OLD" || !rt.LinesidePayloadKnown ||
			rt.LinesideSource != string(domain.CarrierFromLanding) {
			t.Errorf("at %d, after one stroke the seat counts %d of %q (known %t, from %q), want %d of PART-OLD, "+
				"known, from the landing", count, rt.RemainingUOPCached, rt.LinesidePayloadCode, rt.LinesidePayloadKnown,
				rt.LinesideSource, count)
		}
	}
}
