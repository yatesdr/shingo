//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestAdvanceCompound_RefusesASecondDispatchOfOneChild pins exactly-once
// dispatch per child as a property in its own right. fireCompleted fires on
// both (*, Delivered) and (Delivered, Confirmed), so AdvanceCompoundOrder
// re-enters across one sibling's lifecycle, and a child must not dispatch
// twice. The fixture is the crash window: a child still `pending` that already
// carries a VendorOrderID, what a crash between the fleet call and the status
// write leaves.
//
// Scar: one robot's worth of work was once dispatched three times by
// re-entries, not three legitimate legs running in parallel.
func TestAdvanceCompound_RefusesASecondDispatchOfOneChild(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)

	parent := &orders.Order{
		EdgeUUID: "exactly-once-parent", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: protocol.StatusReshuffling, Quantity: 1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	child := &orders.Order{
		EdgeUUID: "exactly-once-child", StationUID: "line-1",
		OrderType: OrderTypeMove, Status: StatusPending, Quantity: 1,
		ParentOrderID: &parent.ID, Sequence: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create child")

	// The fleet already has it: the vendor id was written, the status write was
	// not. Core restarts and the completion event re-enters AdvanceCompoundOrder.
	testutil.MustNoErr(t, db.UpdateOrderVendor(child.ID, "sg-already-out-there", "RUNNING", "AMR-01"),
		"stamp the vendor order id")

	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("AdvanceCompoundOrder: %v", err)
	}

	reloaded, err := db.GetOrder(child.ID)
	if err != nil {
		t.Fatalf("reload child: %v", err)
	}
	if reloaded.VendorOrderID != "sg-already-out-there" {
		t.Fatalf("child's vendor order id = %q, want the original %q — it was dispatched a SECOND time, "+
			"which is the 2026-05-27 failure: one leg of work, several robots sent to do it",
			reloaded.VendorOrderID, "sg-already-out-there")
	}
}
