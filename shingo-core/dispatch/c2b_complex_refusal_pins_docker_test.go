//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// The complex door's failures go through the plain path's one door
// (DemoteAfterFleetRefusal), and `fleet_failed` is written for nothing the
// fleet never saw. The fleet refusal itself is
// TestC2bPin_AComplexOrderTheFleetRefusesRequeues (complex_dispatch_char_test.go).

// c2bComplexOrder is a fully sourceable solo complex order: a pickup at storage
// and a drop at a line, nothing gated.
func c2bComplexOrder(t *testing.T, uuid string) (*Dispatcher, *mockEmitter, *orders.Order, func() *orders.Order) {
	t.Helper()
	db := testDB(t)
	storageNode, lineNode, bp := testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	testdb.CreateBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-"+uuid)
	order := &orders.Order{
		EdgeUUID:     uuid,
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusQueued,
		Quantity:     1,
		PayloadCode:  bp.Code,
		SourceNode:   storageNode.Name,
		DeliveryNode: lineNode.Name,
		ProcessNode:  storageNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + storageNode.Name + `"},` +
			`{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	reload := func() *orders.Order {
		o, err := db.GetOrder(order.ID)
		return testutil.Must(t, o, err, "reload the complex order")
	}
	return d, emitter, order, reload
}

// TestC2bPin_AComplexOrderThatLosesItsCASIsLeftToItsOwner: between this pass's
// read and its hand, a second dispatcher's hand takes the order and opens its
// ask (the pre-hand seam stands in for it). The hand's ask CAS loses and
// returns ConcurrentTransition: nothing held, nothing sent, no failure emitted,
// as the plain path yields (Scanner.yieldLostHand).
//
// Scar: the complex door once fell through to failOrderInternal("fleet_failed")
// and emitted a failure for an order the fleet never saw and another caller
// owned.
func TestC2bPin_AComplexOrderThatLosesItsCASIsLeftToItsOwner(t *testing.T) {
	t.Parallel()
	d, emitter, order, reload := c2bComplexOrder(t, "c2b-lost-cas")
	const winnerJob = "sg-c2b-lost-cas-winner"
	d.SetPreHandHook(func(orderID int64) {
		if orderID == order.ID {
			// The winner's hand, as it commits: its ask's CAS (the order keeps
			// its status), the bin's claim and its confirmed row. The winner is
			// stopped inside its create, so its ask stays open.
			res, err := d.db.DB.Exec(`UPDATE orders SET asked_vendor_order_id = $2
				WHERE id = $1 AND status = $3 AND asked_vendor_order_id = ''`, orderID, winnerJob, string(StatusQueued))
			testutil.MustNoErr(t, err, "the winner opens its ask")
			if n, rerr := res.RowsAffected(); rerr != nil || n != 1 {
				t.Fatalf("the winner's ask CAS matched %d rows (%v), want 1", n, rerr)
			}
			testdb.ExpectAskLeftOpen(t, "the winning dispatcher is stopped inside its create")
			_, err = d.db.DB.Exec(`UPDATE bins SET claimed_by = $1 WHERE label = $2`, orderID, "BIN-c2b-lost-cas")
			testutil.MustNoErr(t, err, "the winner claims the bin")
			_, err = d.db.DB.Exec(`UPDATE reservations SET state = 'confirmed' WHERE order_id = $1 AND resource_kind = 'bin'`, orderID)
			testutil.MustNoErr(t, err, "the winner confirms its row")
		}
	})

	_ = d.DispatchPreparedComplex(order)

	var violations []string
	for _, f := range emitter.failed {
		if f.orderID == order.ID {
			violations = append(violations, fmt.Sprintf("a failure (%s) was emitted for order %d, which "+
				"another caller already owned", f.errorCode, f.orderID))
		}
	}
	if after := reload(); after.Status != StatusQueued || after.AskedVendorOrderID != winnerJob {
		violations = append(violations, fmt.Sprintf("the winner's row reads %s asking for %q, not %s asking for %q",
			after.Status, after.AskedVendorOrderID, StatusQueued, winnerJob))
	}
	if len(violations) != 0 {
		t.Fatalf("the loser touched the winner's order: %v", violations)
	}
}

// TestComplexWait_NamesTheWaitingStepsOwnPart: a tool change takes the old part's
// bin home and brings the new part's, on one order that carries the old part.
// With none of the new part in the market the wait names the new part, not the
// one the order carries; a step that names no part waits for the order's.
func TestComplexWait_NamesTheWaitingStepsOwnPart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, step, want string }{
		{"the step names its part", "CW-NEW", "Step 2: Waiting for material: CW-NEW in CW-GRP"},
		{"the step names none", "", "Step 2: Waiting for material: CW-OLD in CW-GRP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			d, _ := newTestDispatcherWithResolver(t, db)
			grp, _, _, _ := staleDigLane(t, db, "CW")
			for _, code := range []string{"CW-OLD", "CW-NEW"} {
				testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, UOPCapacity: 100}), "payload")
			}
			line, home := lineNode(t, db, "CW-LINE"), lineNode(t, db, "CW-HOME")
			testdb.CreateBinAtNode(t, db, "CW-OLD", line.ID, "CW-B1")
			d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
				OrderUUID: "cw", PayloadCode: "CW-OLD", ProcessNode: line.Name, Quantity: 1,
				Steps: []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: line.Name}, {Action: protocol.ActionDropoff, Node: home.Name},
					{Action: protocol.ActionPickup, Node: grp.Name, PayloadCode: tc.step}, {Action: protocol.ActionDropoff, Node: line.Name},
				},
			})
			o := testdb.RequireOrder(t, db, "cw")
			_ = d.DispatchPreparedComplex(o) // the scanner's tick; a wait comes back as an error
			if o = testdb.RequireOrder(t, db, "cw"); o.QueueReason != tc.want {
				t.Errorf("the order reads %s, %q; want it waiting, %q", o.Status, o.QueueReason, tc.want)
			}
		})
	}
}
