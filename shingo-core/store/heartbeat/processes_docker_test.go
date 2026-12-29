//go:build docker

package heartbeat_test

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/footprint"
)

// TestFootprint_ProcessesManagedOverFixture pins the reader of the readings
// that is not the heartbeat math: the Overview's "processes managed" count
// (Footprint), read from Core's copy of each station's log. The rows go in by
// plain SQL as the copy's readings history, so the fixture does not depend on
// the log page's path. Live readings add to it as they count
// (stationlog.CountsSQL): a closed era's from its close do (stn-c's processes
// 11 and 14, 5 in all), a counter's first count since the close (marked,
// process 13) does not, nor does a station counter's read.
func TestFootprint_ProcessesManagedOverFixture(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	now := time.Now().UTC().Truncate(time.Second)
	type row struct {
		cell        string
		ago         time.Duration
		edgeID      int64
		proc, style int64
	}
	rows := []row{
		{"stn-a", 50 * time.Minute, 1, 7, 3},
		{"stn-a", 40 * time.Minute, 2, 7, 4},
		{"stn-a", 30 * time.Minute, 3, 7, 4},
		{"stn-a", 20 * time.Minute, 4, 9, 5},
		{"stn-b", 10 * time.Minute, 1, 7, 3}, // same process id, other station
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
			VALUES ($1, -1, $2, 'reading', jsonb_build_object('process', $3::bigint, 'style', $4::bigint, 'value', 0,
			'delta', 1, 'at', $5::text), $6)`, r.cell, r.edgeID, r.proc, r.style,
			now.Add(-r.ago).Format(protocol.LogTimeLayout), now.Add(-r.ago)); err != nil {
			t.Fatalf("seed the copy: %v", err)
		}
	}
	_, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES
		('stn-c', 1, 6, 'reading', '{"process": 11, "point": 4, "style": 3, "value": 0, "delta": 1, "at": "x"}'),
		('stn-c', 1, 7, 'reading', '{"process": 14, "point": 6, "style": 3, "value": 0, "delta": 1, "at": "x"}'),
		('stn-c', 2, 1, 'reading', '{"process": 12, "counter": 2, "style": 3, "value": 0, "delta": 1, "at": "x"}'),
		('stn-c', 2, 2, 'reading', '{"process": 13, "point": 5, "style": 3, "value": 0, "delta": 1, "at": "x"}')`)
	testutil.MustNoErr(t, err, "live readings: a closed era's from its close, a station counter's, and a first since")
	_, err = db.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before) VALUES ('stn-c', 1, 6)`)
	testutil.MustNoErr(t, err, "close the era before it")
	_, err = db.Exec(`INSERT INTO station_log_first_since_close (station_uid, era, id) VALUES ('stn-c', 2, 2)`)
	testutil.MustNoErr(t, err, "mark era 2's row 2 a first count since the close")

	fp, err := footprint.Get(db.DB, time.UTC, "", nil)
	testutil.MustNoErr(t, err, "footprint.Get")
	if fp.ProcessesManaged != 5 {
		t.Errorf("ProcessesManaged = %d, want 5 distinct (cell, process) pairs: the history's 3 and stn-c's 11 and 14",
			fp.ProcessesManaged)
	}
}
