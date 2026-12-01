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
	"shingocore/store/bins"
)

// TestBuriedBin_MustNotBypassDropoffCapacity: a buried retrieve shares a plain
// one's dropoff gate: a retrieve to an OCCUPIED line is queued, never
// dispatched, and burial earns no exemption. A reshuffle compound's retrieve leg
// is the delivery itself (it defaults to the parent's DeliveryNode), and a
// compound child is advanced by AdvanceCompoundOrder, not gated by the scanner,
// so the dropoff gate must run before source resolution: otherwise a buried
// source plans a compound that delivers into a line another order is correctly
// queued behind.
func TestBuriedBin_MustNotBypassDropoffCapacity(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// Target buried at depth 2 behind a blocker at the mouth.
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{
		Prefix:     "BCAP",
		NumSlots:   2,
		TargetSlot: 2,
		TargetAge:  2 * time.Hour,
	})

	// The delivery line is OCCUPIED — a plain retrieve here is gated (see
	// dispatch/deadlock_gate_test.go). A buried one must be gated identically.
	lineBin := &bins.Bin{BinTypeID: sc.BinType.ID, Label: "BCAP-LINE-OCC", NodeID: &sc.LineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(lineBin), "occupy the line")

	eng := newTestEngine(t, db, simulator.New())
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID:    "buried-occupied-line",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sc.Payload.Code,
		SourceNode:   sc.Grp.Name,
		DeliveryNode: sc.LineNode.Name,
		Quantity:     1,
	})

	order := testdb.RequireOrder(t, db, "buried-occupied-line")
	children, err := db.ListChildOrders(order.ID)
	testutil.MustNoErr(t, err, "list child orders")

	if order.Status == dispatch.StatusReshuffling || len(children) > 0 {
		t.Fatalf("buried retrieve BYPASSED the dropoff gate: status = %q with %d compound children, "+
			"but the delivery line still holds bin %d.\n"+
			"The compound's retrieve leg delivers to the parent's DeliveryNode and is dispatched by "+
			"AdvanceCompoundOrder, which never checks CheckDropoffCapacity — so this order is now "+
			"committed to driving a bin into an occupied line.",
			order.Status, len(children), lineBin.ID)
	}
	if order.Status != dispatch.StatusQueued {
		t.Fatalf("status = %q, want %q (gated on the occupied line)", order.Status, dispatch.StatusQueued)
	}
}
