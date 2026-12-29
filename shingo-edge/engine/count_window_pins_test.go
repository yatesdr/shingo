package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// A PLC tick reads every node's runtime row once (counterDeltaRows) and takes
// countMu only to write. A release's count, a pickup's leave or an operator's
// count can land, each under countMu, between that read and the tick's lock.
// A tick that wrote the count it computed from the row it read would overwrite
// what landed in between and charge the tick to the bin it read. Each pin
// plays one such write into the window: the tick is handed the row as it was
// read before the write, as handleCounterDelta hands it.

// windowWorld is fenceFixture's seat (bin 4401 at epoch 3, count 25, the real
// accumulator, which holds no cart's ticks) and the row a tick read before
// anything else landed.
func windowWorld(t *testing.T, coreNode string) (*Engine, *processes.Node, *processes.RuntimeState, int64) {
	t.Helper()
	eng, nodeID, _, binID := fenceFixture(t, coreNode)
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	read, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "the row the tick read")
	return eng, node, read, binID
}

var windowClaim = &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: "PART-A"}

// windowTick is a stroke of delta at the node, as the walk hands it on.
func windowTick(node *processes.Node, delta int) tickScope {
	return tickScope{processID: node.ProcessID, delta: delta, source: "test"}
}

// windowLogged is what the node's draw rows logged with no cart of their part
// (drawnAt).
func windowLogged(t *testing.T, eng *Engine, node *processes.Node) int64 {
	t.Helper()
	return drawnAt(t, eng.db, node.ID)
}

// chargedToBin is what the station log's draw rows charged the bin, as Core's
// fold places them (stationlog's reapplied): a charged or strict draw on the
// cart, off for a consume seat (a draw is negative).
func chargedToBin(t *testing.T, eng *Engine, binID int64) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN json_extract(body, '$.in.role') = ?
			THEN -json_extract(body, '$.out.charge') ELSE json_extract(body, '$.out.charge') END), 0)
		FROM station_log WHERE kind = 'draw' AND era > 0 AND json_extract(body, '$.cart') = ?
		  AND json_extract(body, '$.out.kind') IN (?, ?)`,
		string(protocol.ClaimRoleConsume), binID, string(protocol.StrokeCharged), string(protocol.StrokeStrict)).Scan(&n),
		"the draws charged to the bin")
	return n
}

func TestCountWindow_AReleaseInTheWindowStands(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		declared   int
		wantCount  int
		wantLogged int64
		wantBin    int
	}{
		// Released empty: charged until the lift like any release, since a
		// cart being emptied is charged until the robot lifts it.
		{name: "released empty", declared: 0, wantCount: -3, wantLogged: 0, wantBin: -3},
		// A count release keeps charging the bin until the lift (R1), on top
		// of what the operator declared.
		{name: "released with 10", declared: 10, wantCount: 7, wantLogged: 0, wantBin: -3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, node, read, binID := windowWorld(t, "WIN-REL-"+c.name[:8])
			if _, ref := eng.writeReleaseCount(node, read, binID, c.declared, false, false); ref.ID == 0 {
				t.Fatal("control: the release's count did not land on the cart the tick read")
			}

			eng.handleConsumeTick(node, read, windowClaim, windowTick(node, 3))

			rt, err := eng.db.GetProcessNodeRuntime(node.ID)
			testutil.MustNoErr(t, err, "runtime")
			if rt.RemainingUOPCached != c.wantCount {
				t.Errorf("count %d, want %d: the release declared %d before the tick's write", rt.RemainingUOPCached, c.wantCount, c.declared)
			}
			if got := windowLogged(t, eng, node); rt.PendingUOPDelta != 0 || got != c.wantLogged {
				t.Errorf("hold %d, logged %d; want no hold, %d logged", rt.PendingUOPDelta, got, c.wantLogged)
			}
			if got := chargedToBin(t, eng, binID); got != c.wantBin {
				t.Errorf("charged to bin %d: %d, want %d", binID, got, c.wantBin)
			}
		})
	}
}

func TestCountWindow_APickupInTheWindowStands(t *testing.T) {
	t.Parallel()
	eng, node, read, binID := windowWorld(t, "WIN-PICKUP")
	left, err := eng.leaveSeat(node.ID, node.CoreNodeName, "pickup's leave", processes.Leave{BinID: &binID, PickupEpoch: 4})
	testutil.MustNoErr(t, err, "the pickup's leave")
	if !left {
		t.Fatalf("the pickup did not leave bin %d, the one bound", binID)
	}

	// Inside a count, as the poll strokes (inCountTx): outside one, the no-cart
	// arm writes its own draw row beside the walk's (logNoCart's word).
	testutil.MustNoErr(t, eng.inCountTx(func() error {
		eng.handleConsumeTick(node, read, windowClaim, windowTick(node, 2))
		return nil
	}), "the stroke's count")

	rt, err := eng.db.GetProcessNodeRuntime(node.ID)
	testutil.MustNoErr(t, err, "runtime")
	if rt.ActiveBinID != nil {
		t.Fatalf("the seat holds bin %d after the pickup", *rt.ActiveBinID)
	}
	if rt.RemainingUOPCached != 0 {
		t.Errorf("count %d on an empty seat, want 0: the leave zeroed it", rt.RemainingUOPCached)
	}
	if got := windowLogged(t, eng, node); rt.PendingUOPDelta != 0 || got != 2 {
		t.Errorf("hold %d, logged %d; want no hold and 2 logged: no cart stands there (decision 55)", rt.PendingUOPDelta, got)
	}
	if got := chargedToBin(t, eng, binID); got != 0 {
		t.Errorf("charged %d to bin %d, which had left; want 0", got, binID)
	}
}

func TestCountWindow_AnOperatorsCountInTheWindowStands(t *testing.T) {
	t.Parallel()
	eng, node, read, binID := windowWorld(t, "WIN-COUNT")
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: binID, CoreNodeName: node.CoreNodeName, NewRemaining: 12, Epoch: 3, Actor: "operator-under-test",
	})
	if got := runtimeCount(t, eng, node.ID); got != 12 {
		t.Fatalf("control: the operator's count wrote %d, want 12", got)
	}

	eng.handleConsumeTick(node, read, windowClaim, windowTick(node, 3))

	if got := runtimeCount(t, eng, node.ID); got != 9 {
		t.Errorf("count %d, want 9: the operator counted 12 before the tick's write, and the tick draws 3 from it", got)
	}
	if got := chargedToBin(t, eng, binID); got != -3 {
		t.Errorf("charged to bin %d: %d, want -3", binID, got)
	}
}

// TestCountWindow_AnUnchangedSeatIsOneWrite: a tick whose row is still the
// seat costs 3 statements, the pile read, the count write and the draw's log
// row. No re-read (a read per tick is a stop).
func TestCountWindow_AnUnchangedSeatIsOneWrite(t *testing.T) {
	t.Parallel()
	eng, counter := newCountingCoverageEngine(t)
	nodeID, _ := boundNodeFixture(t, eng, "WIN-COST", 4401, 3)
	eng.SetInventoryDeltaSink(uop.New(eng.db, eng.cfg.StationID(), eng.db, eng.db))
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	read, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "the row the tick read")

	counter.Reset()
	eng.handleConsumeTick(node, read, windowClaim, windowTick(node, 1))
	if n := counter.Count(); n != 3 {
		t.Errorf("an unchanged seat's tick ran %d statements, want 3 (the pile read, the count write, the draw row)", n)
	}
}
