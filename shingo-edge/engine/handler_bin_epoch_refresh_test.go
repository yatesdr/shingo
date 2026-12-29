package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestBinEpochRefresh_AdvancesTheStampAndLeavesTheCountAlone: the repair
// message says one thing, "the carrier you are holding has started a new
// generation: adopt the stamp". It carries no count and touches none, which is
// why it is not a UOP adjustment: an adjustment's count is a plain int with no
// way to say absent, so an epoch-only adjustment would zero the Edge's count at
// every carrier it repaired, and the repair fires on the first discarded count
// after every reset.
func TestBinEpochRefresh_AdvancesTheStampAndLeavesTheCountAlone(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "REFRESH-N1", 6001, 4)

	before, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || before == nil {
		t.Fatalf("read runtime: %v", err)
	}

	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{
		BinID:        binID,
		CoreNodeName: "REFRESH-N1",
		Epoch:        9,
	})

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — the repair exists to move the stamp forward; "+
			"if it does not, the counts this node reports stay discarded", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != before.RemainingUOPCached {
		t.Errorf("remaining = %d, want %d unchanged — the repair carries no count and must "+
			"not write one; a zero here is the Edge's own number destroyed at every "+
			"carrier the repair touches", rt.RemainingUOPCached, before.RemainingUOPCached)
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Errorf("active bin = %v, want %d — the repair must not move the carrier pointer", rt.ActiveBinID, binID)
	}
}

// TestBinEpochRefresh_IgnoredWhenTheCarrierIsNotBoundHere: Core sends the
// repair to the station it believes holds the carrier. If this node is holding
// something else, the message is about a carrier that is not here and its stamp
// belongs to nothing at this slot.
func TestBinEpochRefresh_IgnoredWhenTheCarrierIsNotBoundHere(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, _ := boundNodeFixture(t, eng, "REFRESH-N2", 6002, 4)

	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{
		BinID:        6003, // a different carrier
		CoreNodeName: "REFRESH-N2",
		Epoch:        99,
	})

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 4 {
		t.Errorf("epoch = %d, want the original 4 — the repair named a carrier this node "+
			"is not holding, so its stamp went onto the wrong carrier's counts", rt.ActiveBinEpoch)
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 6002 {
		t.Errorf("active bin = %v, want 6002 — the repair must never rebind a slot", rt.ActiveBinID)
	}
}

// TestBinEpochRefresh_NeverWalksTheStampBackwards: the repair rides the same
// reordering channel as everything else, so it inherits the same rule.
func TestBinEpochRefresh_NeverWalksTheStampBackwards(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "REFRESH-N3", 6004, 9)

	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{
		BinID:        binID,
		CoreNodeName: "REFRESH-N3",
		Epoch:        4,
	})

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — a late repair carrying an older stamp overwrote a newer one", rt.ActiveBinEpoch)
	}
}

// TestBinEpochRefresh_RebindsNothing: the refresh is a stamp for the carrier
// it names, written only while that carrier is bound. The handler read A
// (bin 6005 at epoch 4); by the write a hand load bound B (6006 at 30), or A
// left. The refresh puts A back on neither seat, and B keeps its count and
// stamp. The control row is A still bound, which takes the new stamp.
func TestBinEpochRefresh_RebindsNothing(t *testing.T) {
	t.Parallel()
	const a, b = int64(6005), int64(6006)
	for _, c := range []struct {
		name      string
		change    func(t *testing.T, eng *Engine, nodeID int64)
		wantBin   int64 // 0: none
		wantEpoch int64
	}{
		{name: "control: A still bound", wantBin: a, wantEpoch: 9},
		{name: "a hand load bound B", wantBin: b, wantEpoch: 2, change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 2, 30), "a hand load binds B")
		}},
		{name: "A left", wantEpoch: 4, change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "A leaves")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng := newCoverageEngine(t)
			nodeID, _ := boundNodeFixture(t, eng, "REFRESH-RACE", a, 4)
			node, err := eng.db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the node")
			read := runtimeOf(t, eng, nodeID)
			if c.change != nil {
				c.change(t, eng, nodeID)
			}
			eng.adoptEpochRefresh(node, read, protocol.BinEpochRefresh{BinID: a, CoreNodeName: "REFRESH-RACE", Epoch: 9}, adoptRefresh)
			rt := runtimeOf(t, eng, nodeID)
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if bin != c.wantBin || rt.ActiveBinEpoch != c.wantEpoch {
				t.Errorf("the seat holds bin %d at epoch %d, want bin %d (0: none) at epoch %d",
					bin, rt.ActiveBinEpoch, c.wantBin, c.wantEpoch)
			}
		})
	}
}
