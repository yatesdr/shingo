//go:build docker

package dispatch

import (
	"shingocore/internal/testdb"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// depthlessLaneFixture builds a lane whose slots are depth 1 and depth 2, plus
// a third child with no depth that holds a bin. A node put in a lane takes the
// place behind its last slot (nodes.placedDepth) and the database refuses one
// with none (migration v215), but `migrate down 215` drops that rule: the state
// is written by hand, on the test's own database with the rule dropped.
func depthlessLaneFixture(t *testing.T, db *store.DB, prefix string) (lane, shallow, target, depthless *nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "get LANE type")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp := &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	testdb.MarkGroup(t, db, grp.ID)
	lane = &nodes.Node{Name: prefix + "-LANE", NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	lane, err = db.GetNode(lane.ID)
	testutil.MustNoErr(t, err, "reload lane")

	d1, d2 := 1, 2
	shallow = &nodes.Node{Name: prefix + "-S1", ParentID: &lane.ID, Enabled: true, Depth: &d1}
	testutil.MustNoErr(t, db.CreateNode(shallow), "create depth-1 slot")
	target = &nodes.Node{Name: prefix + "-S2", ParentID: &lane.ID, Enabled: true, Depth: &d2}
	testutil.MustNoErr(t, db.CreateNode(target), "create depth-2 slot")

	depthless = &nodes.Node{Name: prefix + "-X", ParentID: &lane.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(depthless), "create the third child")
	_, err = db.Exec(`ALTER TABLE nodes DROP CONSTRAINT nodes_parented_has_depth`)
	testutil.MustNoErr(t, err, "drop the depth rule")
	_, err = db.Exec(`UPDATE nodes SET depth = NULL WHERE id = $1`, depthless.ID)
	testutil.MustNoErr(t, err, "take the third child's depth away")
	createTestBinAtNode(t, db, bp.Code, depthless.ID, prefix+"-BIN-X")
	return
}

// TestReachability_NullDepthSiblingReadTheSameBothWays: "a slot is reachable
// iff no occupied slot sits strictly shallower in the same lane" answers the
// same in SQL and in Go on a lane with a depth-less occupied child: no depth
// means "not a depth-ordered slot, ignore it" (every SQL spelling guards
// `sib.depth IS NOT NULL`). The assertion is agreement, not a verdict.
//
// Scar: the Go loop once read depths through GetSlotDepth, which reports 0 for
// NULL, so IsSlotAccessible called a slot reachable while findBuriedBlockers
// reported a blocker, and a retrieve parked as lane-target-buried.
func TestReachability_NullDepthSiblingReadTheSameBothWays(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, target, depthless, _ := depthlessLaneFixture(t, db, "ND")

	accessible, err := db.IsSlotAccessible(target.ID)
	testutil.MustNoErr(t, err, "IsSlotAccessible")
	blockers, err := findBuriedBlockers(db, target.ID)
	testutil.MustNoErr(t, err, "findBuriedBlockers")

	if accessible != (len(blockers) == 0) {
		t.Fatalf("the two spellings disagree: IsSlotAccessible(%s)=%v but findBuriedBlockers returned %d blocker(s).\n"+
			"The depth-less child %s holds a bin. SQL ignores it (sib.depth IS NOT NULL); the Go loop used to see it "+
			"as depth 0 and therefore in front of everything. One sentence, two answers.",
			target.Name, accessible, len(blockers), depthless.Name)
	}
	if !accessible {
		t.Fatalf("IsSlotAccessible(%s) = false, want true — nothing DEPTH-ORDERED sits in front of the depth-2 slot; "+
			"the only occupied child of the lane is the depth-less %s, which is not a depth-ordered slot at all",
			target.Name, depthless.Name)
	}
}

// TestReachability_RealBlockerStillFound is the other half: with the same
// depth-less occupant present, a genuine depth-1 blocker is still reported.
func TestReachability_RealBlockerStillFound(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, shallow, target, _, bp := depthlessLaneFixture(t, db, "NDB")
	createTestBinAtNode(t, db, bp.Code, shallow.ID, "NDB-BIN-S1")

	accessible, err := db.IsSlotAccessible(target.ID)
	testutil.MustNoErr(t, err, "IsSlotAccessible")
	blockers, err := findBuriedBlockers(db, target.ID)
	testutil.MustNoErr(t, err, "findBuriedBlockers")

	if accessible {
		t.Fatalf("IsSlotAccessible(%s) = true, want false — %s is occupied and sits in front of it", target.Name, shallow.Name)
	}
	if len(blockers) != 1 {
		t.Fatalf("findBuriedBlockers returned %d blocker(s), want exactly 1 (%s) — the depth-less child must not be counted",
			len(blockers), shallow.Name)
	}
	if blockers[0].slot.ID != shallow.ID {
		t.Fatalf("blocker slot = %s, want %s", blockers[0].slot.Name, shallow.Name)
	}
}
