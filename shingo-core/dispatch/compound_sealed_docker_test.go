//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/internal/testdb"
)

// TestCompound_OpenParentIsNotFinished holds AdvanceCompoundOrder's seal check:
// a compound whose children are all confirmed, none pending, stays reshuffling
// while open and completes once sealed. The poller and HandleChildOrderComplete
// reach this path with no sweep (AdvanceStuckReshuffleParents is the other
// reader). The children are seeded confirmed, not driven, so the fail and wait
// arms pass and the seal check is the first that can refuse. No production code
// opens a compound (SetCompoundOpen has no production caller); the test does.
//
// MUTATION: delete the `parent.OpenForChildren` guard; the parent completes to
// confirmed while open.
func TestCompound_OpenParentIsNotFinished(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, _, _ := twoLegCompound(t, db, "SEALED")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Every leg done, nothing pending — today's "the reshuffle is over" shape.
	for _, c := range children {
		testdb.SeedOrderStatus(t, db, c.ID, string(protocol.StatusConfirmed), "leg delivered")
	}

	if err := db.SetCompoundOpen(parent.ID, true); err != nil {
		t.Fatalf("open the compound: %v", err)
	}

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance an open compound must be a no-op, not an error: %v", err)
	}
	got, err := db.GetOrder(parent.ID)
	if err != nil {
		t.Fatalf("reload parent: %v", err)
	}
	if got.Status != protocol.StatusReshuffling {
		t.Fatalf("parent is %s, want still %s — every leg so far is terminal but the reshuffle is OPEN, "+
			"so it is between moves, not finished. Completing here ends a dig that has more to do and "+
			"releases the lane with blockers still in it",
			got.Status, protocol.StatusReshuffling)
	}

	// And the guard is sealedness, not paralysis: seal it and the same call finishes.
	if err := db.SetCompoundOpen(parent.ID, false); err != nil {
		t.Fatalf("seal the compound: %v", err)
	}
	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance a sealed compound: %v", err)
	}
	got, err = db.GetOrder(parent.ID)
	if err != nil {
		t.Fatalf("reload parent: %v", err)
	}
	if got.Status != protocol.StatusConfirmed {
		t.Fatalf("parent is %s after sealing, want %s — a guard that never lets go is a wedge, not a "+
			"gate, and this is the arm that tells the two apart", got.Status, protocol.StatusConfirmed)
	}
}
