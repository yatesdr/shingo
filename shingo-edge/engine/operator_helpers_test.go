package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// TestFindActiveClaim_AddNodeChangeoverFallback: a node a changeover adds
// (1-node to 2-node topology) has no claim on the active (from) style, so the
// claim lookup consults TargetStyleID when the ActiveStyleID lookup returns
// nothing for a node in an active changeover; other flows are unaffected.
//
// Scar: requestedClaimAtNode returned nil there, and every downstream handler
// (delivered, manual_swap completion, counter delta, status changed) silently
// short-circuited: the bin reached the new node with the right UOP at Core
// while the HMI showed 0.
func TestFindActiveClaim_AddNodeChangeoverFallback(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, err := db.CreateProcess("ADD-PROC", "add-node test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	fromStyleID, err := db.CreateStyle("ADD-FROM", "from-style", processID)
	testutil.MustNoErr(t, err, "create from-style")
	toStyleID, err := db.CreateStyle("ADD-TO", "to-style", processID)
	testutil.MustNoErr(t, err, "create to-style")

	// Mid-changeover: active=from, target=to.
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "set active=from")
	testutil.MustNoErr(t, db.SetTargetStyle(processID, &toStyleID), "set target=to")

	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "ADD-NEW-NODE",
		Code:         "AN1",
		Name:         "Added node",
		Sequence:     2,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create node")
	// Claim exists ONLY on to-style — mirrors the add-node topology
	// where the new node didn't exist under from-style.
	toClaimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             toStyleID,
		CoreNodeName:        "ADD-NEW-NODE",
		Role:                protocol.ClaimRoleConsume,
		SwapMode:            protocol.SwapModeSingleRobot,
		InboundStaging:      "STG-IN",
		OutboundStaging:     "STG-OUT",
		OutboundDestination: "STG-DEST",
		PayloadCode:         "PART-ADD",
		UOPCapacity:         3600,
		InboundSource:       "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert to-style claim")

	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")

	got := requestedClaimAtNode(db, node)
	if got == nil {
		t.Fatal("requestedClaimAtNode returned nil for add-node during changeover — handlers like handleNodeOrderDelivered would short-circuit and leave runtime.remaining_uop_cached at 0")
	}
	if got.ID != toClaimID {
		t.Errorf("requestedClaimAtNode returned claim %d, want to-style claim %d", got.ID, toClaimID)
	}
}

// TestFindActiveClaim_PrefersActiveOverTarget pins that the fallback
// only fires when the active-style lookup returns nil — never preempts
// an existing active-style claim. Existing-node flows during a
// changeover (where both styles claim the same node, but the from-style
// is the one that should govern until cutover) MUST keep returning
// the from-style claim.
func TestFindActiveClaim_PrefersActiveOverTarget(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _ := db.CreateProcess("PREF-PROC", "prefer-active test", "", "", false)
	fromStyleID, _ := db.CreateStyle("PREF-FROM", "from", processID)
	toStyleID, _ := db.CreateStyle("PREF-TO", "to", processID)
	db.SetActiveStyle(processID, &fromStyleID)
	db.SetTargetStyle(processID, &toStyleID)

	nodeID, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "PREF-NODE",
		Code:         "PR1",
		Name:         "existing node",
		Sequence:     1,
		Enabled:      true,
	})
	fromClaimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "PREF-NODE", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PART-OLD", UOPCapacity: 100, InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", InboundSource: "STG-SRC", OutboundDestination: "STG-DEST",
	})
	testutil.MustNoErr(t, err, "from-style claim")
	toClaimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "PREF-NODE", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PART-NEW", UOPCapacity: 200, InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", InboundSource: "STG-SRC", OutboundDestination: "STG-DEST",
	})
	testutil.MustNoErr(t, err, "to-style claim")

	node, _ := db.GetProcessNode(nodeID)
	got := requestedClaimAtNode(db, node)
	if got == nil {
		t.Fatal("requestedClaimAtNode returned nil despite from-style claim existing")
	}
	if got.ID != fromClaimID {
		t.Errorf("requestedClaimAtNode returned claim %d (want from-style %d, to-style is %d) — fallback must NOT preempt active-style claim",
			got.ID, fromClaimID, toClaimID)
	}
}

// drawn is the bin a tile of the node draws, as its page sends it with a press:
// the one standing there, else, at a line, its seat's.
func drawn(e *Engine, nodeID int64) ordermgr.SeenBin {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return ordermgr.SeenBin{}
	}
	if row, ok := e.copies.BinsRow(node.CoreNodeName); ok && row.Occupied {
		return ordermgr.SeenBin{ID: row.BinID, Epoch: row.Epoch}
	}
	if rt, err := e.db.GetProcessNodeRuntime(nodeID); err == nil && rt != nil && rt.ActiveBinID != nil {
		return ordermgr.SeenBin{ID: *rt.ActiveBinID, Epoch: rt.ActiveBinEpoch}
	}
	return ordermgr.SeenBin{}
}

// heldBin is the bin the station's copy holds at a node, 0 for none.
func heldBin(e *Engine, coreNode string) int64 {
	row, _ := e.copies.BinsRow(coreNode)
	return row.BinID
}

// drawnHeld is bin as the containment page draws it, as the page sends it with a
// press: its load and its hold from its spot's row, else the held list's.
func drawnHeld(e *Engine, bin int64) ordermgr.SeenBin {
	seen := ordermgr.SeenBin{ID: bin}
	if row, held, _ := e.copies.HeldBin(bin); held {
		seen.Epoch, seen.HoldAt = row.Epoch, row.HoldAt
	}
	if snap := e.copies.Containment(); snap != nil {
		for _, d := range snap.Destinations {
			for _, b := range d.Bins {
				if b.BinID == bin {
					seen.Epoch, seen.HoldAt = b.Epoch, b.HoldAt
				}
			}
		}
	}
	return seen
}
