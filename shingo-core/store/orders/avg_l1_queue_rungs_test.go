//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"math"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestAvgL1QueueSeconds_EveryRung pins AvgL1QueueSeconds over one order per
// ladder shape, each with a known history. It feeds the reorder points, so a
// change that moves it is the owner's to rule on, not a re-pin.
//
// Each counts from its earliest acquiring row (pending, queued) to its last
// `dispatched` at or after it; `sourcing` rows stay as history:
//
//	shape                                   rows (seconds from base)                         counts
//	A  wire order, parked queued            pending 0, queued 5, dispatched 15               15
//	B  scanner soft-hold                    pending 0, sourcing 2, dispatched 12             12
//	C  complex, born sourcing               sourcing 0, dispatched 30                        not counted
//	D  immediate dispatch, no wait          pending 0, dispatched 4                          4
//	E  several waits                        pending 0, queued 3, sourcing 8, queued 10,
//	                                        sourcing 20, dispatched 25                       25
//	F  fleet refusal and re-dispatch        pending 0, sourcing 1, dispatched 6,
//	                                        sourcing 7, dispatched 40                        40
//	G  never dispatched                     pending 0, queued 2, cancelled 50                not counted
//	H  a retrieve, not retrieve_empty       pending 0, queued 1, dispatched 90               not counted
//	I  another payload                      pending 0, queued 0, dispatched 500              not counted (PART-A)
//
// Mean over A, B, D, E, F = 96 / 5 = 19.2; F is measured to its last dispatch.
// A `queued` row's code (AssertQueuedCarriesACause) does not enter the mean.
func TestAvgL1QueueSeconds_EveryRung(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	win := orders.LeadTimeRange{Start: base.Add(-time.Hour), End: base.Add(2 * time.Hour)}

	type ev struct {
		status protocol.Status
		off    int // seconds from base
	}
	seed := func(uuid, orderType, payload string, evs ...ev) {
		o := &domain.Order{
			EdgeUUID: uuid, StationUID: "line-1", OrderType: protocol.OrderType(orderType), Status: evs[0].status,
			Quantity: 1, PayloadCode: payload, DeliveryNode: "D", SourceNode: "S",
		}
		testutil.MustNoErr(t, orders.Create(db, o), "create "+uuid)
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM orders WHERE edge_uuid=$1`, uuid).Scan(&id), "id "+uuid)
		// The creation row is stamped at the wall clock; the fixture's history is
		// the one below, so only it is in the window.
		_, err := db.Exec(`DELETE FROM order_history WHERE order_id = $1`, id)
		testutil.MustNoErr(t, err, "clear creation history "+uuid)
		for _, e := range evs {
			_, err := db.Exec(`INSERT INTO order_history (order_id, status, created_at, code)
				VALUES ($1,$2,$3, CASE WHEN $2 = 'queued' THEN 'waiting_for_material' END)`,
				id, string(e.status), base.Add(time.Duration(e.off)*time.Second))
			testutil.MustNoErr(t, err, "hist "+uuid+" "+string(e.status))
		}
	}
	const (
		pending    = protocol.StatusPending
		queued     = protocol.StatusQueued
		sourcing   = protocol.StatusSourcing
		dispatched = protocol.StatusDispatched
		cancelled  = protocol.StatusCancelled
	)

	seed("A", "retrieve_empty", "PART-A", ev{pending, 0}, ev{queued, 5}, ev{dispatched, 15})
	seed("B", "retrieve_empty", "PART-A", ev{pending, 0}, ev{sourcing, 2}, ev{dispatched, 12})
	seed("C", "retrieve_empty", "PART-A", ev{sourcing, 0}, ev{dispatched, 30})
	seed("D", "retrieve_empty", "PART-A", ev{pending, 0}, ev{dispatched, 4})
	seed("E", "retrieve_empty", "PART-A", ev{pending, 0}, ev{queued, 3}, ev{sourcing, 8}, ev{queued, 10},
		ev{sourcing, 20}, ev{dispatched, 25})
	seed("F", "retrieve_empty", "PART-A", ev{pending, 0}, ev{sourcing, 1}, ev{dispatched, 6},
		ev{sourcing, 7}, ev{dispatched, 40})
	seed("G", "retrieve_empty", "PART-A", ev{pending, 0}, ev{queued, 2}, ev{cancelled, 50})
	seed("H", "retrieve", "PART-A", ev{pending, 0}, ev{queued, 1}, ev{dispatched, 90})
	seed("I", "retrieve_empty", "PART-Z", ev{pending, 0}, ev{queued, 0}, ev{dispatched, 500})

	got, err := orders.AvgL1QueueSeconds(db, "PART-A", win)
	testutil.MustNoErr(t, err, "AvgL1QueueSeconds")
	const want = 19.2
	if math.Abs(got-want) > 0.001 {
		t.Fatalf("AvgL1QueueSeconds = %v, want %v (A 15, B 12, D 4, E 25, F 40 over five orders).\n"+
			"This number becomes every reorder point. If a ladder change moved it, that is a ruling "+
			"for the owner: say which shape moved and by how much, don't re-pin it.", got, want)
	}
}
