//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestCompoundChild_CarriesTheLocalSourceIntent: a reshuffle child says how it
// sources its bin: locally, by name (SourceIntentForType). source_intent ""
// is the default-full value, "find any full bin of this payload plant-wide",
// the opposite of a child that names its exact bin.
func TestCompoundChild_CarriesTheLocalSourceIntent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CSI-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CSI-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent := mkQueuedComplexParent(t, db, "uuid-child-intent", bp.Code)
	d.planBuriedReshuffleAtIntake(parent, bp.Code, "line-1",
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	// The legs hang off the lane-clear dig the complex demand is a customer
	// of, not off the demand.
	children := laneClearChildren(t, db, parent)

	for _, c := range children {
		if c.SourceIntent != SourceIntentLocal {
			t.Errorf("child %d (seq %d) source_intent = %q, want %q — it names its bin; there is nothing to find",
				c.ID, c.Sequence, c.SourceIntent, SourceIntentLocal)
		}
		// The value must agree with what the type says, or the two become
		// separate opinions about the same order.
		if want := SourceIntentForType(c.OrderType); c.SourceIntent != want {
			t.Errorf("child %d source_intent = %q but SourceIntentForType(%q) = %q — the column and the type disagree",
				c.ID, c.SourceIntent, c.OrderType, want)
		}
	}
}

// TestCompoundChild_StaysOutOfTheSourceFinder: the scanner skips any order with
// a parent (fulfillment/scanner.go), which keeps a reshuffle child out of
// plant-wide FIFO source selection, so a change to the intent stamp cannot
// route children into the finder, where they would be handed a different bin
// than the one they were planned to move.
func TestCompoundChild_StaysOutOfTheSourceFinder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CSF-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CSF-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent := mkQueuedComplexParent(t, db, "uuid-child-finder", bp.Code)
	d.planBuriedReshuffleAtIntake(parent, bp.Code, "line-1",
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	// The legs hang off the lane-clear dig the complex demand is a customer
	// of, not off the demand.
	children := laneClearChildren(t, db, parent)

	acquiring, err := db.ListAcquiringOrders()
	testutil.MustNoErr(t, err, "list the orders the finder would consider")
	inFinder := map[int64]bool{}
	for _, o := range acquiring {
		inFinder[o.ID] = true
	}
	for _, c := range children {
		if inFinder[c.ID] {
			t.Errorf("reshuffle child %d (seq %d) is visible to the source finder. It already names bin %v; the finder would pick a different one.",
				c.ID, c.Sequence, testdb.OnlyCart(t, c))
		}
		if c.ParentOrderID == nil {
			t.Errorf("child %d has no parent_order_id — that column is what the scanner's skip keys on", c.ID)
		}
	}
}
