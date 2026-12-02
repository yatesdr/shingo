package store

import (
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

// TestBoot_AQueuedOrderStaysQueuedWithItsReason pins that a restart leaves a
// queued order queued, its queue reason beside it. The first open creates the
// schema; the order is written between the two opens, as a running Edge would
// have left it.
//
// Scar: the retired chain ran `UPDATE orders SET status='pending' WHERE
// status='queued'` at every start, unguarded, so an Edge restarted while Core
// held one of its orders under a cause showed it pending until Core's next
// update, its reason read against the wrong status.
func TestBoot_AQueuedOrderStaysQueuedWithItsReason(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "boot.db")

	db, err := Open(dbPath)
	testutil.MustNoErr(t, err, "first open")
	_, err = db.Exec(`INSERT INTO orders (uuid, order_type, status) VALUES ('Q-1', 'retrieve', 'queued')`)
	testutil.MustNoErr(t, err, "seed a queued order")
	testutil.MustNoErr(t, db.SetOrderQueueReason("Q-1", "Waiting for material: P1", "waiting_for_material"),
		"set its queue reason")
	testutil.MustNoErr(t, db.Close(), "close")

	db, err = Open(dbPath)
	testutil.MustNoErr(t, err, "reopen, as a restart does")
	defer db.Close()

	var status, reason, code string
	testutil.MustNoErr(t, db.QueryRow(`SELECT status, queue_reason, queue_code FROM orders WHERE uuid='Q-1'`).
		Scan(&status, &reason, &code), "read back")
	if reason != "Waiting for material: P1" || code != "waiting_for_material" {
		t.Fatalf("the restart cleared the reason (%q, %q); the pin assumes it survives and only the status "+
			"moves — rebuild it", reason, code)
	}

	if status != "queued" {
		t.Fatalf("a queued order came back %q after a restart, want queued: a restart does not change what "+
			"Core is doing with the order, and the reason beside it (%q) has to read against its own status",
			status, reason)
	}
}
