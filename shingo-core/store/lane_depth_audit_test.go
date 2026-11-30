//go:build docker

package store_test

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// realLaneWithDepthlessChild builds a lane of the REAL LANE class (the audit
// keys on node_types.code, so the prefix-scoped types laneFixture invents would
// not match) holding one depth-1 slot and one child with no depth at all.
// occupyDepthless decides whether a bin sits in the depth-less one.
func realLaneWithDepthlessChild(t *testing.T, db *store.DB, prefix string, occupyDepthless bool) (lane, slot, depthless *nodes.Node) {
	t.Helper()
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE node type")

	lane = &nodes.Node{Name: prefix + "-LANE", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: testdb.MarkedGroup(t, db, prefix+"-LANE-GRP")}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	d1 := 1
	slot = &nodes.Node{Name: prefix + "-SLOT-01", Enabled: true, ParentID: &lane.ID, Depth: &d1}
	testutil.MustNoErr(t, db.CreateNode(slot), "create depth-1 slot")
	depthless = &nodes.Node{Name: prefix + "-NODEPTH", Enabled: true, ParentID: &lane.ID}
	testutil.MustNoErr(t, db.CreateNode(depthless), "create depth-less child")
	if occupyDepthless {
		testdb.CreateBinAtNode(t, db, "PART-A", depthless.ID, prefix+"-BIN")
	}
	return
}

// TestAuditLaneDepths_FlagsOccupiedDepthlessChild pins the boot warning for an
// occupied lane child with no depth. Reachability ignores a depth-less sibling
// (it is not depth-ordered, so it is in front of nothing), and from inside the
// code that cannot be falsified: if the geometry occurs, a bin sits in a lane
// nothing treats as in the way. So the rule ships with an alarm, not a guard.
func TestAuditLaneDepths_FlagsOccupiedDepthlessChild(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, _, depthless := realLaneWithDepthlessChild(t, db, "AUDIT-BAD", true)

	warnings, err := db.AuditLaneDepths()
	testutil.MustNoErr(t, err, "AuditLaneDepths")
	var saw bool
	for _, w := range warnings {
		if strings.Contains(w, depthless.Name) {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("%s holds a bin and has no depth, but the audit said nothing.\n"+
			"Reachability will never treat that bin as being in the way; the point of the audit is that this "+
			"is loud at boot rather than a silent disagreement between two readers.\ngot: %v",
			depthless.Name, warnings)
	}
}

// TestAuditLaneDepths_QuietWhenNothingIsWrong: a depth-less lane child that
// holds NOTHING is not a problem — reachability ignoring an empty node costs
// nobody anything — and neither is a clean depth-ordered slot. An audit that
// fires on healthy scenes is an audit operators learn to ignore.
func TestAuditLaneDepths_QuietWhenNothingIsWrong(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, slot, depthless := realLaneWithDepthlessChild(t, db, "AUDIT-OK", false)
	// The BIN goes in the properly-tiered slot, where it is visible to everyone.
	testdb.CreateBinAtNode(t, db, "PART-A", slot.ID, "AUDIT-OK-BIN")

	warnings, err := db.AuditLaneDepths()
	testutil.MustNoErr(t, err, "AuditLaneDepths")
	for _, w := range warnings {
		if strings.Contains(w, depthless.Name) || strings.Contains(w, slot.Name) {
			t.Fatalf("healthy lane flagged by the depth audit: %q", w)
		}
	}
}
