package engine

import (
	"database/sql"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/internal/testdb"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// TestUpdate_TheStrokesOverV85CountOnce: a station's file as the release before
// v85 left it, its production counter number 1 in the log and a station counter
// number 1 too, starts on this build after both counters moved. Each counter's
// first read counts what it moved by, once, as a start's catch-up, under the
// number the log had for it; the next read counts only what came after.
func TestUpdate_TheStrokesOverV85CountOnce(t *testing.T) {
	t.Parallel()
	path := testdb.Path(t)
	// run starts the file as a station's start does and passes the poll over
	// each reading, then closes it.
	run := func(before func(db *store.DB), reads ...[2]float64) {
		db, err := store.Open(path)
		testutil.MustNoErr(t, err, "open the station's file")
		defer db.Close()
		if before != nil {
			before(db)
		}
		cfg := &config.Config{StationUID: "edge.a"}
		eng := New(Config{AppConfig: cfg, DB: db})
		eng.SetInventoryDeltaSink(&fakeDeltaSink{})
		eng.hourlyTracker = NewHourlyTracker(db)
		mgr := plc.NewManager(db, cfg.WarLink, 0, 100, &plcEmitter{bus: eng.Events, eng: eng}, nil)
		for _, v := range reads {
			mgr.SetTagValueForTest("plc", "COUNTER", v[0])
			mgr.SetTagValueForTest("plc", "STATION", v[1])
			mgr.PollPassForTest()
		}
	}
	run(func(db *store.DB) {
		pid, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
		testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, binPtr(7001), 0), "the seat")
		testutil.MustNoErr(t, db.SetProcessCounter(pid, "plc", "COUNTER", true, "", true), "the production counter")
		_, err := db.CreateLineCounter(pid, "load station", "plc", "STATION", "")
		testutil.MustNoErr(t, err, "a station counter")
	}, [2]float64{100, 40}, [2]float64{103, 42})

	testutil.MustNoErr(t, store.MigrateDown(path, 85), "the file as the release before left it")
	old, err := sql.Open("sqlite", "file:"+path)
	testutil.MustNoErr(t, err, "open the old file")
	for _, s := range []string{
		`UPDATE line_counters SET id = 1`,
		`DELETE FROM station_log WHERE kind = 'reading'`,
	} {
		_, err := old.Exec(s)
		testutil.MustNoErr(t, err, s)
	}
	testutil.MustNoErr(t, old.Close(), "close it")

	run(nil, [2]float64{108, 45}, [2]float64{109, 45})

	db, err := store.OpenMigrated(path)
	testutil.MustNoErr(t, err, "open the file again")
	defer db.Close()
	rows, err := db.Query(`SELECT 'point ' || COALESCE(json_extract(body, '$.point'), 0) || ' counter ' ||
		COALESCE(json_extract(body, '$.counter'), 0) || ' +' || json_extract(body, '$.delta') || ' ' ||
		COALESCE(json_extract(body, '$.catch_up'), '-') FROM station_log WHERE kind = 'reading' ORDER BY era, id`)
	testutil.MustNoErr(t, err, "the readings since the update")
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "a reading")
		got = append(got, s)
	}
	testutil.MustNoErr(t, rows.Err(), "the readings")
	want := []string{
		"point 1 counter 0 +5 " + stationlog.CatchUpStart,
		"point 0 counter 1 +3 " + stationlog.CatchUpStart,
		"point 1 counter 0 +1 -",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the readings after the update are %q, want %q: each counter counts what it moved by over the "+
			"update once, under the number it had", got, want)
	}
	var held int
	testutil.MustNoErr(t, db.QueryRow(`SELECT remaining_uop_cached FROM process_node_runtime_states`).Scan(&held), "the seat's count")
	if held != 9 {
		t.Errorf("the cart holds %d, want 9: 3 before the update, 5 over it and 1 after", held)
	}
}
