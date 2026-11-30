//go:build docker

package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestTerminalizeOrder_AnomalyAndDetailByStatus pins two INDEPENDENT invariants
// of the terminal chokepoint:
//
//   - error_detail is terminal-type-dependent: suppressed for the clean success
//     'confirmed', persisted (the failure/skip reason) for every other terminal.
//   - the _TRANSIT anomaly stamp is NOT terminal-type-dependent: a bin still
//     claimed by the order and parked at _TRANSIT at terminal time never arrived,
//     so it is stamped anomalous for EVERY terminal — including confirmed, whose
//     delivery-arrival can fail and leave the bin stranded (the completion
//     safety-net can't recover it once this chokepoint clears claimed_by). A bin
//     that reached a real node is never stamped, whatever the terminal (the
//     stamp matches zero rows on the happy path).
func TestTerminalizeOrder_AnomalyAndDetailByStatus(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	// _TRANSIT is seeded by the schema; the anomaly stamp filters bins parked there.
	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID), "lookup _TRANSIT")
	// A real (non-_TRANSIT) node standing in for a delivery destination.
	dest := &nodes.Node{Name: "DEST-SLOT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest node")

	// terminalize parks a freshly-claimed bin at parkNodeID under a new order,
	// drives that order to the given terminal, and returns the resulting
	// error_detail and whether the bin's anomaly_at was stamped.
	seq := 0
	terminalize := func(t *testing.T, status protocol.Status, detail string, parkNodeID int64) (sql.NullString, bool) {
		t.Helper()
		seq++
		order := testdb.CreateOrder(t, db)
		bin := testdb.CreateBinAtNode(t, db, "PART-A", parkNodeID, fmt.Sprintf("BIN-%s-%d", status, seq))
		testdb.ClaimBinForTest(t, db, bin.ID, order.ID)
		_, terr := db.TerminalizeOrder(order.ID, status, detail)
		testutil.MustNoErr(t, terr, "TerminalizeOrder "+string(status))

		var gotStatus string
		var errDetail sql.NullString
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT status, error_detail FROM orders WHERE id=$1`, order.ID).Scan(&gotStatus, &errDetail), "read order")
		if gotStatus != string(status) {
			t.Fatalf("status = %q, want %q", gotStatus, status)
		}
		var anomalyAt sql.NullTime
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT anomaly_at FROM bins WHERE id=$1`, bin.ID).Scan(&anomalyAt), "read bin anomaly")
		return errDetail, anomalyAt.Valid
	}

	// error_detail by terminal — bin parked at a REAL dest node, so the anomaly
	// stamp matches zero rows and each case also proves a delivered bin is never
	// flagged, whatever the terminal.
	t.Run("error_detail (bin at real node, never anomalous)", func(t *testing.T) {
		cases := []struct {
			status protocol.Status
			detail string
			want   string
		}{
			{protocol.StatusFailed, "fleet rejected order", "fleet rejected order"},
			{protocol.StatusCancelled, "operator cancelled", "operator cancelled"},
			{protocol.StatusSkipped, "no bin at any pickup node", "no bin at any pickup node"},
			{protocol.StatusConfirmed, "delivered 5/5", ""}, // suppressed for the clean success
		}
		for _, c := range cases {
			t.Run(string(c.status), func(t *testing.T) {
				d, anom := terminalize(t, c.status, c.detail, dest.ID)
				if d.String != c.want {
					t.Errorf("error_detail = %q, want %q", d.String, c.want)
				}
				if anom {
					t.Errorf("bin at real node stamped anomalous on %s, want NOT stamped", c.status)
				}
			})
		}
	})

	// _TRANSIT-stranded bin — anomalous for EVERY terminal. This is the confirmed
	// regression fix: pre-Option-1 only the failure terminals stamped, so a
	// confirmed order whose arrival failed left its bin at _TRANSIT untimestamped
	// (buried at the bottom of the operator anomalies list, no "released
	// mid-flight" signal).
	t.Run("stranded _TRANSIT bin is anomalous for every terminal", func(t *testing.T) {
		for _, status := range []protocol.Status{
			protocol.StatusFailed, protocol.StatusCancelled, protocol.StatusSkipped, protocol.StatusConfirmed,
		} {
			t.Run(string(status), func(t *testing.T) {
				_, anom := terminalize(t, status, "reason", transitID)
				if !anom {
					t.Errorf("stranded _TRANSIT bin NOT stamped anomalous on %s, want stamped", status)
				}
			})
		}
	})
}

// TestTerminalizeOrder_ConcurrentTerminalizers pins the compare-and-swap on the
// terminal chokepoint.
//
// Two callers can each hold a snapshot showing a live order and both pass
// lifecycle's guard — an operator cancel racing a scanner fail is the everyday
// pair. Unguarded, the second write flipped an already-terminal order to a
// different terminal, added a second terminal row to its audit trail, and fired
// a second actionMap entry for one order.
//
// The subtle half: the LOSER must still release this order's holds and commit.
// Every release is keyed on the order id and idempotent, so running them twice
// is a no-op — but returning early would strand a claim on a bin forever, which
// is precisely the leak this chokepoint exists to prevent. Idempotent release
// is an invariant here, not luck.
func TestTerminalizeOrder_ConcurrentTerminalizers(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID), "lookup _TRANSIT")

	order := testdb.CreateOrder(t, db)
	bin := testdb.CreateBinAtNode(t, db, "PART-A", transitID, "BIN-CAS-RACE")
	testdb.ClaimBinForTest(t, db, bin.ID, order.ID)

	// First terminalizer wins.
	won, err := db.TerminalizeOrder(order.ID, protocol.StatusCancelled, "operator cancel")
	testutil.MustNoErr(t, err, "first TerminalizeOrder")
	if !won {
		t.Fatal("first terminalizer must win")
	}

	// Second terminalizer, from its own stale non-terminal snapshot, loses.
	won2, err := db.TerminalizeOrder(order.ID, protocol.StatusFailed, "scanner fail")
	testutil.MustNoErr(t, err, "second TerminalizeOrder")
	if won2 {
		t.Error("second terminalizer must NOT win — terminal states are absorbing")
	}

	// The winner's status stands; the loser did not overwrite it.
	var status, errDetail string
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT status, error_detail FROM orders WHERE id=$1`, order.ID).Scan(&status, &errDetail), "read order")
	if status != string(protocol.StatusCancelled) {
		t.Errorf("status = %q, want %q — the loser overwrote the winner", status, protocol.StatusCancelled)
	}
	if errDetail != "operator cancel" {
		t.Errorf("error_detail = %q, want the winner's reason", errDetail)
	}

	// Exactly one terminal history row — the loser must not double-audit.
	var terminalRows int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM order_history WHERE order_id=$1 AND status IN ('cancelled','failed')`,
		order.ID).Scan(&terminalRows), "count history")
	if terminalRows != 1 {
		t.Errorf("terminal history rows = %d, want 1", terminalRows)
	}

	// And the holds are released — by whichever call got there, but released.
	var claimedBy sql.NullInt64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT claimed_by FROM bins WHERE id=$1`, bin.ID).Scan(&claimedBy), "read bin claim")
	if claimedBy.Valid {
		t.Errorf("bin still claimed by order %d — a refused terminalize stranded the hold", claimedBy.Int64)
	}
}

// TestTerminalizeOrder_TheWaitGoesWithTheOrder pins that a terminal write clears
// the order's live wait (queue_reason, queue_code, queue_cause), so no board
// says a finished order is still waiting. The order is parked with a wait the
// way the dispatch formatter parks one (SetOrderQueueDetail), then cancelled.
//
// Scar: a dig leg dissolved mid-park in the sim went terminal still reading
// "Waiting for a slot": nothing cleared the queue columns at the end.
func TestTerminalizeOrder_TheWaitGoesWithTheOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	order := testdb.CreateOrder(t, db)
	testutil.MustNoErr(t, db.SetOrderQueueDetail(order.ID, "Waiting for a slot",
		protocol.QueueWaitingForSlot, "no-shuffle-slot"), "park the order with a wait")

	won, err := db.TerminalizeOrder(order.ID, protocol.StatusCancelled, "operator cancel")
	testutil.MustNoErr(t, err, "TerminalizeOrder")
	if !won {
		t.Fatal("the terminalize must land on a live order")
	}

	var reason string
	var code, cause sql.NullString
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT queue_reason, queue_code, queue_cause FROM orders WHERE id=$1`,
		order.ID).Scan(&reason, &code, &cause), "read the queue columns")
	if reason != "" || code.Valid || cause.Valid {
		t.Errorf("a cancelled order still reads its wait: reason %q, code %v, cause %v; "+
			"TerminalizeOrderWithReason's status write should clear all three", reason, code, cause)
	}
}

// TestRetireReshuffleRestoreOrders_CancelsAStrayAndItsChild: the boot sweep
// (engine_lifecycle.go) cancels a non-terminal reshuffle_restore parent and its
// non-terminal child through the terminal chokepoint, and a second run finds
// nothing. It replaces store's deleted TestRetireReshuffleRestore_CancelsStray, which
// sat in migrations_retire_test.go and ran no migration; the engine's tell pin
// (TestStatusTellPin_RowsPerTypedWriter/RetireReshuffleRestoreOrders) asserts
// the stations are told.
func TestRetireReshuffleRestoreOrders_CancelsAStrayAndItsChild(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = protocol.OrderTypeReshuffleRestore
		o.Status = protocol.StatusReshuffling
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Status = protocol.StatusQueued
	})

	n, err := db.RetireReshuffleRestoreOrders()
	testutil.MustNoErr(t, err, "retire")
	if n != 2 {
		t.Fatalf("cancelled = %d, want 2 (parent + child)", n)
	}
	for _, id := range []int64{parent.ID, child.ID} {
		got, err := db.GetOrder(id)
		testutil.MustNoErr(t, err, "read order")
		if got.Status != protocol.StatusCancelled {
			t.Errorf("order %d status = %q, want cancelled", id, got.Status)
		}
	}
	if n2, err := db.RetireReshuffleRestoreOrders(); err != nil || n2 != 0 {
		t.Errorf("second run cancelled %d (err %v), want 0", n2, err)
	}
}

// TestRetireReshuffleRestoreOrders_LeavesACleanDatabaseAlone: with no
// reshuffle_restore order, the sweep cancels nothing and the live order beside
// it stays live. It replaces store's deleted TestRetireReshuffleRestore_NoOpClean.
func TestRetireReshuffleRestoreOrders_LeavesACleanDatabaseAlone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	live := testdb.CreateOrder(t, db) // a normal retrieve: must be left alone
	n, err := db.RetireReshuffleRestoreOrders()
	testutil.MustNoErr(t, err, "retire")
	if n != 0 {
		t.Fatalf("cancelled = %d on a clean DB, want 0", n)
	}
	got, err := db.GetOrder(live.ID)
	testutil.MustNoErr(t, err, "read order")
	if got.Status != live.Status {
		t.Errorf("the live order reads %q after the sweep, want %q", got.Status, live.Status)
	}
}
