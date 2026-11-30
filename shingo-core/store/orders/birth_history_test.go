//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestCreateOrder_TheOrderAndItsBirthRowCommitTogether pins the transaction the
// birth row rests on: orders.Create writes two rows on the QueryRower it is
// handed, so db.CreateOrder, the fixtures' door, hands it a transaction, and a
// failure between the two leaves neither. The failure is forced with a NOT
// VALID CHECK on the birth detail, which leaves existing rows alone and rejects
// the second insert: order row in, history row refused.
func TestCreateOrder_TheOrderAndItsBirthRowCommitTogether(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)

	const uuid = "uuid-birth-atomic"
	_, err := d.DB.Exec(`ALTER TABLE order_history
		ADD CONSTRAINT tmp_refuse_birth_row CHECK (detail <> 'order created') NOT VALID`)
	testutil.MustNoErr(t, err, "arm the history-insert failure")

	o := newPendingOrder(uuid)
	if err := d.CreateOrder(o); err == nil {
		t.Fatal("CreateOrder reported success while its birth history row was refused")
	}

	_, err = d.DB.Exec(`ALTER TABLE order_history DROP CONSTRAINT tmp_refuse_birth_row`)
	testutil.MustNoErr(t, err, "disarm")

	var n int
	testutil.MustNoErr(t, d.DB.QueryRow(`SELECT COUNT(*) FROM orders WHERE edge_uuid=$1`, uuid).Scan(&n),
		"count the order rows")
	if n != 0 {
		t.Fatalf("%d order row(s) survived a failed create — the caller was told creation failed and "+
			"a live order is sitting in the table for the scanner to pick up", n)
	}
}

// TestCreate_WritesABirthHistoryRow pins that every order's timeline has a
// start, whatever status it is born at: orders.Create writes the birth row
// beside the orders table's one INSERT (TestCensus_OrdersTableInsertStatements),
// so no door creates an order without one, and the queue-wait measures anchor
// on it (AvgL1QueueSeconds).
//
// Scar: history was written by transitions alone, so an order born at a status
// (complex intake at `queued`, a compound's legs at `pending`) had no row
// saying it began, and its timeline started at whatever happened next.
func TestCreate_WritesABirthHistoryRow(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	for _, born := range []protocol.Status{protocol.StatusPending, protocol.StatusQueued} {
		o := newPendingOrder("uuid-birth-" + string(born))
		o.Status = born
		testutil.MustNoErr(t, orders.Create(db, o), "create "+string(born))

		rows, err := orders.ListHistory(db, o.ID)
		testutil.MustNoErr(t, err, "list history")
		if len(rows) != 1 {
			var got []string
			for _, r := range rows {
				got = append(got, string(r.Status))
			}
			t.Fatalf("order born %q has %d history rows (%v), want exactly 1 — the birth row", born, len(rows), got)
		}
		if rows[0].Status != born {
			t.Errorf("birth row status = %q, want %q — the row must record the status the order was born at", rows[0].Status, born)
		}
	}
}
