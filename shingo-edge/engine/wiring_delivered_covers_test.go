package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// TestDeliveredNotBound_TheCheckCoversEveryOrigin: with the older Core's bind
// gone, checkDeliveredCarrier is what makes a delivery the seat doesn't hold
// loud, whoever the event came from. Where the seat holds the carrier, a
// noticed delivery is quiet and one with no order.delivered behind it is
// still said. Never does either move the seat. A delivered with nothing to
// check against is said only for that same origin ("matched no bind path").
//
// Scar: at Hopkinsville two move orders were delivered matching no bind path,
// and the Edge said nothing about either. A delivered with no order.delivered
// behind it and nothing to check against is said ("matched no bind path").
func TestDeliveredNotBound_TheCheckCoversEveryOrigin(t *testing.T) {
	t.Parallel()
	const bin, other = int64(9301), int64(9302)
	for _, c := range []struct {
		name       string
		seated     int64 // 0: empty
		byName     bool  // no process node on the order: the fallback
		notice, no int   // alarms with an order.delivered behind it, and without
	}{
		{"empty seat", 0, false, 1, 1},
		{"another carrier", other, false, 1, 1},
		{"holds it", bin, false, 0, 1},
		{"empty seat, by name", 0, true, 1, 1},
		{"another carrier, by name", other, true, 1, 1},
		{"holds it, by name", bin, true, 0, 1},
		{"nothing to check against", 0, true, 0, 1},
	} {
		for _, fromNotice := range []bool{true, false} {
			db := testEngineDB(t)
			eng := testEngine(t, db)
			eng.wireEventHandlers()
			alarms := captureDeliveredNotBound(eng)
			_, nodeID, _, _ := emptySeat(t, eng, "COV", "PART-COV", 100)
			if c.seated != 0 {
				eng.HandleBinLanded(landing("COV-NODE", c.seated, 1, 70, "PART-COV", 7))
			}
			id, err := db.CreateOrder("uuid-cov", orders.TypeRetrieve, &nodeID, false, 1, "COV-NODE", "", "", protocol.Height{}, false, "", "", "")
			testutil.MustNoErr(t, err, "create order")
			bid := bin
			ev := OrderDeliveredEvent{OrderID: id, OrderUUID: "uuid-cov", OrderType: orders.TypeRetrieve,
				BinID: &bid, DeliveryNode: "COV-NODE", FromNotice: fromNotice}
			if !c.byName {
				ev.ProcessNodeID = &nodeID
			}
			if c.name == "nothing to check against" {
				ev.DeliveryNode = ""
			}
			eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: ev})

			want := c.no
			if fromNotice {
				want = c.notice
			}
			if len(*alarms) != want {
				t.Errorf("%s, notice %v: %d alarms, want %d: %+v", c.name, fromNotice, len(*alarms), want, *alarms)
			}
			gotBin, gotCount := int64(0), runtimeOf(t, eng, nodeID).RemainingUOPCached
			if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID != nil {
				gotBin = *rt.ActiveBinID
			}
			if gotBin != c.seated || (c.seated != 0 && gotCount != 70) {
				t.Errorf("%s, notice %v: seat = bin %d count %d, want %d untouched", c.name, fromNotice, gotBin, gotCount, c.seated)
			}
		}
	}
}

// TestDeliveredNotice_IsItsOwnFactWhateverTheKeySays: an order.delivered with
// no landing_sent is still a notice, and it binds nothing, whatever old
// carrier keys it has.
func TestDeliveredNotice_IsItsOwnFactWhateverTheKeySays(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngineWithOrderBridge(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "NTC", "PART-NTC", 100)
	var seen []OrderDeliveredEvent
	eng.Events.Subscribe(func(evt Event) {
		if p, ok := evt.Payload.(OrderDeliveredEvent); ok {
			seen = append(seen, p)
		}
	})
	id, err := db.CreateOrder("uuid-ntc", orders.TypeRetrieve, &nodeID, false, 1, "NTC-NODE", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusInTransit)), "put the order in transit")

	var d protocol.OrderDelivered
	testutil.MustNoErr(t, json.Unmarshal([]byte(`{"order_uuid":"uuid-ntc","delivered_at":"2026-01-02T03:04:05Z","bin_id":9303,`+
		`"delivery_node":"NTC-NODE","uop_remaining":40,"delta_epoch":2}`), &d), "decode the delivered")
	testutil.MustNoErr(t, eng.orderMgr.HandleDeliveredNotice(&d), "handle the delivered")

	if len(seen) != 1 || !seen[0].FromNotice {
		t.Errorf("delivered events = %+v, want one from the notice", seen)
	}
	if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
		t.Errorf("seat = bin %v count %d, want empty: the delivered bound", rt.ActiveBinID, rt.RemainingUOPCached)
	}
}

// TestDelivered_ABinMovedIntoALoadersWindowKeepsItsParts: a delivery into a
// loader's window binds what Core landed and clears nothing. A full bin a
// person moves back to the window by a Move order stands there with its count
// until somebody taps CLEAR.
func TestDelivered_ABinMovedIntoALoadersWindowKeepsItsParts(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	seedCoreLoader(t, eng, sharedLoaderInfo("DLW-1", "produce", "operator", "PART-DLW", 0, 0))
	procID, err := db.CreateProcess("DLW-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: procID, CoreNodeName: "DLW-1", Code: "DLW-1",
		Name: "DLW-1", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "create the window")
	core.set("DLW-1", true, "PART-DLW")
	order, err := eng.orderMgr.CreateMoveOrder(&nodeID, 1, "DLW-MKT", "DLW-1", true, orders.NoDemand())
	testutil.MustNoErr(t, err, "a person's move into the window")

	eng.HandleBinLanded(protocol.BinLanded{BinID: 77, CoreNodeName: "DLW-1", Count: 40, OrderUUID: order.UUID, PlacedSeq: 1})
	bin := int64(77)
	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{OrderID: order.ID, OrderUUID: order.UUID,
		OrderType: order.OrderType, ProcessNodeID: &nodeID, BinID: &bin, FromNotice: true}})

	core.mu.Lock()
	n := core.clears
	core.mu.Unlock()
	if n != 0 {
		t.Errorf("Core was asked to clear the delivered bin %d time(s), want 0", n)
	}
	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 77 || rt.RemainingUOPCached != 40 {
		t.Errorf("the window holds bin %v with %d, want bin 77 with the 40 Core landed", rt.ActiveBinID, rt.RemainingUOPCached)
	}
}
