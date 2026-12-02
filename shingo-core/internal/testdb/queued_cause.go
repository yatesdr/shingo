package testdb

import (
	"testing"

	"shingocore/store"
)

// AssertQueuedCarriesACause fails the test for any order_history row into
// `queued` with no code, other than an order's birth row: no `queued` write
// without a code, anywhere. `queued` is where an order rests short of the
// fleet, and the row is where it says why. The lifecycle refuses an uncoded
// one (dispatch.WaitWithoutCause); Open's end-of-test sweep runs this, so every
// test that walks an order through a wait witnesses the refusal on its path.
// The birth row is exempt: a fixture may create an order already `queued`
// (CreateOrder's default) to put it in the scanner's set, and orders.Create
// stamps that INSERT's row with the order's birth status.
func AssertQueuedCarriesACause(t testing.TB, db *store.DB) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT h.order_id, h.id
		  FROM order_history h
		 WHERE h.status = 'queued' AND COALESCE(h.code, '') = ''
		   AND h.id > (SELECT MIN(b.id) FROM order_history b WHERE b.order_id = h.order_id)
		 ORDER BY h.id`)
	if err != nil {
		t.Fatalf("AssertQueuedCarriesACause: scan order_history: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID, rowID int64
		if err := rows.Scan(&orderID, &rowID); err != nil {
			t.Fatalf("AssertQueuedCarriesACause: scan row: %v", err)
		}
		t.Errorf("QUEUED WITHOUT A CAUSE: order %d went to `queued` with no code (order_history row %d). "+
			"A wait says why on its row; find the write that parked it without one.", orderID, rowID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertQueuedCarriesACause: order_history: %v", err)
	}
}
