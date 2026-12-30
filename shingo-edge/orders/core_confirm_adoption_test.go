package orders

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/orders"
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

// TestCoreWord_ANewPlanThatDepartsItsCellIsAnnouncedOnce: a word whose new
// plan departs a live order's cell (PlanRow.Departed, the engine's planRowOf)
// is announced once the word is written (OnDeparted, the changeover's call
// point): not again for a later plan of the order already departed, not for a
// plan that keeps it at its cell, and not for an order the word ends (its end
// announces itself).
func TestCoreWord_ANewPlanThatDepartsItsCellIsAnnouncedOnce(t *testing.T) {
	t.Parallel()
	db := testManagerDB(t)
	mgr := NewManager(db, testEmitter{}, "edge")
	departs := map[string]bool{}
	mgr.PlanRowOf = func(o *orders.Order, plan protocol.OrderSteps) (orders.PlanRow, error) {
		return orders.PlanRow{StepsJSON: "[]", Departed: departs[o.UUID]}, nil
	}
	var announced []string
	mgr.OnDeparted = func(o *orders.Order) { announced = append(announced, o.UUID) }
	steps := &protocol.OrderSteps{Steps: []protocol.ComplexOrderStep{{Action: protocol.ActionDropoff, Node: "HOME"}}}
	word := func(uuid string, version int64, status protocol.Status) {
		t.Helper()
		testutil.MustNoErr(t, mgr.ApplyCoreWord(uuid, CoreWord{Status: status, Version: version, Steps: steps}),
			"Core's word on "+uuid)
	}
	for _, uuid := range []string{"uuid-leaves", "uuid-stays", "uuid-ends"} {
		_, err := db.CreateOrder(uuid, TypeComplex, nil, false, 1, "X", "", "", protocol.Height{}, false, "", "", "")
		testutil.MustNoErr(t, err, "create "+uuid)
	}
	departs["uuid-leaves"], departs["uuid-ends"] = true, true

	word("uuid-leaves", 1, protocol.StatusInTransit)
	word("uuid-leaves", 2, protocol.StatusStaged)
	word("uuid-stays", 1, protocol.StatusInTransit)
	word("uuid-ends", 1, protocol.StatusCancelled)
	if len(announced) != 1 || announced[0] != "uuid-leaves" {
		t.Errorf("announced departures %v, want uuid-leaves once: a later word with it departed, a plan that "+
			"stays and an end announce nothing", announced)
	}
}
