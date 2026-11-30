//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
)

// TestC2aPin_ANamedLaneStoreTakesTheReachableDeepestSlot pins that a store aimed
// at a lane by name goes through the lane arm's selector
// (GroupResolver.ResolveStoreInLane, FindStoreSlotInLaneExcluding: the deepest
// empty slot a robot can reach from the mouth), not the plain store arm, which
// checks no depth, reachability or burial. Two shapes on one three-deep lane (S1
// the mouth, S3 the deepest):
//
//   - a bin in S2: S3 is behind it and unreachable; the only lawful store is S1;
//   - the lane empty: back-to-front packing puts the bin in S3; a store at S1 or
//     S2 seals the slots behind it.
func TestC2aPin_ANamedLaneStoreTakesTheReachableDeepestSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	r := &binresolver.DefaultResolver{DB: db}

	// Shape 1: a bin in the middle slot.
	_, walled, _, _, wSlots, _, bp := setupDwellGroup(t, db, "C2AS1", 0, false)
	createTestBinAtNode(t, db, bp.Code, wSlots[1].ID, "C2AS1-MID")
	res, err := r.Resolve(walled, binresolver.ResolveModeStore, bp.Code, binresolver.NoBinType, domain.Anyone, nil)
	testutil.MustNoErr(t, err, "a named-lane store with a lawful slot refused")
	if res.Node.ID != wSlots[0].ID {
		t.Errorf("with a bin in %s, a named-lane store chose %s; the only reachable slot is %s",
			wSlots[1].Name, res.Node.Name, wSlots[0].Name)
	}

	// Shape 2: the lane empty.
	_, empty, _, _, eSlots, _, bp2 := setupDwellGroup(t, db, "C2AS2", 0, false)
	res, err = r.Resolve(empty, binresolver.ResolveModeStore, bp2.Code, binresolver.NoBinType, domain.Anyone, nil)
	testutil.MustNoErr(t, err, "a named-lane store into an empty lane refused")
	if res.Node.ID != eSlots[2].ID {
		t.Errorf("into an empty lane, a named-lane store chose %s; back-to-front packing is %s",
			res.Node.Name, eSlots[2].Name)
	}
}
