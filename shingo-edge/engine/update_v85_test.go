package engine

import (
	"database/sql"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/internal/testdb"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// releaseBefore is the plants' release, the last one before v85: its Edge keeps
// a process's counter in reporting_points and on the process.
const releaseBefore = "v0.24.2"

// asTheReleaseBeforeLeft makes, from a station's file of this build, that
// station's file as releaseBefore keeps it: born on that release's own schema,
// with every row but the counters', which are written as its doors write them. The
// file of this build is only read down to that release's version for its rows.
func asTheReleaseBeforeLeft(t *testing.T, path string) string {
	t.Helper()
	born, err := exec.Command("git", "show", releaseBefore+":shingo-edge/store/schema/baseline.sql").Output()
	if err != nil {
		t.Fatalf("read %s's schema: %v; a shallow clone lacks its tag: git fetch --tags --unshallow", releaseBefore, err)
	}
	_, head, err := store.CheckDatabase(path)
	testutil.MustNoErr(t, err, "this build's version")
	for v := head; v > 74; v-- {
		testutil.MustNoErr(t, store.MigrateDown(path, v), fmt.Sprintf("down %d, for the rows", v))
	}
	old := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+old)
	testutil.MustNoErr(t, err, "the old file")
	defer db.Close()
	db.SetMaxOpenConns(1) // ATTACH is the connection's
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		testutil.MustNoErr(t, err, q)
	}
	exec(string(born))
	exec(`PRAGMA foreign_keys = OFF`)
	exec(`ATTACH ? AS rows_of`, path)
	rows, err := db.Query(`SELECT m.name, group_concat(c.name) FROM sqlite_master m JOIN pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'
		  AND m.name NOT IN ('schema_migrations', 'reporting_points', 'line_counters') GROUP BY m.name`)
	testutil.MustNoErr(t, err, "the release's tables")
	copies := map[string]string{}
	for rows.Next() {
		var table, columns string
		testutil.MustNoErr(t, rows.Scan(&table, &columns), "a table")
		copies[table] = columns
	}
	testutil.MustNoErr(t, rows.Err(), "the release's tables")
	rows.Close()
	for table, columns := range copies {
		exec(`DELETE FROM main.` + table)
		exec(`INSERT INTO main.` + table + ` (` + columns + `) SELECT ` + columns + ` FROM rows_of.` + table)
	}
	exec(`DELETE FROM station_log WHERE kind = 'reading'`)
	exec(`UPDATE processes SET counter_plc_name = 'plc', counter_tag_name = 'COUNTER', counter_enabled = 1`)
	exec(`INSERT INTO reporting_points (id, plc_name, tag_name, style_id, last_count, last_poll_at, last_part_at, last_counted_era, last_counted_id)
		SELECT 1, 'plc', 'COUNTER', active_style_id, 103, '2026-03-04 06:00:00', '2026-03-04 06:00:00', 1, 2 FROM processes`)
	exec(`INSERT INTO line_counters (id, process_id, label, plc_name, tag_name, last_count, last_poll_at)
		SELECT 1, id, 'load station', 'plc', 'STATION', 42, '2026-03-04 06:00:00' FROM processes`)
	return old
}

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
		testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, new(int64(7001)), 0), "the seat")
		testutil.MustNoErr(t, db.SetProcessCounter(pid, "plc", "COUNTER", true, "", true), "the production counter")
		_, err := db.CreateLineCounter(pid, "load station", "plc", "STATION", "")
		testutil.MustNoErr(t, err, "a station counter")
	}, [2]float64{100, 40}, [2]float64{103, 42})

	path = asTheReleaseBeforeLeft(t, path)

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
