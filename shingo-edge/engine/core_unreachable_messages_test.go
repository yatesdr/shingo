package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// core_unreachable_messages_test.go: what the operator is told when the Edge
// could not look. FetchNodeBins returns (bins, reachable, err), so "Core says no
// bin is there" and "Core did not answer" are two values; one value for every
// failure was behind an over-ordering at Springfield. No production site fails
// open; these pin the sentence: a site does not tell the person standing in
// front of the bin "no bin at node X" on a read that never completed. LoadBin's
// was the worst, prescribing "request an empty bin first", which the request
// path then refused for the same reason in other words.

// unreachableCore points the engine at a server that refuses every request.
func unreachableCore(t *testing.T, eng *Engine) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)
}

func seedManualSwapConsume(t *testing.T, db *store.DB, coreNode string) int64 {
	t.Helper()
	processID, err := db.CreateProcess("UNREACH-"+coreNode, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: coreNode, Code: "U-" + coreNode,
		Name: coreNode, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("UNREACH-STYLE-"+coreNode, "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")
	_, err = upsertClaimRetiredMode(db, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: coreNode, Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeManualSwap, PayloadCode: "PART-A", UOPCapacity: 100,
		OutboundDestination: "OUT",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	return nodeID
}

func TestPushEmptyOut_UnreachableCoreSaysSoInsteadOfClaimingTheSlotIsEmpty(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	nodeID := seedManualSwapConsume(t, db, "PUSH-NODE")
	unreachableCore(t, eng)

	err := eng.PushEmptyOut(nodeID)
	if err == nil {
		t.Fatal("PushEmptyOut succeeded with Core unreachable — it must fail closed")
	}
	if strings.Contains(err.Error(), "has no bin to push") {
		t.Errorf("message = %q. That is a claim about the physical world made from a read that "+
			"never completed, told to an operator looking at the carrier.", err)
	}
	// CHANGED (site 5 of the reads): the window is read from the bins table,
	// and a table that cannot be decided from says so — the reason is the
	// error's (BinsNotCurrent.Why), for the log.
	var nc *BinsNotCurrent
	if !errors.As(err, &nc) || err.Error() != "Core's picture of PUSH-NODE is not current — try again" {
		t.Errorf("message = %q, want the not-current sentence", err)
	}
}

func TestLoadBin_UnreachableCoreDoesNotPrescribeAWrongFix(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	nodeID := seedManualSwapConsume(t, db, "LOAD-NODE")
	unreachableCore(t, eng)

	err := eng.LoadBin(nodeID, "PART-A", declaredUOP(50), []protocol.IngestManifestItem{{PartNumber: "PART-A", Quantity: 50}})
	if err == nil {
		t.Fatal("LoadBin succeeded with Core unreachable — it must fail closed")
	}
	if strings.Contains(err.Error(), "request an empty bin first") {
		t.Errorf("message = %q. The request path refuses on the same failure (claimOccupancy "+
			"assumes occupied), so following this instruction produces a second contradictory "+
			"refusal.", err)
	}
	// CHANGED (site 4 of the reads): the window is read from the bins table,
	// and a table that cannot be decided from says so (BinsNotCurrent).
	if err.Error() != "Core's picture of LOAD-NODE is not current — try again" {
		t.Errorf("message = %q, want the not-current sentence", err)
	}
}
