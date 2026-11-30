package store

import (
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// TestIsPairedOnDeckNode: a node is on-deck when a press-index claim of the
// process names it as its paired (back) position (processes.IsPairedOnDeckNode
// reads paired_core_node). The front position, an unrelated node and a blank
// name are not, and the check is process-scoped. A retired style or claim is
// not exercised here.
func TestIsPairedOnDeckNode(t *testing.T) {
	t.Parallel()
	d, err := Open(filepath.Join(t.TempDir(), "od.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	processID, err := d.CreateProcess("OD-PROC", "on-deck test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := d.CreateStyle("OD-STYLE", "od", processID)
	testutil.MustNoErr(t, err, "create style")

	// A press-index: front = PRESS-FRONT (core), back = PRESS-BACK (paired).
	// The back position alone is on-deck.
	_, err = d.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        "PRESS-FRONT",
		Role:                "produce",
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "WIDGET",
		UOPCapacity:         100,
		PairedCoreNode:      "PRESS-BACK",
		InboundSource:       "EMPTY",
		OutboundDestination: "OUT",
	})
	testutil.MustNoErr(t, err, "upsert press-index claim")

	for _, c := range []struct {
		node string
		want bool
	}{
		{"PRESS-BACK", true},   // paired (back) position
		{"PRESS-FRONT", false}, // the core/front position holds the filling bin
		{"UNRELATED", false},
		{"", false},
	} {
		got, err := d.IsPairedOnDeckNode(processID, c.node)
		testutil.MustNoErr(t, err, "IsPairedOnDeckNode "+c.node)
		if got != c.want {
			t.Errorf("IsPairedOnDeckNode(%q) = %v, want %v", c.node, got, c.want)
		}
	}

	// Process-scoped: PRESS-BACK is not paired in a DIFFERENT process.
	otherProc, err := d.CreateProcess("OD-PROC2", "other", "", "", false)
	testutil.MustNoErr(t, err, "create other process")
	got, err := d.IsPairedOnDeckNode(otherProc, "PRESS-BACK")
	testutil.MustNoErr(t, err, "IsPairedOnDeckNode other process")
	if got {
		t.Error("IsPairedOnDeckNode must be process-scoped — PRESS-BACK is not paired in the other process")
	}
}
