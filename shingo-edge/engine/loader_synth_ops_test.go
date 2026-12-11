package engine

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// TestLoaderOnlyOperations_AdmitASynthesizedClaim: the loader operations on a
// Core-owned loader window with no stored claim, whose board runs on
// domain.Loader.SynthClaim's claim, the shape every loader window takes once
// the node-list sync quarantines stored manual_swap rows. The loader gate does
// not fire (the engine points at an unreachable Core, so each call fails for a
// visibly different reason), and the synthesized claim's ID, zero, is never
// written to the runtime's active_claim_id, an FK into style_node_claims.
//
// MUTATION: resolve the claim with loadActiveNode (no synth fallback) in
// requireLoaderClaim's callers; every operation refuses "has no active claim".
func TestLoaderOnlyOperations_AdmitASynthesizedClaim(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	unreachableCore(t, eng)

	processID, err := db.CreateProcess("SYN16-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "SYN16-W1", Code: "S16", Name: "loader window", Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	seedCoreLoader(t, eng, sharedLoaderInfo("SYN16-W1", "produce", "operator", "PART-X", 0, 0))

	for _, op := range loaderOnlyOps(eng) {
		err := op.call(nodeID)
		if err != nil && (strings.Contains(err.Error(), notALoaderMessage) ||
			strings.Contains(err.Error(), "has no active claim")) {
			t.Errorf("%s on a Core-owned loader window with no stored claim was refused by the loader "+
				"gate (%v). After the quarantine this is EVERY loader window, so this is a dead board", op.name, err)
		}
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveClaimID != nil && *rt.ActiveClaimID == 0 {
		t.Errorf("active_claim_id was written as 0 — the synthesized claim's ID, which names no row")
	}
}
