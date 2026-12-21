package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// TestHandleBinReturn_NoticeOnly: the notice is stored against the cancelled
// order's uuid and the order itself does not move — the cancelled order stays
// cancelled. A late returning after returned does not displace it.
func TestHandleBinReturn_NoticeOnly(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	orderID, err := db.CreateOrder("uuid-br-1", orders.TypeRetrieve,
		nil, false, 1, "ALN_001", "", "", protocol.Height{}, false, "PART-A", "", "")
	testutil.MustNoErr(t, err, "create order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(protocol.StatusCancelled)), "cancel order")

	eng.HandleBinReturn(protocol.BinReturn{OrderUUID: "uuid-br-1", BinLabel: "BIN-9",
		State: protocol.BinReturnReturned, Destination: "SMN_003"})
	eng.HandleBinReturn(protocol.BinReturn{OrderUUID: "uuid-br-1", BinLabel: "BIN-9",
		State: protocol.BinReturnReturning, Destination: "SMN_004"})
	// A uuid this station never saw is still stored: the row is display-only.
	eng.HandleBinReturn(protocol.BinReturn{OrderUUID: "uuid-elsewhere", BinLabel: "BIN-1",
		State: protocol.BinReturnHeld, Reason: "no slot"})

	got, err := db.BinReturnsForOrders([]string{"uuid-br-1", "uuid-elsewhere"})
	testutil.MustNoErr(t, err, "read")
	if r := got["uuid-br-1"]; len(r) != 1 || r[0].State != protocol.BinReturnReturned || r[0].Destination != "SMN_003" {
		t.Errorf("stored = %+v, want one notice, returned to SMN_003", r)
	}
	if r := got["uuid-elsewhere"]; len(r) != 1 || r[0].State != protocol.BinReturnHeld {
		t.Errorf("unknown-order notice not stored: %+v", r)
	}

	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "get order")
	if o.Status != protocol.StatusCancelled {
		t.Errorf("order status moved to %s; the notice must not touch it", o.Status)
	}
}
