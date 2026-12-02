package counters

// Retention for counter_snapshots, the Edge's one unbounded table with a real
// growth driver, on its own schedule (the retention ticker in
// cmd/shingoedge/main.go).

import (
	"database/sql"
	"time"
)

// SnapshotRetention is how long the Edge keeps counter_snapshots: a working
// window, not an archive, and shorter than Core's on purpose. Core keeps 90
// days of cell_part_events, but only the shippable rows (delta > 0, a style),
// without reporting_point_id or operator_confirmed; the Edge keeps what someone
// might have to look at without Core, several times the worst realistic Core
// outage. The table is also the production tick feed's queue: the shipper
// (messaging.TickShipper) sends from it past a cursor, so the window bounds how
// long the feed can be down and still catch up, and a row purged before it
// shipped is a tick Core does not get.
const SnapshotRetention = 14 * 24 * time.Hour

// PurgeOldSnapshots deletes counter_snapshots older than olderThan and returns
// the number deleted. Every row ages out, jumps included: a jump is counted at
// the poll like any delta, so there is nothing left to accept.
//
// There is no index on recorded_at, on size: measured on a restored plant
// database, the index is about 2.2 times the table this window keeps, to save
// about 13 ms on a pass that runs four times a day. The delete's timing came
// out as host noise in either direction, so it argues neither way.
func PurgeOldSnapshots(db *sql.DB, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	// recorded_at is TEXT defaulted from datetime('now') — UTC,
	// second-granularity, 'YYYY-MM-DD HH:MM:SS'. That format sorts
	// lexicographically, so a string comparison is a chronological one, but
	// only if the bound value is rendered in the same shape and zone.
	res, err := db.Exec(`DELETE FROM counter_snapshots WHERE recorded_at < ?`,
		cutoff.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
