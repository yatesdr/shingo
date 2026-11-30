package reconciliation

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
	"shingo/protocol"
	"shingo/protocol/testutil"
)

// openAnomalyDB creates a fresh SQLite DB with just enough of the orders table
// for ListAnomalies' stuck-order query. The real schema is built by migrations
// that need the whole edge; this is the narrow slice the query reads.
func openAnomalyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "anomaly.db"))
	testutil.MustNoErr(t, err, "open sqlite")
	t.Cleanup(func() { db.Close() })

	_, err = db.Exec(`
CREATE TABLE orders (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    uuid        TEXT NOT NULL,
    status      TEXT NOT NULL,
    queue_code  TEXT NOT NULL DEFAULT '',
    updated_at  TEXT NOT NULL
);
CREATE TABLE outbox (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    status       TEXT NOT NULL DEFAULT 'pending',
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL DEFAULT (datetime('now'))
);`)
	testutil.MustNoErr(t, err, "create schema")
	return db
}

// TestListAnomalies_MaterialWaitGetsTheLongerBound pins the Edge's two bounds
// (docs/sweeps-and-monitors.md, "Edge — the anomaly board's staleness bounds"):
// a material wait gets two hours, everything else thirty minutes, keyed on the
// queue code because the cause does not cross the wire. A lane wait (s-lane)
// takes the short bound; every wait rests in queued, as the rows say.
//
// Scar: the bound was keyed on the status rung, with sourcing kept short; while
// complex orders rested in sourcing as they re-shopped, every ordinary complex
// material wait would have alarmed at thirty minutes.
func TestListAnomalies_MaterialWaitGetsTheLongerBound(t *testing.T) {
	t.Parallel()
	db := openAnomalyDB(t)

	mk := func(uuid, status, code, age string) {
		_, err := db.Exec(
			`INSERT INTO orders (uuid, status, queue_code, updated_at) VALUES (?, ?, ?, datetime('now', ?))`,
			uuid, status, code, age)
		testutil.MustNoErr(t, err, "insert "+uuid)
	}

	// An hour old, waiting on material: under the two-hour bound either way.
	mk("m-young", string(protocol.StatusQueued), string(protocol.QueueWaitingForMaterial), "-1 hours")
	// Three hours on material: over it.
	mk("m-old", string(protocol.StatusQueued), string(protocol.QueueWaitingForMaterial), "-3 hours")
	// An hour dispatched with no code: the 30-minute bound applies.
	mk("d-old", string(protocol.StatusDispatched), "", "-1 hours")
	// An hour waiting on a lane: the short bound.
	mk("s-lane", string(protocol.StatusQueued), string(protocol.QueueStorageRearranging), "-1 hours")

	anomalies, err := ListAnomalies(db)
	testutil.MustNoErr(t, err, "ListAnomalies")

	flagged := map[string]bool{}
	for _, a := range anomalies {
		if a.Issue == "active_order_stuck" {
			flagged[a.OrderUUID] = true
		}
	}

	if flagged["m-young"] {
		t.Error("an order waiting an hour on material was flagged — a board that fires on ordinary " +
			"material churn is a board people learn to ignore")
	}
	if !flagged["m-old"] {
		t.Error("an order waiting three hours on material raised nothing — nothing else on the Edge " +
			"reports a waiting order")
	}
	if !flagged["d-old"] {
		t.Error("a dispatched order stale for an hour was not flagged; the longer bound must apply " +
			"to material waits ONLY, not widen to every row")
	}
	if !flagged["s-lane"] {
		t.Error("an order waiting an hour on a LANE was not flagged. The bound reads the " +
			"code, not the rung: a corridor that has not cleared in half an hour is a throughput " +
			"problem somebody should see, whatever rung the order is standing on.")
	}
}
