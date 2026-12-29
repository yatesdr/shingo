//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestDigParent_TakesTheLaneInItsHandAndKeepsItUntilItsPickup: a complex order
// whose supply bin is buried is the parent of its own excavation and holds the
// lane while the dig runs (`reshuffling`). When the dig finishes, the demand
// goes back to `pending` still holding its dug lane: a dig's lane stays with
// its order until the pickup, so orders.DigLocksAtRestSQL counts it. Its aim at
// its bin is still its own pending row, taken at the dig's birth, which both
// burial guards read, and nothing it holds is a hard hold at rest.
func TestDigParent_TakesTheLaneInItsHandAndKeepsItUntilItsPickup(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-DLR-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-DLR-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	demand := mkQueuedComplexParent(t, db, "uuid-dig-lock-at-rest", bp.Code)
	// An origin, as production stamps one on a demand.
	_, err := db.Exec(`UPDATE orders SET origin_id = $1, origin_class = 'demand' WHERE id = $2`,
		"66666666-6666-6666-6666-666666666666", demand.ID)
	testutil.MustNoErr(t, err, "stamp the demand's origin")
	demand, err = db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload the demand with its origin")

	d.handleComplexBuriedOnReplay(demand, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	// (1) At plan time: the lane is the demand's, as a dig lock, and no robot is
	// committed to the demand.
	rows, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's mouth rows after the burial")
	if len(rows) != 1 || rows[0].OrderID != demand.ID || rows[0].Mode != reservations.ModeDig ||
		rows[0].ReservedBy != reservations.ByExcavation {
		t.Fatalf("lane %s holds %+v after the burial, want one dig-mode %q row for the demand %d — "+
			"the planner takes the lane when it plans the dig", lane.Name, rows, reservations.ByExcavation, demand.ID)
	}
	parkedRaw, err := db.GetOrder(demand.ID)
	parked := testutil.Must(t, parkedRaw, err, "db.GetOrder(demand.ID)")
	if parked.VendorOrderID != "" {
		t.Fatalf("the demand has a fleet order %q — it is supposed to be waiting on its dig", parked.VendorOrderID)
	}

	// (2) After its own dig.
	driveDigToCompletion(t, db, d, laneClearFor(t, db, demand))
	afterRaw, err := db.GetOrder(demand.ID)
	after := testutil.Must(t, afterRaw, err, "db.GetOrder(demand.ID) after the dig")
	// The resumed demand rests in `pending`.
	if after.Status != StatusPending {
		t.Fatalf("demand status = %q after its dig, want %q", after.Status, StatusPending)
	}
	mouths, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's mouth rows after the dig")
	if len(mouths) != 1 || mouths[0].OrderID != demand.ID || mouths[0].Mode != reservations.ModeDig ||
		mouths[0].ReservedBy != reservations.ByExcavation {
		t.Fatalf("lane %s holds %+v after the dig, want the demand %d's own dig row still: a dig's lane "+
			"stays with its order until the pickup", lane.Name, mouths, demand.ID)
	}
	dugRaw, err := orders.ListDigLocksAtRest(db.DB)
	dug := testutil.Must(t, dugRaw, err, "orders.ListDigLocksAtRest")
	if len(dug) != 1 || dug[0].OrderID != demand.ID || dug[0].Lanes != 1 {
		t.Fatalf("the soak's dig-locks-at-rest reads %+v, want the waiting demand %d on its one dug lane",
			dug, demand.ID)
	}
	// What protects the bin it dug for: its own pending row on it, taken at the
	// dig's birth, which both burial guards read.
	var soft int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM reservations
		WHERE order_id = $1 AND resource_kind = 'bin' AND bin_id = $2 AND state = 'pending'`,
		demand.ID, target.ID).Scan(&soft), "count the demand's soft hold on its target")
	if soft != 1 {
		t.Fatalf("the demand holds %d pending rows on bin %d after its dig, want 1: the soft hold its "+
			"dig took at birth is what keeps the slots in front of that bin closed", soft, target.ID)
	}

	// And nothing it holds counts as a hold at rest.
	testdb.AssertNoHoldsAtRest(t, db, "after the demand's own dig")
}
