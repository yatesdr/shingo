package orders

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestApplyCoreStatus_AdoptsCoreConfirm pins ApplyCoreStatus's confirmed arm:
// a confirm Core made alone lands on the Edge's row. Confirmation is the one
// terminal fact the fleet never reports and no envelope carries, and a row
// left delivered is not inert: it stays in the node's active orders, where
// the station's modal reads it as a live leg.
//
// Scar: at Springfield an order Core's stuck-delivered sweep confirmed still
// read delivered on the Edge two hours later, holding the "blocker" slot in a
// later changeover's modal with a queue reason naming the superseded style.
func TestApplyCoreStatus_AdoptsCoreConfirm(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-core-confirm", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusDelivered))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, protocol.StatusConfirmed, "confirmed at Core"), "ApplyCoreStatus")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusConfirmed {
		t.Errorf("status = %q, want %q — a Core-side confirm must land on the Edge row, "+
			"or it lingers in the node's active list as a phantom leg", got.Status, StatusConfirmed)
	}
}

// TestApplyCoreStatus_CoreConfirmEchoIsNoop: the Edge confirms, tells Core,
// and Core announces the completion back. The echo costs nothing: no second
// status write, no second history row, no receipt for a receipt.
func TestApplyCoreStatus_CoreConfirmEchoIsNoop(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-echo", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusDelivered))
	_ = db.UpdateOrderStatus(oid, string(StatusConfirmed))

	before, _ := db.ListOrderHistory(oid)

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, protocol.StatusConfirmed, "confirmed at Core"), "ApplyCoreStatus")

	after, _ := db.ListOrderHistory(oid)
	if len(after) != len(before) {
		t.Errorf("history grew from %d to %d rows — the echo must not re-write a row "+
			"that is already terminal", len(before), len(after))
	}
}

// TestApplyCoreStatus_CoreConfirmDoesNotResurrectTerminal: a late Core confirm
// leaves a cancelled order cancelled, not confirmed and back on the board.
func TestApplyCoreStatus_CoreConfirmDoesNotResurrectTerminal(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")

	oid, _ := db.CreateOrder("uuid-cancelled", TypeRetrieve, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
	_ = db.UpdateOrderStatus(oid, string(StatusCancelled))

	order, _ := db.GetOrder(oid)
	testutil.MustNoErr(t, mgr.ApplyCoreStatus(order, protocol.StatusConfirmed, "confirmed at Core"), "ApplyCoreStatus")

	got, _ := db.GetOrder(oid)
	if got.Status != StatusCancelled {
		t.Errorf("status = %q, want %q — a completion announcement must never "+
			"resurrect an order that reached a different terminal state", got.Status, StatusCancelled)
	}
}
