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

// TestAvgL1QueueSeconds_TheDoorsShape pins AvgL1QueueSeconds on the shape the
// wire and loader doors write for a retrieve_empty: born `pending` at t0,
// waiting `queued` from t0+Δ (the door's apply, milliseconds on a plant) and
// dispatched at t0+Δ+w. The wait anchors on the earliest acquiring row
// (domain.AcquiringEntryStatuses), the birth row, so it reads Δ + w: an order
// waits from birth. Anchored on the first queued row it would read w. Δ is 3 s
// and w 20 s.
func TestAvgL1QueueSeconds_TheDoorsShape(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	win := orders.LeadTimeRange{Start: base.Add(-time.Hour), End: base.Add(2 * time.Hour)}
	const delta, wait = 3, 20

	o := &domain.Order{EdgeUUID: "door-shape", StationUID: "line-1", OrderType: protocol.OrderTypeRetrieveEmpty,
		Status: protocol.StatusPending, Quantity: 1, PayloadCode: "PART-A", DeliveryNode: "D", SourceNode: "S"}
	testutil.MustNoErr(t, orders.Create(db, o), "create")
	var id int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM orders WHERE edge_uuid = 'door-shape'`).Scan(&id), "id")
	// The creation row carries the wall clock; this fixture's history is the one below.
	_, err := db.Exec(`DELETE FROM order_history WHERE order_id = $1`, id)
	testutil.MustNoErr(t, err, "clear creation history")
	for _, h := range []struct {
		status protocol.Status
		code   string
		off    int
	}{
		{protocol.StatusPending, "", 0},
		{protocol.StatusQueued, string(protocol.QueueWaitingForMaterial), delta},
		{protocol.StatusDispatched, "", delta + wait},
	} {
		_, err := db.Exec(`INSERT INTO order_history (order_id, status, code, created_at) VALUES ($1, $2, $3, $4)`,
			id, string(h.status), h.code, base.Add(time.Duration(h.off)*time.Second))
		testutil.MustNoErr(t, err, "history "+string(h.status))
	}

	got, err := orders.AvgL1QueueSeconds(db, "PART-A", win)
	testutil.MustNoErr(t, err, "AvgL1QueueSeconds")
	if math.Abs(got-(delta+wait)) > 0.001 {
		t.Fatalf("AvgL1QueueSeconds = %v, want %d (Δ %d + w %d): the wait starts at birth. "+
			"If it reads %d the anchor is still the first queued row; anything else is a stop for the owner",
			got, delta+wait, delta, wait, wait)
	}
}
