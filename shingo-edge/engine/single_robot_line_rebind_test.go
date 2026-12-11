package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestSingleRobotSwap_LineRebindIsProcessed is the Edge half of the rebind:
// Core announces a single_robot consume swap's line-dropoff
// (TestSingleRobotSwap_LineDropoffAnnouncesTheRebind on the Core side) as a
// landing, and the Edge binds it. The line is bound to the spent carrier, the
// swap's step-4 pickup lifts it and the Edge unbinds by bin identity, and the
// step-7 placement rebinds; without it the node stays unbound with nothing to
// re-ask, and SimMachineReady stops the cell on active_bin_id NULL with a full
// carrier standing on it (the WELD-2 freeze).
func TestSingleRobotSwap_LineRebindIsProcessed(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "SR-REBIND", PayloadCode: "PART-SR", UOPCapacity: 100, InitialUOP: 40,
	})
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")

	const spentBin, freshBin = int64(7701), int64(7702)

	// Bound to the spent carrier, mid-life.
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &[]int64{spentBin}[0]), "bind spent carrier")
	testutil.MustNoErr(t, db.UpdateProcessNodeUOP(nodeID, 12), "seed remaining")

	eng := testEngine(t, db)

	// ── STEP 4: the swap lifts the spent carrier off the line ──────────────
	// Edge clears active_bin_id by BIN IDENTITY. Driven through the store call
	// the handler uses, so the test does not depend on order plumbing that is
	// not the subject here.
	testutil.MustNoErr(t, db.ClearProcessNodeActiveBinAndCount(nodeID), "step 4: unbind on line pickup")

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime after the lift")
	if rt.ActiveBinID != nil {
		t.Fatalf("precondition: node still bound to %v after its carrier was lifted", rt.ActiveBinID)
	}

	// ── STEP 7: the swap places the fresh carrier ──────────────────────────
	// Exactly the announcement Core puts on the wire from
	// handleStoreBlockCompleted: Bound, the fresh bin, the line node, the bin's
	// remaining and epoch. No Actor — the broadcast carries none.
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        freshBin,
		CoreNodeName: node.CoreNodeName,
		Count:        100,
		Epoch:        7,
		PlacedSeq:    testPlacedSeq.Add(1),
	})

	rt, err = db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime after the placement")
	if rt.ActiveBinID == nil {
		t.Fatal("THE NODE IS STILL UNBOUND after its line placement was announced.\n" +
			"This is WELD-2: a full carrier standing on the node, active_bin_id NULL, " +
			"SimMachineReady stopping the cell, and no releaser — nothing re-asks a bind.")
	}
	if *rt.ActiveBinID != freshBin {
		t.Fatalf("node bound to bin %d, want the fresh carrier %d", *rt.ActiveBinID, freshBin)
	}
	if rt.RemainingUOPCached <= 0 {
		t.Errorf("remaining_uop_cached = %d, want > 0 — a consume node with nothing left to "+
			"consume is the SECOND reason SimMachineReady stops a cell, so a rebind that "+
			"restores the pointer and not the count trades one stall for another",
			rt.RemainingUOPCached)
	}
}
