//go:build docker

package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
)

// TestBuriedAfterQueue_ScannerMustPlanReshuffle: an order that becomes buried
// while queued still gets a reshuffle. In ordinary plant behaviour: a retrieve
// is raised while its line is occupied, so it queues on capacity with its
// source accessible; while it waits, a store drops a bin into the lane mouth
// ahead of the target; the line frees, and the scanner's pass finds the source
// buried. The order must end up reshuffling with compound children. At intake
// the source is not buried, so the test holds whichever order the capacity gate
// and the source resolution run in.
//
// Scar: reshuffle planning once ran only at intake, and the scanner's buried arm
// re-queued with "awaiting reshuffle", so such an order waited forever.
func TestBuriedAfterQueue_ScannerMustPlanReshuffle(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// Lane: slot 1 (mouth) + slot 2 (target, oldest → FIFO picks it).
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{
		Prefix:     "DLKB",
		NumSlots:   2,
		TargetSlot: 2,
		TargetAge:  2 * time.Hour,
	})
	blocker := sc.Blockers[0]

	// Pull the blocker out of the lane mouth so the target is ACCESSIBLE at intake.
	// The order must queue on capacity alone, with nothing buried yet.
	mustExec(t, db, `UPDATE bins SET node_id=$1 WHERE id=$2`, sc.ShuffleSlots[0].ID, blocker.ID)

	// Occupy the delivery line so the retrieve is capacity-gated.
	lineBin := &bins.Bin{BinTypeID: sc.BinType.ID, Label: "DLKB-LINE-OCC", NodeID: &sc.LineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(lineBin), "occupy the line")

	eng := newTestEngine(t, db, simulator.New())
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID:    "buried-after-queue",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sc.Payload.Code,
		SourceNode:   sc.Grp.Name,
		DeliveryNode: sc.LineNode.Name,
		Quantity:     1,
	})

	order := testdb.RequireOrder(t, db, "buried-after-queue")
	if order.Status != dispatch.StatusQueued {
		t.Fatalf("precondition: order status = %q, want %q — the occupied line must gate it (source is accessible, so no reshuffle is expected yet)",
			order.Status, dispatch.StatusQueued)
	}

	// The lane gets buried while the order sits queued: a store puts a bin back
	// in the mouth, ahead of the target.
	mustExec(t, db, `UPDATE bins SET node_id=$1 WHERE id=$2`, sc.Slots[0].ID, blocker.ID)

	// The line frees. Every gate the order was waiting on is now clear.
	mustExec(t, db, `DELETE FROM bins WHERE id=$1`, lineBin.ID)

	// Replay. Several passes: this is a liveness claim, not a timing one — if the
	// order can ever recover, it recovers here.
	for i := 0; i < 3; i++ {
		eng.RunFulfillmentScan()
	}

	order = testdb.RequireOrder(t, db, "buried-after-queue")
	children, err := db.ListChildOrders(order.ID)
	testutil.MustNoErr(t, err, "list child orders")

	if order.Status != dispatch.StatusReshuffling || len(children) == 0 {
		t.Fatalf("order stranded: status = %q (%d children), want %q with compound children.\n"+
			"queue_reason = %q\n"+
			"The source is buried and the destination is free, but reshuffle planning lives only at "+
			"intake (planTransport) and the scanner cannot spawn a compound on replay — so nothing "+
			"will ever unbury this lane and the order never moves.",
			order.Status, len(children), dispatch.StatusReshuffling, order.QueueReason)
	}
}

// mustExec runs a raw statement for test fixture manipulation (moving a bin
// between nodes mid-scenario), which the store API deliberately has no verb for.
func mustExec(t *testing.T, db *store.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}
