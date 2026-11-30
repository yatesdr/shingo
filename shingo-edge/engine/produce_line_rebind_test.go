package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestSingleRobotSwap_ProduceLineRebindIsProcessed: the Edge half of the
// single_robot line rebind on a produce cell (TestSingleRobotSwap_LineRebindIsProcessed
// is the consume one). The step-7 placement is an intermediate dropoff, so its
// bind rides Core's landing (HandleBinLanded), and the carrier it places is an
// empty the press is about to fill, arriving with nothing remaining. It still
// binds, or the press stands unbound with an empty on it and SimMachineReady
// stops it on active_bin_id NULL.
//
// MUTATION: refuse a landing's bind when its count is <= 0; this fails and the
// consume twin does not.
func TestSingleRobotSwap_ProduceLineRebindIsProcessed(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, protocol.SwapModeSingleRobot)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")

	const filledBin, emptyBin = int64(8801), int64(8802)
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &[]int64{filledBin}[0]), "bind the filled carrier")
	eng := testEngine(t, db)

	// Step 4: the swap lifts the filled carrier off the press.
	testutil.MustNoErr(t, db.ClearProcessNodeActiveBinAndCount(nodeID), "unbind on the press pickup")

	// Step 7: the swap sets the fresh EMPTY carrier on the press.
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        emptyBin,
		CoreNodeName: node.CoreNodeName,
		Count:        0,
		Epoch:        3,
		PlacedSeq:    testPlacedSeq.Add(1),
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime after the placement")
	if rt.ActiveBinID == nil {
		t.Fatal("the produce press is UNBOUND after its line placement was announced — an empty carrier " +
			"is standing on it and the press has nothing to count into")
	}
	if *rt.ActiveBinID != emptyBin {
		t.Fatalf("press bound to bin %d, want the empty carrier %d", *rt.ActiveBinID, emptyBin)
	}
}
