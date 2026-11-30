package store

import (
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// seedRunningCell builds a process running one style on PLN_01, with a
// runtime row for the position and no carrier on it yet.
func seedRunningCell(t *testing.T, db *DB) (processID, styleID, nodeID int64) {
	t.Helper()
	processID, styleID = seedClaimProcess(t, db, "P-RunningBin")
	var err error
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PLN_01", Code: "PLN_01", Name: "PLN_01", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateProcessNode: %v", err)
	}
	db.EnsureProcessNodeRuntime(nodeID)
	if err := db.SetActiveStyle(processID, &styleID); err != nil {
		t.Fatalf("SetActiveStyle: %v", err)
	}
	return processID, styleID, nodeID
}

func claimOn(t *testing.T, db *DB, styleID int64, payload string) int64 {
	t.Helper()
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PLN_01", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: payload,
		InboundStaging: "PLN_02", InboundSource: "SMN", OutboundDestination: "SMN_OUT",
		Source: domain.ClaimSourceAdmin, CalledBy: "test",
	})
	if err != nil {
		t.Fatalf("UpsertStyleNodeClaim: %v", err)
	}
	return id
}

// TestDeleteClaim_RefusesToStrandARunningBin: the store's delete refuses to
// take a running style's position off while a bin stands on it, at every door
// that reaches DeleteStyleNodeClaim, and the refusal changes nothing. Nothing
// would refill that bin or count it, and the delivered handlers would look past
// it: they resolve by (active_style_id, core_node_name). It is gated on the
// bin, so setting up a running process's positions with no bin is allowed. The
// composer's stricter guard (engine refuseRunningPositionMove) sees the whole
// flow before anything is written.
//
// Scar: SaveFlow's running-position guard was once the only one, and the
// retired POST/DELETE /api/style-node-claims and the replenishment page's
// write reached DeleteStyleNodeClaim past it.
func TestDeleteClaim_RefusesToStrandARunningBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, styleID, nodeID := seedRunningCell(t, db)

	// The style IS the process's active one and the position has no carrier.
	// Deleting is configuration, not a live edit, and is allowed.
	id := claimOn(t, db, styleID, "PART-A")
	if err := db.DeleteStyleNodeClaim(id); err != nil {
		t.Fatalf("deleting a position with no bin on it was refused: %v", err)
	}

	// A carrier arrives. Now the same delete strands it.
	id = claimOn(t, db, styleID, "PART-A")
	if _, err := db.Exec(`UPDATE process_node_runtime_states SET active_bin_id = 4242
		WHERE process_node_id = ?`, nodeID); err != nil {
		t.Fatalf("place a bin: %v", err)
	}
	err := db.DeleteStyleNodeClaim(id)
	if !errors.Is(err, domain.ErrRunningPositionMove) {
		t.Fatalf("DeleteStyleNodeClaim = %v, want ErrRunningPositionMove — the bin on PLN_01 would be "+
			"left with no live claim, so nothing refills it and nothing counts it", err)
	}
	if !strings.Contains(err.Error(), "PLN_01") {
		t.Errorf("the refusal does not name the position: %v", err)
	}

	// A refusal with a side effect is worse than none: the caller reads an
	// error and the flow has changed anyway.
	got, err := db.GetStyleNodeClaim(id)
	if err != nil || got == nil || got.RetiredAt != nil {
		t.Errorf("the refused delete removed or retired the claim anyway (err=%v, claim=%+v)", err, got)
	}
}

// TestDeleteClaim_ScopedToTheRunningStyleNotTheBin: the guard is on the
// claim's style, not on "this position has a carrier". The running style
// claims PLN_01 with a bin on it, and a style the press is not running also
// claims PLN_01: dropping the other style's claim strands nothing, since the
// runtime resolves by (active_style_id, core_node_name), while the running
// style's own claim is still refused. A broader rule would stop an engineer
// editing any part's flow while the press runs.
func TestDeleteClaim_ScopedToTheRunningStyleNotTheBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	processID, runningID, nodeID := seedRunningCell(t, db)

	// The running style is ON the position, with a carrier standing there.
	runningClaim := claimOn(t, db, runningID, "PART-RUNNING")
	if _, err := db.Exec(`UPDATE process_node_runtime_states SET active_bin_id = 4242
		WHERE process_node_id = ?`, nodeID); err != nil {
		t.Fatalf("place a bin: %v", err)
	}

	// A part the press is not running, claiming the same position.
	other, err := db.CreateStyle("OTHER", "", processID)
	if err != nil {
		t.Fatalf("CreateStyle: %v", err)
	}
	otherClaim := claimOn(t, db, other, "PART-B")

	if err := db.DeleteStyleNodeClaim(otherClaim); err != nil {
		t.Fatalf("dropping a NON-running style's position was refused because the RUNNING style has a bin on it: %v\n"+
			"  the guard is on the claim's style, not on the position", err)
	}

	// And the running style's own claim on that same position is still
	// refused, so this is scoping and not a hole.
	if err := db.DeleteStyleNodeClaim(runningClaim); err == nil {
		t.Error("dropping the RUNNING style's position with a bin on it was allowed")
	} else if !errors.Is(err, domain.ErrRunningPositionMove) {
		t.Errorf("refused with %v, want ErrRunningPositionMove", err)
	}
}

// TestDeleteClaim_AllowsAStyleNobodyIsRunning: a bin on a position of a style
// the press is NOT running strands nothing, because that flow is not what the
// runtime resolves against.
func TestDeleteClaim_AllowsAStyleNobodyIsRunning(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	processID, _, nodeID := seedRunningCell(t, db)

	other, err := db.CreateStyle("OTHER", "", processID)
	if err != nil {
		t.Fatalf("CreateStyle: %v", err)
	}
	id := claimOn(t, db, other, "PART-B")
	if _, err := db.Exec(`UPDATE process_node_runtime_states SET active_bin_id = 4242
		WHERE process_node_id = ?`, nodeID); err != nil {
		t.Fatalf("place a bin: %v", err)
	}
	if err := db.DeleteStyleNodeClaim(id); err != nil {
		t.Fatalf("deleting a position of a style nobody is running was refused: %v", err)
	}
}
