//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// TestPlainBuriedRetrieve_KeepsDemandAsItsOwnDigParent: a plain buried retrieve
// becomes its own dig's parent, goes `reshuffling`, and its dig carries the
// demand's own job: PlanReshuffle ends by retrieving the target, so when the
// last leg lands the work is done and nothing resumes. The planner tests
// (TestPlanReshuffle_*, TestPlanBuriedReshuffle_*) pin geometry and
// dispositions; this pins the shape.
func TestPlainBuriedRetrieve_KeepsDemandAsItsOwnDigParent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-PLAIN-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-PLAIN-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	demand := mkDigOrder(t, db, "plain-dig-shape", bp.Code, "LINE-PLAIN")

	if _, pe := d.planner.planBuriedReshuffle(demand,
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}); pe != nil {
		t.Fatalf("fixture: the plain dig did not plan: %s: %s", pe.Code, pe.Detail)
	}

	// (1) The demand is the parent: every leg hangs off the retrieve that
	// discovered the burial, with no separate service order.
	kids, err := db.ListChildOrders(demand.ID)
	testutil.MustNoErr(t, err, "list the dig's legs")
	if len(kids) == 0 {
		t.Fatal("the plain dig created no legs")
	}
	for _, k := range kids {
		if k.ParentOrderID == nil || *k.ParentOrderID != demand.ID {
			t.Errorf("leg %d hangs off %v, want the demand %d — the plain path re-parents the "+
				"demand, and that is the carve-out the A batch preserves", k.ID, k.ParentOrderID, demand.ID)
		}
	}

	// (2) The demand moved to `reshuffling`: it is being re-planned and no
	// vehicle is committed to it yet.
	got, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload the demand")
	if got.Status != protocol.StatusReshuffling {
		t.Errorf("demand status = %q, want %q — the plain demand becomes its own dig and says so",
			got.Status, protocol.StatusReshuffling)
	}

	// (3) The dig carries the demand's own job: a leg that moves the target bin,
	// which is why the plain demand needs no resumption.
	movesTarget := false
	for _, k := range kids {
		if testdb.OnlyCart(t, k) != nil && *testdb.OnlyCart(t, k) == target.ID {
			movesTarget = true
		}
	}
	if !movesTarget {
		t.Errorf("no leg moves the target bin %d — the plain dig is supposed to CARRY the demand's "+
			"job (PlanReshuffle), not merely expose the bin and hand back (PlanReshuffleUnburyOnly). "+
			"If this fails after the A batch, the plain path was converted to the service shape too, "+
			"which the ruling's one carve-out forbids", target.ID)
	}
	_ = blocker

	// And the lane is held for the excavation, same as any dig.
	if !d.laneLock.IsLocked(lane.ID) {
		t.Error("the plain dig created legs without holding the lane")
	}
}

// laneClearFor finds the lane-clear dig raised on a demand's behalf, usually
// the demand itself: a demand that causes a dig is re-parented onto it, so the
// first question is whether the demand owns legs. Otherwise it searches by
// shape (a top-level Move that is not the demand and owns legs, in the
// demand's episode), since no column points a dig back at a requester.
func laneClearFor(t *testing.T, db *store.DB, demand *orders.Order) *orders.Order {
	t.Helper()

	// The demand is its own dig, the ordinary case, asked first: falling
	// through to the shape search would report no dig for a demand that is
	// excavating.
	if kids, err := db.ListChildOrders(demand.ID); err == nil && len(kids) > 0 {
		return demand
	}
	rows, err := db.DB.Query(
		`SELECT id FROM orders WHERE id <> $1 AND parent_order_id IS NULL AND order_type = $2 ORDER BY id DESC`,
		demand.ID, OrderTypeMove)
	if err != nil {
		t.Fatalf("look for the service dig: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan candidate dig: %v", err)
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		kids, err := db.ListChildOrders(id)
		if err != nil {
			t.Fatalf("list children of candidate dig %d: %v", id, err)
		}
		if len(kids) == 0 {
			continue
		}
		dig, err := db.GetOrder(id)
		if err != nil {
			t.Fatalf("read service dig %d: %v", id, err)
		}
		return dig
	}
	t.Fatalf("no dig was raised for demand %d — it owns no legs of its own and no folder dig exists "+
		"either, so the excavation was never proposed", demand.ID)
	return nil
}

// laneClearChildren is the legs of the dig raised for this demand
// (laneClearFor tells the shapes apart).
func laneClearChildren(t *testing.T, db *store.DB, demand *orders.Order) []*orders.Order {
	t.Helper()
	dig := laneClearFor(t, db, demand)
	kids, err := db.ListChildOrders(dig.ID)
	testutil.MustNoErr(t, err, "list the service dig's legs")
	return kids
}
