package engine

import (
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_drain_state_test.go: what the runtime can honestly say about the
// bin at a press position. A press whose counter tag is not wired reads
// RemainingUOPCached == 0 for ever; asked as a bool, "is the bin drained"
// would answer yes at every position, and the planner would read a full bin
// of the incoming part there as spent (holdsTheIncomingPart) and swap it. So
// the predicate tells "the counter says zero" from "there is no counter"
// itself, and the zero DrainState is the unknown one.

func seedDrainStateProcess(t *testing.T, db *store.DB, plcName, tagName string, counterEnabled bool) (processID, nodeID, claimID int64) {
	t.Helper()
	var err error
	processID, err = db.CreateProcess("DRAIN-PROC", "", plcName, tagName, counterEnabled)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PLN_01", Code: "pln", Name: "PLN 01", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("DRAIN-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PLN_01", Role: "produce", SwapMode: "two_robot_press_index",
		PayloadCode: "PART-A", InboundSource: "SMN", OutboundDestination: "SMN", PairedCoreNode: "PLN_02",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	db.EnsureProcessNodeRuntime(nodeID)
	return processID, nodeID, claimID
}

func TestBinDrainState_UnwiredCounterIsUnknownNotDrained(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	// No PLC name, no tag: nothing polls this press, so RemainingUOPCached is
	// 0 because it has never been anything else.
	processID, nodeID, claimID := seedDrainStateProcess(t, db, "", "", false)
	bin := int64(1)
	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 0)

	eng := testEngine(t, db)
	if got := eng.binDrainedAtCoreNode(processID)("PLN_01"); got != DrainUnknown {
		t.Errorf("drain state at an unwired press = %v, want unknown — a counter that was never wired is not a counter reading zero", got)
	}
	// A NodeState built without a reading must not say drained either.
	var zero DrainState
	if zero != DrainUnknown {
		t.Errorf("the zero DrainState is %v, want DrainUnknown — an unset answer must never read as drained", zero)
	}
}

func TestBinDrainState_CounterEnabledButNoTagIsUnknown(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	// The checkbox is on, but there is no tag behind it. syncPrimaryPoint
	// creates no reporting point in this state, so nothing polls.
	processID, nodeID, claimID := seedDrainStateProcess(t, db, "PLC-1", "", true)
	bin := int64(1)
	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 0)

	eng := testEngine(t, db)
	if got := eng.binDrainedAtCoreNode(processID)("PLN_01"); got != DrainUnknown {
		t.Errorf("drain state with a half-configured counter = %v, want unknown", got)
	}
}

func TestBinDrainState_WiredCounterAnswersDrainedAndNotDrained(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, claimID := seedDrainStateProcess(t, db, "PLC-1", "TAG-1", true)
	eng := testEngine(t, db)
	bin := int64(1)

	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 0)
	if got := eng.binDrainedAtCoreNode(processID)("PLN_01"); got != Drained {
		t.Errorf("wired counter reading 0 = %v, want drained", got)
	}

	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 5)
	if got := eng.binDrainedAtCoreNode(processID)("PLN_01"); got != NotDrained {
		t.Errorf("wired counter reading 5 = %v, want not drained", got)
	}
}

func TestBinDrainState_NoBinBoundIsUnknown(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, claimID := seedDrainStateProcess(t, db, "PLC-1", "TAG-1", true)
	// Counter wired and reading zero, but no bin at the position: there is no
	// bin whose drain state could be reported, and reusing what is not there
	// is not a shortcut.
	db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, nil, 0)

	eng := testEngine(t, db)
	if got := eng.binDrainedAtCoreNode(processID)("PLN_01"); got != DrainUnknown {
		t.Errorf("drain state with no bin bound = %v, want unknown", got)
	}
}

func TestBinDrainState_UnknownNodeIsUnknown(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _ := seedDrainStateProcess(t, db, "PLC-1", "TAG-1", true)
	eng := testEngine(t, db)
	if got := eng.binDrainedAtCoreNode(processID)("NOT-A-NODE"); got != DrainUnknown {
		t.Errorf("drain state at a node with no process_nodes row = %v, want unknown", got)
	}
}
