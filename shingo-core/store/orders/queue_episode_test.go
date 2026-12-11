//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"database/sql"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// episodeCodes returns every history row for an order as (status, code) pairs,
// oldest first — the shape these assertions are about.
func episodeCodes(t *testing.T, db *sql.DB, orderID int64) [][2]string {
	t.Helper()
	rows, err := orders.ListHistory(db, orderID)
	testutil.MustNoErr(t, err, "list history")
	out := make([][2]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, [2]string{string(r.Status), r.Code})
	}
	return out
}

// TestSetQueueDetail_StampsTheEpisodeTheOrderIsRestingIn pins that two waits,
// with a fleet refusal between them, each land on a row of their own at the
// status the order rests in, and the second does not rewrite the first. The
// refusal writes no status (Core's ask writes none and the refusal closes it),
// so the order stays `queued` and the refusal's cause is a park of its own.
//
// Scar: the stamp once wrote onto the order's last `queued` row, so an order
// parked in another status had its cause written onto an earlier, different
// episode, in the time series the starvation work measured by.
func TestSetQueueDetail_StampsTheEpisodeTheOrderIsRestingIn(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-episode-attribution")
	o.Status = protocol.StatusQueued
	testutil.MustNoErr(t, orders.Create(db, o), "create")

	// Episode 1: waiting in the line, under a lane cause.
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Storage is being rearranged", string(protocol.QueueStorageRearranging), "lane-held-traffic"),
		"stamp episode 1")

	// Episode 2: Core asked the fleet for it and the fleet refused. The ask wrote
	// no status and the refusal closed it, so the order is still `queued`; the
	// refusal writes its cause (a park, as DemoteAfterFleetRefusal writes one on
	// an order already queued), and the next hunt is what is now failing.
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"fleet refused", string(protocol.QueueFleetUnavailable), "fleet-error"),
		"the refusal's cause")
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for material: PART-A", string(protocol.QueueWaitingForMaterial), "reserve-holding"),
		"stamp episode 2")

	got := episodeCodes(t, db, o.ID)
	want := [][2]string{
		{string(protocol.StatusQueued), ""},
		{string(protocol.StatusQueued), string(protocol.QueueStorageRearranging)},
		{string(protocol.StatusQueued), string(protocol.QueueFleetUnavailable)},
		{string(protocol.StatusQueued), string(protocol.QueueWaitingForMaterial)},
	}
	if len(got) != len(want) {
		t.Fatalf("history = %v, want each status row and each cause's own row %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("history[%d] = %v, want %v.\n"+
				"A cause must land on the row of the wait it describes — never on a previous episode, "+
				"and never nowhere. Full history: %v", i, got[i], want[i], got)
		}
	}
}

// TestSetQueueDetail_EachCauseChangeIsItsOwnRow pins that two causes within one
// wait are two dated rows. The same cause written again writes nothing:
// dispatch's WriteQueueDetail returns before the store call when nothing
// changed, so a park re-asserted every pass does not append.
//
// Scar: the write once updated the wait's one row, so an order whose cause
// changed within one wait kept no record of the first.
func TestSetQueueDetail_EachCauseChangeIsItsOwnRow(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-episode-repeat")
	o.Status = protocol.StatusQueued
	testutil.MustNoErr(t, orders.Create(db, o), "create")

	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Storage is being rearranged", string(protocol.QueueStorageRearranging), "lane-held-traffic"), "first")
	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for material: PART-A", string(protocol.QueueWaitingForMaterial), "reserve-holding"), "second")

	got := episodeCodes(t, db, o.ID)
	want := [][2]string{
		{string(protocol.StatusQueued), ""},
		{string(protocol.StatusQueued), string(protocol.QueueStorageRearranging)},
		{string(protocol.StatusQueued), string(protocol.QueueWaitingForMaterial)},
	}
	if len(got) != len(want) {
		t.Fatalf("history = %v, want %v — each cause change is its own row", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("history[%d] = %v, want %v (full %v)", i, got[i], want[i], got)
		}
	}
}

// TestSetQueueDetail_ALegacyEpisodeWithNoRowGetsOne pins that a wait on an
// order with no history row, as one created before birth rows has, is recorded
// on a row of its own rather than dropped. The row is dated when the cause was
// written, not when the episode began, so a duration measured from it
// under-reads for those orders.
func TestSetQueueDetail_ALegacyEpisodeWithNoRowGetsOne(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-episode-legacy")
	o.Status = protocol.StatusQueued
	testutil.MustNoErr(t, orders.Create(db, o), "create")
	// The pre-birth-row world: an order resting in an episode with no row.
	_, err := db.Exec(`DELETE FROM order_history WHERE order_id=$1`, o.ID)
	testutil.MustNoErr(t, err, "erase the birth row")

	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for material: PART-A", string(protocol.QueueWaitingForMaterial), "reserve-holding"), "stamp")

	got := episodeCodes(t, db, o.ID)
	want := [][2]string{{string(protocol.StatusQueued), string(protocol.QueueWaitingForMaterial)}}
	if len(got) != 1 || got[0] != want[0] {
		t.Errorf("history = %v, want %v — a cause with no episode row to land on gets one written for it, not dropped", got, want)
	}
}

// TestSetQueueDetail_LeavesATerminalRowAlone pins that a wait written to a
// terminal order touches neither its history (a terminal row's code is a
// protocol.TermCode, the record of how it ended) nor its live queue columns.
//
// Scar: the live columns once had no terminal guard, so a wait written after
// the order ended left it reading "waiting for material" on every board.
func TestSetQueueDetail_LeavesATerminalRowAlone(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-episode-terminal")
	o.Status = protocol.StatusQueued
	testutil.MustNoErr(t, orders.Create(db, o), "create")
	_, err := db.Exec(
		`INSERT INTO order_history (order_id, status, detail, code) VALUES ($1, 'failed', 'gave up', 'no_source_bin')`, o.ID)
	testutil.MustNoErr(t, err, "seed the terminal row")
	_, err = db.Exec(`UPDATE orders SET status='failed' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "terminalize")

	testutil.MustNoErr(t, orders.SetQueueDetail(db, o.ID,
		"Waiting for material: PART-A", string(protocol.QueueWaitingForMaterial), "reserve-holding"), "stamp")

	got := episodeCodes(t, db, o.ID)
	want := [][2]string{
		{string(protocol.StatusQueued), ""},
		{"failed", "no_source_bin"},
	}
	if len(got) != len(want) {
		t.Fatalf("history = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("history[%d] = %v, want %v — a terminal row records how the order ENDED and a queue code must not overwrite it", i, got[i], want[i])
		}
	}

	// And the live columns: a finished order reads no wait.
	var reason, code, cause sql.NullString
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT queue_reason, queue_code, queue_cause FROM orders WHERE id=$1`, o.ID).
		Scan(&reason, &code, &cause), "read the live columns")
	if reason.String != "" || code.String != "" || cause.String != "" {
		t.Errorf("a terminal order carries queue_reason=%q code=%q cause=%q, want all empty. "+
			"The order has ENDED; a wait sentence on its row tells every board it is still waiting "+
			"for something.", reason.String, code.String, cause.String)
	}
}
