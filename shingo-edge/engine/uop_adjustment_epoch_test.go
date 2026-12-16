package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestUOPAdjustment_CountCorrectionTakesTheEpochToo: clearing a bin for reuse
// on Core's admin screen sends neither Bound nor Released, a new count and a
// new epoch, and the Edge takes both. The epoch is safe to adopt here because
// it rides the count: the handler has established this bin is the one bound at
// this node, and the same message resets the count, so no old-life ticks are
// misapplied to the new life.
//
// Scar: the Edge kept the count of a clear-for-reuse and dropped its new epoch,
// so every delta it sent afterwards carried a stale stamp and Core discarded it:
// at Hopkinsville 19,245 counts dropped against 19,962 applied over 30 days, and
// on one day 3,200 dropped with none landing.
func TestUOPAdjustment_CountCorrectionTakesTheEpochToo(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-N1", 4242, 7)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: "EPOCH-N1",
		NewRemaining: 0,
		Epoch:        99, // Core cleared the bin: new life, new stamp
		Actor:        "admin-under-test",
	})

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.RemainingUOPCached != 0 {
		t.Errorf("remaining = %d, want 0 — the count half already worked and must keep working", rt.RemainingUOPCached)
	}
	if rt.ActiveBinEpoch != 99 {
		t.Errorf("epoch = %d, want 99 — Core sent the new stamp with the new count and the Edge kept the old one; "+
			"every delta after this carries a stale stamp and Core throws it away", rt.ActiveBinEpoch)
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Errorf("active bin = %v, want %d — taking the epoch must not unbind the carrier", rt.ActiveBinID, binID)
	}
}

// TestUOPAdjustment_OlderCoreKeepsItsEpoch: a Core that predates the epoch field
// sends zero. Adopting that would blank the stamp and make every subsequent
// delta look like it came from before the bin's first life.
func TestUOPAdjustment_OlderCoreKeepsItsEpoch(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-N2", 5150, 12)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: "EPOCH-N2",
		NewRemaining: 3,
		Epoch:        0, // older Core: says nothing about the epoch
		Actor:        "admin-under-test",
	})

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 12 {
		t.Errorf("epoch = %d, want the original 12 — a silent older Core must not blank the stamp", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != 3 {
		t.Errorf("remaining = %d, want 3 — the count still applies", rt.RemainingUOPCached)
	}
}

// TestUOPAdjustment_CoresCountBindsNothing: Core's count is for the carrier
// it names, and writing it binds nothing. The handler read A (bin 4401 at
// epoch 3, count 25); by the write the seat is empty, or holds B (bin 4402 at
// 40). The count lands on neither: the empty seat stays empty and B keeps its
// count, for a lifecycle count and a person's. The control row is A still
// bound, which takes the count and Core's stamp.
func TestUOPAdjustment_CoresCountBindsNothing(t *testing.T) {
	t.Parallel()
	const a, b = int64(4401), int64(4402)
	for _, c := range []struct {
		name      string
		actor     string
		change    func(t *testing.T, eng *Engine, nodeID int64)
		wantBin   int64 // 0: none
		wantCount int
	}{
		{name: "control: A still bound", actor: protocol.ActorCoreLifecycle, wantBin: a, wantCount: 9},
		{name: "control: A still bound, a person's", actor: "op", wantBin: a, wantCount: 9},
		{name: "the seat emptied", actor: protocol.ActorCoreLifecycle, change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "A leaves")
		}},
		{name: "the seat emptied, a person's", actor: "op", change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "A leaves")
		}},
		{name: "B bound", actor: protocol.ActorCoreLifecycle, wantBin: b, wantCount: 40, change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 1, 40), "B lands")
		}},
		{name: "B bound, a person's", actor: "op", wantBin: b, wantCount: 40, change: func(t *testing.T, eng *Engine, nodeID int64) {
			testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 1, 40), "B lands")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID, _, _ := fenceFixture(t, "CORE-COUNT")
			node, err := eng.db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the node")
			read := runtimeOf(t, eng, nodeID)
			if c.change != nil {
				c.change(t, eng, nodeID)
			}
			eng.writeCoreCount(node, read, protocol.UOPAdjustment{BinID: a, CoreNodeName: "CORE-COUNT", NewRemaining: 9, Epoch: 4, Actor: c.actor})
			rt := runtimeOf(t, eng, nodeID)
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if bin != c.wantBin || rt.RemainingUOPCached != c.wantCount {
				t.Errorf("the seat holds bin %d at %d, want bin %d (0: none) at %d", bin, rt.RemainingUOPCached, c.wantBin, c.wantCount)
			}
			if c.wantBin == a && rt.ActiveBinEpoch != 4 {
				t.Errorf("control: epoch %d, want Core's 4", rt.ActiveBinEpoch)
			}
		})
	}
}

// TestUOPAdjustment_AStagedBindDisplacesNoCart: a person's count binds the
// staged carrier it names into a seat the handler read as empty, and only
// while the seat is still empty. By the bind, B (bin 4402 at 40) has landed:
// B keeps its seat and count, and the bind reports it did not land. The
// control row is the seat still empty, which binds the counted carrier.
func TestUOPAdjustment_AStagedBindDisplacesNoCart(t *testing.T) {
	t.Parallel()
	const counted, b = int64(4403), int64(4402)
	for _, c := range []struct {
		name      string
		landB     bool
		wantBound bool
		wantBin   int64
		wantCount int
	}{
		{name: "control: the seat still empty", wantBound: true, wantBin: counted, wantCount: 9},
		{name: "B landed since the read", landB: true, wantBin: b, wantCount: 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID, _, _ := fenceFixture(t, "STAGED-BIND")
			node, err := eng.db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the node")
			testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "the seat empties")
			read := runtimeOf(t, eng, nodeID)
			if c.landB {
				testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 1, 40), "B lands")
			}
			bound, err := eng.bindStagedByCount(node, read, protocol.UOPAdjustment{
				BinID: counted, CoreNodeName: "STAGED-BIND", NewRemaining: 9, Epoch: 2, Actor: "op"})
			testutil.MustNoErr(t, err, "the staged bind")
			rt := runtimeOf(t, eng, nodeID)
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if bound != c.wantBound || bin != c.wantBin || rt.RemainingUOPCached != c.wantCount {
				t.Errorf("bound=%t, the seat holds bin %d at %d; want bound=%t, bin %d at %d",
					bound, bin, rt.RemainingUOPCached, c.wantBound, c.wantBin, c.wantCount)
			}
		})
	}
}

// boundNodeFixture creates a process node with a bin bound at a known epoch, so
// a test can watch what an adjustment does to it. Returns the node id.
func boundNodeFixture(t *testing.T, eng *Engine, coreNode string, binID, epoch int64) (int64, int64) {
	t.Helper()
	procID, err := eng.db.CreateProcess("EPOCH-PROC-"+coreNode, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	seedWindowNodes(t, eng.db, "EPOCH-SEED-"+coreNode, []string{coreNode})
	_ = procID
	n, err := eng.db.GetProcessNodeByCoreNodeName(coreNode)
	if err != nil || n == nil {
		t.Fatalf("resolve seeded node %s: %v", coreNode, err)
	}
	rt, err := eng.db.EnsureProcessNodeRuntime(n.ID)
	if err != nil || rt == nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	b := binID
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(n.ID, rt.ActiveClaimID, &b, epoch, 25), "bind bin at epoch")
	return n.ID, binID
}
