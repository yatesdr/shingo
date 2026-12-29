package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

func TestHandleUOPAdjustment_ValidUpdate(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_001",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	binID := int64(42)
	db.UpdateProcessNodeUOP(nodeID, 500)
	db.SetProcessNodeRuntimeWithBin(nodeID, nil, &binID, 500)

	eng := testEngine(t, db)
	var received bool
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(UOPAdjustedEvent); ok {
			received = true
		}
	}, EventUOPAdjusted)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: "ALN_001",
		NewRemaining: 800,
		Actor:        "admin",
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.RemainingUOPCached != 800 {
		t.Errorf("RemainingUOPCached = %d, want 800", rt.RemainingUOPCached)
	}
	if !received {
		t.Error("expected EventUOPAdjusted to be emitted")
	}
}

func TestHandleUOPAdjustment_MismatchedBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_002",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	activeBinID := int64(42)
	wrongBinID := int64(99)
	db.UpdateProcessNodeUOP(nodeID, 500)
	db.SetProcessNodeRuntimeWithBin(nodeID, nil, &activeBinID, 500)

	eng := testEngine(t, db)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        wrongBinID,
		CoreNodeName: "ALN_002",
		NewRemaining: 800,
		Actor:        "admin",
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.RemainingUOPCached != 500 {
		t.Errorf("RemainingUOPCached = %d, want 500 (unchanged)", rt.RemainingUOPCached)
	}
}

func TestHandleUOPAdjustment_UnknownNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	var received bool
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(UOPAdjustedEvent); ok {
			received = true
		}
	}, EventUOPAdjusted)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        1,
		CoreNodeName: "NOEXIST",
		NewRemaining: 800,
		Actor:        "admin",
	})

	if received {
		t.Error("expected no EventUOPAdjusted for unknown node")
	}
}

// TestHandleUOPAdjustment_ReleasedClearsActiveBin pins the move-release path:
// a Released adjustment (Core moved the bin off this node) must clear the
// node's active_bin_id so its PLC ticks stop counting down a departed bin.
func TestHandleUOPAdjustment_ReleasedClearsActiveBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_003",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err = db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	binID := int64(42)
	db.UpdateProcessNodeUOP(nodeID, 500)
	db.SetProcessNodeRuntimeWithBin(nodeID, nil, &binID, 500)

	eng := testEngine(t, db)
	var received bool
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(UOPAdjustedEvent); ok {
			received = true
		}
	}, EventUOPAdjusted)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: "ALN_003",
		Released:     true,
		Actor:        "admin",
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID != nil {
		t.Errorf("ActiveBinID = %v, want nil (bin moved away → released)", rt.ActiveBinID)
	}
	// P2-C5: release also blanks the cached count so the operator tile does not
	// show a dead number for the now-empty slot.
	if rt.RemainingUOPCached != 0 {
		t.Errorf("RemainingUOPCached = %d, want 0 (tile blanked on release, not left at the stale 500)", rt.RemainingUOPCached)
	}
	if !received {
		t.Error("expected EventUOPAdjusted (screen refresh) on release")
	}
}

// TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain: the
// carrier landed on the seat at placement stamp 70. A Released carrying a
// stamp older than that is a move that ended an earlier stay, delivered late,
// after the carrier came back: the seat keeps the carrier and its count. A
// Released at a newer stamp is the move that ends this stay and clears it,
// and one with no stamp (an older Core) clears as it always did. The refusal
// is the clear's own WHERE, so the Released costs what it did
// (TestEmptySlotGuard_CostsNoStatement).
func TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		stamp    int64
		clearsIt bool
	}{
		{"a move before the landing, late", 60, false},
		{"the move that ends the stay", 80, true},
		{"an older Core's, with no stamp", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			_, nodeID, _, _ := emptySeat(t, eng, "RLS", "PART-RLS", 100)
			const bin = int64(8901)
			eng.HandleBinLanded(protocol.BinLanded{BinID: bin, CoreNodeName: "RLS-NODE", Count: 40, Epoch: 3,
				PayloadCode: "PART-RLS", PayloadKnown: true, PlacedSeq: 70})
			if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID == nil || *rt.ActiveBinID != bin {
				t.Fatalf("the landing bound %v, want bin %d", rt.ActiveBinID, bin)
			}

			eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: bin, CoreNodeName: "RLS-NODE", Released: true,
				PlacedSeq: tc.stamp, Actor: protocol.AuditActorUI})

			rt := runtimeOf(t, eng, nodeID)
			switch {
			case tc.clearsIt && rt.ActiveBinID != nil:
				t.Errorf("a Released at stamp %d left bin %v bound at 40: the move ended the stay landed at 70",
					tc.stamp, rt.ActiveBinID)
			case !tc.clearsIt && (rt.ActiveBinID == nil || *rt.ActiveBinID != bin || rt.RemainingUOPCached != 40):
				t.Errorf("a Released at stamp %d left the seat bound to %v at %d, want bin %d at 40: "+
					"the carrier landed again at 70, after that move", tc.stamp, rt.ActiveBinID, rt.RemainingUOPCached, bin)
			}
		})
	}
}

// TestHandleUOPAdjustment_ALateReleasedSaysTheCartIsStillSeated: a Released
// whose stay ended before the cart landed again leaves the seat as it stands
// and says so in the refused-write line, naming the cart still seated. It used
// to say the bin was no longer bound, which the seat it left contradicted.
func TestHandleUOPAdjustment_ALateReleasedSaysTheCartIsStillSeated(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)
	emptySeat(t, eng, "RLSAY", "PART-RLS", 100)
	const bin = int64(8902)
	eng.HandleBinLanded(protocol.BinLanded{BinID: bin, CoreNodeName: "RLSAY-NODE", Count: 40, Epoch: 3,
		PayloadCode: "PART-RLS", PayloadKnown: true, PlacedSeq: 70})
	buf := captureLog(t)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: bin, CoreNodeName: "RLSAY-NODE", Released: true,
		PlacedSeq: 60, Actor: protocol.AuditActorUI})
	got := buf.String()
	want := "cart write refused: a named cart's leave at node RLSAY-NODE was for bin 8902 placed at or before 60; " +
		"the seat holds bin 8902 epoch 3"
	if !strings.Contains(got, want) || strings.Contains(got, "no longer bound") {
		t.Errorf("the late Released logged %q, want a line containing %q and none saying the bin is no longer bound", got, want)
	}
}

// TestHandleUOPAdjustment_StagedUnboundBinBindsOnCorrection pins P2-C5: a count
// correction addressed to a node with NO bin bound binds the named bin with the
// corrected value (via the Bound=true machinery) instead of throwing the
// correction away as stale. This is the front door that repairs the SNF3
// detachment — a delivered bin that never bound, whose tile stranded.
func TestHandleUOPAdjustment_StagedUnboundBinBindsOnCorrection(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_006",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err = db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	// No bin bound — the staged-but-unbound state (active_bin_id nil).

	eng := testEngine(t, db)
	var received bool
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(UOPAdjustedEvent); ok {
			received = true
		}
	}, EventUOPAdjusted)

	const binID int64 = 24 // CARRIER-0024 analog
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: "ALN_006",
		NewRemaining: 150,
		Epoch:        5,
		// The value Core sends, and the field that decides whether the bind below
		// happens: every human Core door resolves through www.resolveActor, which
		// substitutes AuditActorUI. The sibling tests keep "admin": their branches
		// are chosen before the actor is consulted, so the string is scenery there.
		Actor: protocol.AuditActorUI,
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Errorf("ActiveBinID = %v, want %d (staged bin bound by the correction)", rt.ActiveBinID, binID)
	}
	if rt.RemainingUOPCached != 150 {
		t.Errorf("RemainingUOPCached = %d, want 150 (bound at the corrected value)", rt.RemainingUOPCached)
	}
	if rt.ActiveBinEpoch != 5 {
		t.Errorf("ActiveBinEpoch = %d, want 5 (bind seeds the epoch so resumed deltas are not dropped)", rt.ActiveBinEpoch)
	}
	if !received {
		t.Error("expected EventUOPAdjusted (screen refresh) on staged-bin bind")
	}
}

// TestHandleUOPAdjustment_CorrectionForBinBoundElsewhereRejected pins the other
// half of P2-C5: a correction naming a bin that a DIFFERENT bin already occupies
// at that node is still rejected — Edge never evicts the bin physically present.
func TestHandleUOPAdjustment_CorrectionForBinBoundElsewhereRejected(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_007",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err = db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	presentBin := int64(70)
	db.UpdateProcessNodeUOP(nodeID, 300)
	db.SetProcessNodeRuntimeWithBin(nodeID, nil, &presentBin, 300)

	eng := testEngine(t, db)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID:        99, // a bin NOT at this node
		CoreNodeName: "ALN_007",
		NewRemaining: 150,
		Epoch:        5,
		Actor:        "admin",
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != presentBin {
		t.Errorf("ActiveBinID = %v, want %d (present bin must not be evicted)", rt.ActiveBinID, presentBin)
	}
	if rt.RemainingUOPCached != 300 {
		t.Errorf("RemainingUOPCached = %d, want 300 (unchanged — correction was for a bin bound elsewhere)", rt.RemainingUOPCached)
	}
}

// TestHandleUOPAdjustment_BoundSetsActiveBin pins the move-bind path: a Bound
// adjustment (Core moved the bin ONTO this node) must bind the node's
// active_bin_id, epoch, and cached UOP so its PLC ticks resume counting the
// arrived bin — even when the destination was previously blank.
func TestHandleUOPAdjustment_BoundSetsActiveBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_004",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err = db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	// Destination starts blank — no active bin (the fork-truck-recovered node).

	eng := testEngine(t, db)
	var received bool
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(UOPAdjustedEvent); ok {
			received = true
		}
	}, EventUOPAdjusted)

	binID := int64(77)
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        binID,
		CoreNodeName: "ALN_004",
		Count:        640,
		Epoch:        9,
		PlacedSeq:    testPlacedSeq.Add(1),
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		t.Errorf("ActiveBinID = %v, want %d (bin moved in → bound)", rt.ActiveBinID, binID)
	}
	if rt.RemainingUOPCached != 640 {
		t.Errorf("RemainingUOPCached = %d, want 640", rt.RemainingUOPCached)
	}
	if rt.ActiveBinEpoch != 9 {
		t.Errorf("ActiveBinEpoch = %d, want 9", rt.ActiveBinEpoch)
	}
	if !received {
		t.Error("expected EventUOPAdjusted (screen refresh) on bind")
	}
}

// TestHandleUOPAdjustment_BoundOverwritesStaleBin pins the unconditional-bind
// decision: Core's Move guarantees the destination held no other bin, so a
// Bound adjustment overwrites any stale active_bin_id rather than bailing the
// way the count-update / release paths do on a bin mismatch.
func TestHandleUOPAdjustment_BoundOverwritesStaleBin(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_005",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err = db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	staleBinID := int64(11)
	db.UpdateProcessNodeUOP(nodeID, 100)
	db.SetProcessNodeRuntimeWithBin(nodeID, nil, &staleBinID, 100)

	eng := testEngine(t, db)
	movedBinID := int64(22)
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        movedBinID,
		CoreNodeName: "ALN_005",
		Count:        480,
		Epoch:        3,
		PlacedSeq:    testPlacedSeq.Add(1),
	})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != movedBinID {
		t.Errorf("ActiveBinID = %v, want %d (bind overwrites stale pointer)", rt.ActiveBinID, movedBinID)
	}
	if rt.RemainingUOPCached != 480 {
		t.Errorf("RemainingUOPCached = %d, want 480", rt.RemainingUOPCached)
	}
}
