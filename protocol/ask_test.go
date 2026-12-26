package protocol

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestAskKinds_NamesEveryAskConst: AskKinds lists every Ask* kind constant in
// ask.go exactly once, so a kind cannot be declared without joining the list
// each side's census fences.
func TestAskKinds_NamesEveryAskConst(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "ask.go", nil, 0)
	testutil.MustNoErr(t, err, "parse ask.go")
	listed := map[string]int{}
	for _, k := range AskKinds() {
		listed[k]++
	}
	declared := 0
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Ask") || n.Name == "AskTTL" || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					continue
				}
				declared++
				if v := strings.Trim(lit.Value, "\""); listed[v] != 1 {
					t.Errorf("%s (%s) is listed %d times in AskKinds, want once", n.Name, v, listed[v])
				}
			}
		}
	}
	if declared != len(AskKinds()) {
		t.Errorf("ask.go declares %d kinds, AskKinds lists %d", declared, len(AskKinds()))
	}
}

// TestAskKinds_EveryKindIsAPressOrAQuestion: askIsPress says of every kind
// which it is, and of nothing else, so a new kind cannot take an expiry, or go
// without one, by falling through. The presses are what the stations' buttons
// send about a bin, as literals.
func TestAskKinds_EveryKindIsAPressOrAQuestion(t *testing.T) {
	t.Parallel()
	presses := map[string]bool{"bin.load": true, "bin.clear": true, "bin.push": true, "bin.count": true,
		"bin.quality_hold": true, "loader.retrieve": true, "clear_home": true}
	kinds := AskKinds()
	for _, k := range kinds {
		is, said := askIsPress[k]
		if !said {
			t.Errorf("askIsPress says nothing of %s: say whether the station keeps it until Core answers (a press) or gives it up after %v (a question)", k, AskTTL)
		}
		if is != presses[k] {
			t.Errorf("askIsPress says %s is a press: %v, want %v; a press's door must be safe against a copy an hour late (must_arrive.go)", k, is, presses[k])
		}
	}
	if len(askIsPress) != len(kinds) {
		t.Errorf("askIsPress has %d kinds, AskKinds %d: remove the one that is gone", len(askIsPress), len(kinds))
	}
}

// TestAskSubjects_TTLs: a question expires after AskTTL; a press and an answer
// never do.
func TestAskSubjects_TTLs(t *testing.T) {
	t.Parallel()
	if got := DataTTLFor(SubjectEdgeAsk); got != AskTTL {
		t.Errorf("edge.ask TTL = %v, want %v", got, AskTTL)
	}
	if got := DataTTLFor(OutboxPress); got != NoExpiry {
		t.Errorf("a press's TTL = %v, want NoExpiry", got)
	}
	if got := DataTTLFor(SubjectEdgeAnswer); got != NoExpiry {
		t.Errorf("edge.answer TTL = %v, want NoExpiry", got)
	}
}

// TestSeatRepair_WireShape: a landing that is no repair carries no repair key,
// so every landing an older Edge is sent is byte-identical to one from a Core
// older than the seat repair; and what a seat saw survives the round trip to
// Core and back with its stamp as it was, none (a seat never stamped) apart
// from 0, since the Edge's compare-and-set tells them apart.
func TestSeatRepair_WireShape(t *testing.T) {
	t.Parallel()
	plain, err := json.Marshal(BinLanded{BinID: 7, CoreNodeName: "NODE-A", Count: 30, Epoch: 2, PlacedSeq: 9})
	testutil.MustNoErr(t, err, "marshal a landing")
	if strings.Contains(string(plain), "repair") {
		t.Errorf("a landing that is no repair carries a repair key: %s", plain)
	}
	zero := int64(0)
	for _, saw := range []SeatSaw{{}, {BinID: 7}, {BinID: 7, PlacedSeq: &zero}, {ClosedBinID: 7, PlacedSeq: &zero}} {
		raw, err := json.Marshal(SeatRepairRequest{Node: "NODE-A", Saw: saw})
		testutil.MustNoErr(t, err, "marshal the ask")
		var back SeatRepairRequest
		testutil.MustNoErr(t, json.Unmarshal(raw, &back), "decode the ask")
		if !back.Saw.Same(saw) {
			t.Errorf("a seat holding open %d closed %d stamp %v came back as open %d closed %d stamp %v (%s)",
				saw.BinID, saw.ClosedBinID, saw.PlacedSeq, back.Saw.BinID, back.Saw.ClosedBinID, back.Saw.PlacedSeq, raw)
		}
	}
}

// TestStuckBin_ReadsBackWhatCoreSays: the station reads which bin, where and why
// out of Core's sentence for each reason, a label with " on " in it too; a reason
// it does not know is a stuck bin still, said in Core's words; and any other
// sentence is none.
// MUTATION: build one sentence without moveByHand.
func TestStuckBin_ReadsBackWhatCoreSays(t *testing.T) {
	t.Parallel()
	for _, label := range []string{"B-7", "SPARE on loan"} {
		for _, why := range []StuckWhy{StuckLocked, StuckOnHold, StuckNoHome, StuckNotTaken} {
			b := StuckBin{Label: label, Spot: "GRP.SPOT-1", Why: why}
			if got, ok := ReadStuckBin(b.Say()); !ok || got != b {
				t.Errorf("%q reads back as %+v (%v), want %+v", b.Say(), got, ok, b)
			}
		}
	}
	if got, ok := ReadStuckBin("Bin B-7 on SPOT-1 leaks. Move it by hand."); !ok || got != (StuckBin{Why: "Bin B-7 on SPOT-1 leaks"}) {
		t.Errorf("a reason the station does not know reads as %+v (%v)", got, ok)
	}
	for _, say := range []string{"", "A robot is still at SPOT-1.", "Bin B-7 on SPOT-1 is locked.", "Move it by hand"} {
		if got, ok := ReadStuckBin(say); ok {
			t.Errorf("%q reads as a stuck bin %+v", say, got)
		}
	}
}
