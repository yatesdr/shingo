//go:build docker

package nodes_test

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// depthOf reads a node's depth, nil when unset.
func depthOf(t *testing.T, db *store.DB, id int64) *int {
	t.Helper()
	n, err := nodes.Get(db.DB, id)
	testutil.MustNoErr(t, err, "read node")
	return n.Depth
}

func wantDepth(t *testing.T, step string, got *int, want int) {
	t.Helper()
	if want == 0 {
		if got != nil {
			t.Errorf("%s: depth = %d, want none", step, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Errorf("%s: depth = %v, want %d", step, got, want)
	}
}

// TestNodeLeavingALaneIsAFlatPosition: a depth is a slot's place in a LANE. A
// slot moved out of its lane into the group's direct section (the Nodes page
// sends no position there) stands at depth 1, a flat position. Moved back into
// a lane at a position it takes that position; loose it has none.
//
// Scar: the depth outlived the lane. SPR's AMR Supermarket kept depths 1-9 for
// five months after its lane went, and storage ranks a flat group's spots by
// depth (binresolver.candidateBetter), so the group filled in that fixed order.
func TestNodeLeavingALaneIsAFlatPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "DEPTH-GRP")
	lane, err := nodes.AddLane(sdb, *grp, "DEPTH-LANE")
	testutil.MustNoErr(t, err, "add lane")
	slot := &nodes.Node{Name: "DEPTH-SLOT", Enabled: true}
	testutil.MustNoErr(t, nodes.Create(sdb, slot), "create slot")

	testutil.MustNoErr(t, nodes.Reparent(sdb, slot.ID, &lane, 3), "into the lane at 3")
	wantDepth(t, "in the lane", depthOf(t, db, slot.ID), 3)

	testutil.MustNoErr(t, nodes.Reparent(sdb, slot.ID, grp, 0), "to the group's direct section")
	wantDepth(t, "out to the group", depthOf(t, db, slot.ID), 1)

	testutil.MustNoErr(t, nodes.Reparent(sdb, slot.ID, &lane, 2), "back into the lane at 2")
	testutil.MustNoErr(t, nodes.Reparent(sdb, slot.ID, grp, 5), "to the group at a position")
	wantDepth(t, "to the group at a position", depthOf(t, db, slot.ID), 1)

	testutil.MustNoErr(t, nodes.Reparent(sdb, slot.ID, &lane, 2), "back into the lane at 2")
	testutil.MustNoErr(t, nodes.ClearParent(sdb, slot.ID), "loose")
	wantDepth(t, "loose", depthOf(t, db, slot.ID), 0)
}

// TestNodeFormOutOfALaneIsAFlatPosition: the node form posts every column,
// depth included, so a slot whose parent the form changes from its lane to the
// group keeps the posted depth unless the write flattens it.
func TestNodeFormOutOfALaneIsAFlatPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "FORM-GRP")
	lane, err := nodes.AddLane(sdb, *grp, "FORM-LANE")
	testutil.MustNoErr(t, err, "add lane")
	four := 4
	slot := &nodes.Node{Name: "FORM-SLOT", Enabled: true, ParentID: &lane, Depth: &four}
	testutil.MustNoErr(t, nodes.Create(sdb, slot), "create slot in the lane")
	wantDepth(t, "created in the lane", depthOf(t, db, slot.ID), 4)

	slot.ParentID = grp
	testutil.MustNoErr(t, nodes.Update(sdb, slot), "form: parent to the group")
	wantDepth(t, "form moved it to the group", depthOf(t, db, slot.ID), 1)
}

// TestDeleteGroupLeavesNoDepth: a group deleted with its lane unparents the
// lane's slots, and a loose node has no depth: DeleteGroup clears the depth
// column as well as the old depth property.
func TestDeleteGroupLeavesNoDepth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "DEL-DEPTH-GRP")
	lane, err := nodes.AddLane(sdb, *grp, "DEL-DEPTH-LANE")
	testutil.MustNoErr(t, err, "add lane")
	two := 2
	slot := &nodes.Node{Name: "DEL-DEPTH-SLOT", Enabled: true, ParentID: &lane, Depth: &two}
	testutil.MustNoErr(t, nodes.Create(sdb, slot), "create slot in the lane")

	testutil.MustNoErr(t, nodes.DeleteGroup(sdb, *grp), "delete the group")
	wantDepth(t, "after the group's delete", depthOf(t, db, slot.ID), 0)
}

// TestDepth_ANodePutUnderAParentWithNoDepth: every write that gives a physical
// node a parent and no depth gives it one (placedDepth): 1 under a group or a
// plain node, the place behind the last slot in a lane. Create, Update and
// SetParent are each asked; Update and SetParent then run flattenOffLaneSQL,
// which rewrites a NULL depth under a group as well.
func TestDepth_ANodePutUnderAParentWithNoDepth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "NODEPTH-GRP")
	lane, err := nodes.AddLane(sdb, *grp, "NODEPTH-LANE")
	testutil.MustNoErr(t, err, "add lane")
	two := 2
	back := &nodes.Node{Name: "NODEPTH-AT-2", Enabled: true, ParentID: &lane, Depth: &two}
	testutil.MustNoErr(t, nodes.Create(sdb, back), "a slot at 2")
	plain := &nodes.Node{Name: "NODEPTH-PLAIN", Enabled: true}
	testutil.MustNoErr(t, nodes.Create(sdb, plain), "a plain parent")

	created := func(name string, parent *int64) int64 {
		t.Helper()
		n := &nodes.Node{Name: name, Enabled: true, ParentID: parent}
		testutil.MustNoErr(t, nodes.Create(sdb, n), "create "+name)
		return n.ID
	}
	wantDepth(t, "created in the group", depthOf(t, db, created("NODEPTH-C-GRP", grp)), 1)
	wantDepth(t, "created in the lane", depthOf(t, db, created("NODEPTH-C-LANE", &lane)), 3)
	wantDepth(t, "created under a plain node", depthOf(t, db, created("NODEPTH-C-PLAIN", &plain.ID)), 1)

	toLane := created("NODEPTH-S-LANE", nil)
	testutil.MustNoErr(t, nodes.SetParent(sdb, toLane, lane), "set parent: the lane")
	wantDepth(t, "set into the lane", depthOf(t, db, toLane), 4)
	toGroup := created("NODEPTH-S-GRP", nil)
	testutil.MustNoErr(t, nodes.SetParent(sdb, toGroup, *grp), "set parent: the group")
	wantDepth(t, "set into the group", depthOf(t, db, toGroup), 1)

	formed, err := nodes.Get(sdb, created("NODEPTH-U-LANE", nil))
	testutil.MustNoErr(t, err, "read the loose node")
	formed.ParentID = &lane
	testutil.MustNoErr(t, nodes.Update(sdb, formed), "form: parent to the lane")
	wantDepth(t, "form moved it into the lane", depthOf(t, db, formed.ID), 5)
}

// TestListLaneSlots_TwoChildrenAtOneDepth: ListLaneSlots over children that
// share a depth (a group's flat children all stand at 1). They come back by
// id: a tie is the code's order, not the table's, whichever row was written
// last.
func TestListLaneSlots_TwoChildrenAtOneDepth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "TIE-GRP")
	one := 1
	first := &nodes.Node{Name: "TIE-FIRST", Enabled: true, ParentID: grp, Depth: &one}
	testutil.MustNoErr(t, nodes.Create(sdb, first), "first child")
	second := &nodes.Node{Name: "TIE-SECOND", Enabled: true, ParentID: grp, Depth: &one}
	testutil.MustNoErr(t, nodes.Create(sdb, second), "second child")
	// The first child's row is written again, after the second's.
	_, err := sdb.Exec(`UPDATE nodes SET updated_at = NOW() WHERE id = $1`, first.ID)
	testutil.MustNoErr(t, err, "touch the first child")

	got, err := nodes.ListLaneSlots(sdb, *grp)
	testutil.MustNoErr(t, err, "ListLaneSlots")
	var names []string
	for _, n := range got {
		names = append(names, n.Name)
	}
	if strings.Join(names, ",") != "TIE-FIRST,TIE-SECOND" {
		t.Errorf("ListLaneSlots = %v, want [TIE-FIRST TIE-SECOND]: a tie breaks by id", names)
	}
}

// TestReparent_IntoATakenPosition: a slot dropped into a lane at a position a
// slot already holds takes it, and the slots from there back shift one back.
func TestReparent_IntoATakenPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grp := testdb.MarkedGroup(t, db, "TAKEN-GRP")
	lane, err := nodes.AddLane(sdb, *grp, "TAKEN-LANE")
	testutil.MustNoErr(t, err, "add lane")
	slot := func(name string, depth int) int64 {
		t.Helper()
		n := &nodes.Node{Name: name, Enabled: true, ParentID: &lane, Depth: &depth}
		testutil.MustNoErr(t, nodes.Create(sdb, n), "create "+name)
		return n.ID
	}
	a, b := slot("TAKEN-A", 1), slot("TAKEN-B", 2)
	x := &nodes.Node{Name: "TAKEN-X", Enabled: true, ParentID: grp}
	testutil.MustNoErr(t, nodes.Create(sdb, x), "a flat slot")

	testutil.MustNoErr(t, nodes.Reparent(sdb, x.ID, &lane, 1), "drop X at 1")
	wantDepth(t, "X", depthOf(t, db, x.ID), 1)
	wantDepth(t, "A, which held 1", depthOf(t, db, a), 2)
	wantDepth(t, "B", depthOf(t, db, b), 3)
}
