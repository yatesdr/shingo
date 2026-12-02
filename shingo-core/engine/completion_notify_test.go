//go:build docker

package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestRegression_OrderCompletedNotifiesEdge: Core tells the Edge when it
// confirms an order itself, as it does for a cancel or a failure
// (TestRegression_OrderFailedNotifiesEdge). Core confirms behind the Edge's
// back from several sites (the stuck-delivered sweep, the compound-child
// auto-confirm, a landed window pull, the operator force-confirm), and each
// goes through ConfirmReceipt's status write, which queues the station's
// `confirmed` in its own transaction; this drives the force-confirm.
//
// Scar: at Springfield 115 of 331 swap legs over 14 days were confirmed by
// Core's stuck-delivered sweep, and each Edge row stayed `delivered` until the
// next Edge restart; one finished order stayed in a line's active list, where
// the operator-station modal showed it as the next changeover's blocker.
func TestRegression_OrderCompletedNotifiesEdge(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "regr-complete-edge-uuid"
		o.StationUID = "line-1"
		o.Status = protocol.StatusDelivered
	})
	testutil.MustNoErr(t, eng.ForceConfirmDelivered(o.ID, "regr"), "force-confirm the delivered order")

	var confirmed int
	for _, u := range updatesAfter(t, db, o.EdgeUUID, 0) {
		if u.Status == string(protocol.StatusConfirmed) {
			confirmed++
		}
	}
	if confirmed != 1 {
		t.Errorf("order.update confirmed in outbox for line-1 after Core confirmed the order: %d, want 1 — "+
			"Core completed an order and told Edge nothing, so the Edge row strands at 'delivered'", confirmed)
	}
}

// TestRegression_OrderCompletedSkipsEmptyEdgeUUID — Core-internal orders
// (synthetic reshuffle parents, auto-return legs) have no Edge counterpart, so
// the write's tell must skip them rather than address an envelope to nobody
// (store queueTellTx: no edge uuid, no tell). Mirrors
// TestRegression_OrderFailedSkipsEmptyEdgeUUID. The confirm's own write tells,
// so the confirm is what is driven.
func TestRegression_OrderCompletedSkipsEmptyEdgeUUID(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.Status = "", "line-1", protocol.StatusDelivered // Core-internal order
	})
	if _, err := eng.Dispatcher().Lifecycle().ConfirmReceipt(o, "line-1", "confirmed", 0); err != nil {
		t.Fatalf("confirm the internal order: %v", err)
	}

	var count int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE msg_type = 'order.update'`).Scan(&count), "query outbox")
	if count != 0 {
		t.Errorf("outbox has %d order.update messages, want 0 — empty EdgeUUID should skip Edge notification", count)
	}
}
