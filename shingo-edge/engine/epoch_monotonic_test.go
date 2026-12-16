package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// The Edge's active_bin_epoch is a copy of Core's bins.delta_epoch, and
// messages do not arrive in the order Core sent them: the outbox drainer
// publishes in id order, but a failed message stays pending while the rows
// behind it go in the same pass, so it arrives after them, and a stamp that
// walked back would make Core discard every count the Edge reports after as
// stale. The rule: for the same bin the epoch goes forward only. When the bin
// at the slot changes, any epoch binds: each bin owns its generation counter,
// so bin B at 4 is not older than bin A at 9, it is unrelated.

func TestActiveBinEpoch_NeverGoesBackwardForTheSameBin(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-MONO-1", 7001, 9)

	// The same bin, an older stamp — a reordered retry off the drainer.
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(node, nil, binPtr(binID), 4, 25), "write delivered bin at the older epoch")

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — an out-of-order message walked the stamp backwards; "+
			"every delta reported after this carries a stale stamp and Core throws it away", rt.ActiveBinEpoch)
	}
}

func TestActiveBinEpoch_ADifferentBinBindsAtAnyEpoch(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, _ := boundNodeFixture(t, eng, "EPOCH-MONO-2", 7002, 9)

	// A different carrier arrives at the same slot, early in its own life.
	const otherBin = int64(7003)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(node, nil, binPtr(otherBin), 4, 25), "write the arriving bin")

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 4 {
		t.Errorf("epoch = %d, want 4 — the guard is over-strict: it compared a new bin's "+
			"generation against the departed bin's and refused it, so the arriving carrier "+
			"reports under a stamp that was never its own", rt.ActiveBinEpoch)
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != otherBin {
		t.Errorf("active bin = %v, want %d", rt.ActiveBinID, otherBin)
	}
}

// TestActiveBinEpoch_ZeroIsSimplyNotGreater is the fold: the handler's
// "adj.Epoch > 0" special case (an older Core that sends no epoch must not
// blank the stamp) is not a special case at all once the column only moves
// forward. Zero loses the comparison like any other older value.
func TestActiveBinEpoch_ZeroIsSimplyNotGreater(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-MONO-3", 7004, 12)

	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(node, nil, &binID, 0, 3), "write with a silent older Core's zero epoch")

	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 12 {
		t.Errorf("epoch = %d, want 12 — a silent older Core blanked the stamp", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != 3 {
		t.Errorf("remaining = %d, want 3 — refusing the older stamp must not refuse the count", rt.RemainingUOPCached)
	}
}

// ── HandleUOPAdjustment, site by site ─────────────────────────────────────
//
// UOPAdjustment and BinEpochRefresh are NoExpiry, so an announcement can
// arrive hours late, behind newer ones, and no write either handler reaches
// may walk a carrier's stamp backward. Each HandleUOPAdjustment branch that
// writes an epoch has its case here: the bind of a staged carrier into an empty
// slot and the count correction of the carrier already bound write through
// epochAssignOnBind, so for the same bound bin the stamp only moves forward.
// The empty-slot bind has no bound bin to compare with; its pins are below.

// adjustmentEpoch applies adj and returns the node's runtime afterwards.
func adjustmentEpoch(t *testing.T, eng *Engine, node int64, adj protocol.UOPAdjustment) *processes.RuntimeState {
	t.Helper()
	eng.HandleUOPAdjustment(adj)
	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	return rt
}

// TestUOPAdjustmentEpoch_BoundSiteNeverGoesBackward: an older Core's landing
// (the Bound adjustment) names a bin already bound here at a newer
// generation, bound through the landing verb: the stamp does not walk back,
// and a landing of an older load keeps the seat's count, though its placement
// stamp is above the seat's told stamp (processes.LandingBind.Told).
func TestUOPAdjustmentEpoch_BoundSiteNeverGoesBackward(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-SITE-BOUND", 7101, 9)

	eng.HandleBinLanded(protocol.BinLanded{
		BinID: binID, CoreNodeName: "EPOCH-SITE-BOUND", Count: 11, Epoch: 4, PlacedSeq: testPlacedSeq.Add(1),
	})
	rt, err := eng.db.GetProcessNodeRuntime(node)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — a late landing walked the stamp backward", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != 25 {
		t.Errorf("remaining = %d, want 25 — a landing for the bin already bound at a newer generation "+
			"keeps the seat's count (H.4)", rt.RemainingUOPCached)
	}
}

// TestUOPAdjustmentEpoch_CorrectionSiteNeverGoesBackward: the count correction
// of the bin bound here (neither Bound nor Released), carrying an older stamp.
func TestUOPAdjustmentEpoch_CorrectionSiteNeverGoesBackward(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-SITE-CORR", 7102, 9)

	rt := adjustmentEpoch(t, eng, node, protocol.UOPAdjustment{
		BinID: binID, CoreNodeName: "EPOCH-SITE-CORR", NewRemaining: 11, Epoch: 4,
		Actor: "admin-under-test",
	})
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — a late correction walked the stamp backward", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != 11 {
		t.Errorf("remaining = %d, want 11 — the guard is on the stamp, the count still lands", rt.RemainingUOPCached)
	}
}

// departedSlotFixture binds bin X at epoch 4, moves it on to epoch 5 (Core
// cleared it for reuse and the station adopted the new stamp), then empties the
// slot the way Core's admin Move does (a Released adjustment). The slot's
// active_bin_epoch still reads 5 afterwards, but the row no longer says whose
// 5 it is.
func departedSlotFixture(t *testing.T, eng *Engine, coreNode string, binID int64) int64 {
	t.Helper()
	node, _ := boundNodeFixture(t, eng, coreNode, binID, 4)
	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: binID, CoreNodeName: coreNode, Epoch: 5})
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: binID, CoreNodeName: coreNode, Released: true, Epoch: 5, Actor: "admin-under-test",
	})
	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinID != nil || rt.ActiveBinEpoch != 5 {
		t.Fatalf("fixture: active bin = %v epoch = %d, want an empty slot whose stamp still reads 5",
			rt.ActiveBinID, rt.ActiveBinEpoch)
	}
	return node
}

// TestEmptySlotBind_RefusesADepartedCarriersOldStamp is the empty-slot guard.
// Bin X was bound at 4, moved on to 5, then left the slot. A late correction
// for X at 4 does not rebind the carrier that left or stamp it with a
// generation that has ended: the slot remembers X at 5 from the statement that
// emptied it, and the bind is refused, the slot empty, its stamp and its
// blanked count unchanged.
func TestEmptySlotBind_RefusesADepartedCarriersOldStamp(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	const binX = int64(7103)
	node := departedSlotFixture(t, eng, "EPOCH-SITE-EMPTY", binX)

	rt := adjustmentEpoch(t, eng, node, protocol.UOPAdjustment{
		BinID: binX, CoreNodeName: "EPOCH-SITE-EMPTY", NewRemaining: 11, Epoch: 4,
		Actor: "admin-under-test",
	})
	if rt.ActiveBinID != nil {
		t.Fatalf("active bin = %d, want none — a late correction rebound a carrier that left", *rt.ActiveBinID)
	}
	if rt.ActiveBinEpoch != 5 {
		t.Errorf("epoch = %d, want 5 — the refused bind moved the stamp", rt.ActiveBinEpoch)
	}
	if rt.RemainingUOPCached != 0 {
		t.Errorf("remaining = %d, want 0 — the refused bind wrote its count", rt.RemainingUOPCached)
	}
}

// TestEmptySlotBind_ADifferentCarrierBindsAtItsOwnStamp: the empty-slot bind
// is a real repair for a staged carrier the Edge never bound. A different bin
// binds at its own stamp however old the departed bin's was. Green before and
// after the guard.
func TestEmptySlotBind_ADifferentCarrierBindsAtItsOwnStamp(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node := departedSlotFixture(t, eng, "EPOCH-SITE-OTHER", 7105)

	const binY = int64(7106)
	rt := adjustmentEpoch(t, eng, node, protocol.UOPAdjustment{
		BinID: binY, CoreNodeName: "EPOCH-SITE-OTHER", NewRemaining: 11, Epoch: 2,
		Actor: "admin-under-test",
	})
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binY || rt.ActiveBinEpoch != 2 {
		t.Errorf("active bin = %v epoch = %d, want %d at 2", rt.ActiveBinID, rt.ActiveBinEpoch, binY)
	}
}

// TestEmptySlotBind_TheCarrierThatLeftIsNotBoundAtTheStampItLeftAt: the
// carrier Core said left (its Released, at 5), counted at the stamp it left
// at, is not bound again: the count was made in the stay the Released ended
// (a copy redelivered after it, a late correction). Counted at a newer stamp,
// Core's count for the cart's next life, it binds.
func TestEmptySlotBind_TheCarrierThatLeftIsNotBoundAtTheStampItLeftAt(t *testing.T) {
	t.Parallel()
	const binX = int64(7107)
	for _, tc := range []struct {
		epoch int64
		bound bool
	}{{5, false}, {6, true}} {
		eng := newCoverageEngine(t)
		node := departedSlotFixture(t, eng, "EPOCH-SITE-SAME", binX)
		rt := adjustmentEpoch(t, eng, node, protocol.UOPAdjustment{
			BinID: binX, CoreNodeName: "EPOCH-SITE-SAME", NewRemaining: 11, Epoch: tc.epoch,
			Actor: "admin-under-test",
		})
		switch {
		case tc.bound && (rt.ActiveBinID == nil || *rt.ActiveBinID != binX || rt.ActiveBinEpoch != tc.epoch):
			t.Errorf("a count at %d: active bin = %s epoch = %d, want %d at %d", tc.epoch, binIDText(rt.ActiveBinID),
				rt.ActiveBinEpoch, binX, tc.epoch)
		case !tc.bound && (rt.ActiveBinID != nil || rt.RemainingUOPCached != 0):
			t.Errorf("a count at %d, the stamp the cart left at: active bin = %s at %d, want none: the count "+
				"re-bound a cart Core said left", tc.epoch, binIDText(rt.ActiveBinID), rt.RemainingUOPCached)
		}
	}
}

// TestBinEpochRefreshEpoch_NeverGoesBackward: the other announcement S5 makes
// NoExpiry. A refresh that lost a race to a newer stamp leaves the newer one.
func TestBinEpochRefreshEpoch_NeverGoesBackward(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	node, binID := boundNodeFixture(t, eng, "EPOCH-SITE-REFRESH", 7104, 9)

	eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: binID, CoreNodeName: "EPOCH-SITE-REFRESH", Epoch: 4})
	rt, err := eng.db.GetProcessNodeRuntime(node)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("epoch = %d, want 9 — a late refresh walked the stamp backward", rt.ActiveBinEpoch)
	}
}
