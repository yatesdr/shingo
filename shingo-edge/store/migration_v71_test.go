package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingoedge/store/stationlog"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// v71Fixture is a v70 file with what an Edge on the old stream holds: two
// processes' points, snapshots across the 14 days kept and one older, and the
// tick shipper's cursor at cursor (none when 0), which v71 does not read. It
// returns the path and the unix ms of the newest snapshot.
func v71Fixture(t *testing.T, cursor int64) (string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v71.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 70; v-- {
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v70")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v70 file")
	defer raw.Close()
	now := time.Now().UTC().Truncate(time.Second)
	sqlTime := func(d time.Duration) string { return now.Add(-d).Format("2006-01-02 15:04:05") }
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() + 123 }
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V71'), (2, 'PROC-V71-B')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'STYLE-V71'), (2, 2, 'STYLE-V71-B')`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name) VALUES (11, 1, 'PLC-V71', 'Count'), (12, 2, 'PLC-V71', 'CountB')`,
	} {
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	snap := func(id, point, value, delta int64, anomaly any, age time.Duration, withMS bool, process, style any, catid string) {
		var recMS any
		if withMS {
			recMS = ms(age)
		}
		_, err := raw.Exec(`INSERT INTO counter_snapshots (id, reporting_point_id, count_value, delta, anomaly,
			operator_confirmed, recorded_at, recorded_ms, process_id, style_id, catid) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
			id, point, value, delta, anomaly, sqlTime(age), recMS, process, style, catid)
		testutil.MustNoErr(t, err, "a snapshot")
	}
	snap(1, 11, 100, 1, nil, 15*24*time.Hour, true, 1, 1, "1001")  // older than the 14 days kept
	snap(2, 11, 50, 0, nil, 13*24*time.Hour, false, nil, nil, "")  // before the stamp columns
	snap(3, 11, 51, 1, nil, 3*time.Hour, true, 1, 1, "1001")       // published as a tick
	snap(4, 12, 900, 5, "jump", 2*time.Hour, true, 2, 2, "")       // a jump, no CATID
	snap(5, 11, 52, 1, nil, time.Hour, true, 1, 0, "")             // no style: never shipped
	snap(6, 11, 0, 0, "reset", 30*time.Minute, true, 1, 1, "1001") // a reset: never shipped
	snap(7, 11, 1, 1, nil, 10*time.Minute, true, 1, 1, "1001")     // above the cursor
	snap(8, 12, 901, 1, nil, 5*time.Minute, true, 2, 2, "2001")    // above the cursor
	if cursor > 0 {
		_, err := raw.Exec(`INSERT INTO production_tick_cursor (id, last_id) VALUES (1, ?)`, cursor)
		testutil.MustNoErr(t, err, "the tick shipper's cursor")
	}
	return path, ms(5 * time.Minute)
}

// v71History is the readings history's rows as id:body, in id order.
func v71History(t *testing.T, q interface {
	Query(string, ...any) (*sql.Rows, error)
}) []string {
	t.Helper()
	rows, err := q.Query(`SELECT id, kind, body FROM station_log WHERE era = ? ORDER BY id`, protocol.LogEraReadingsHistory)
	testutil.MustNoErr(t, err, "read the history")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id int64
		var kind, body string
		testutil.MustNoErr(t, rows.Scan(&id, &kind, &body), "scan a history row")
		if kind != protocol.LogKindReading {
			t.Errorf("history row %d is a %q, want a reading", id, kind)
		}
		out = append(out, strconv.FormatInt(id, 10)+":"+body)
	}
	testutil.MustNoErr(t, rows.Err(), "the history")
	return out
}

// v71Want is the history row of a snapshot as the poll writes its reading
// (stationlog.Reading), its time the snapshot's to the millisecond.
func v71Want(t *testing.T, id int64, r stationlog.Reading) string {
	t.Helper()
	b, err := json.Marshal(r)
	testutil.MustNoErr(t, err, "encode a reading")
	return strconv.FormatInt(id, 10) + ":" + string(b)
}

// TestV71_TheSnapshotsBecomeTheReadingsHistoryOnceAndGoWithTheDownStep pins
// v71 on an Edge upgraded from the old stream: every snapshot of the 14 days
// kept becomes a reading row in the readings history era at its snapshot id,
// its body the reading the poll writes for it (a row from before the stamp
// columns takes its point's process, style 0 and its recorded_at); the stream
// starts above the newest history row, whatever the tick shipper's cursor, so
// the whole kept history goes, newest first (R2, decision D24); a second run
// writes nothing and leaves where the stream has got to; `migrate down 71`
// deletes the history and the stream's start and nothing else, the live rows
// included.
func TestV71_TheSnapshotsBecomeTheReadingsHistoryOnceAndGoWithTheDownStep(t *testing.T) {
	t.Parallel()
	path, newest := v71Fixture(t, 6)
	db, err := openAt(path, 71)
	testutil.MustNoErr(t, err, "v71 on the v70 file")
	defer db.Close()
	var at2 string
	testutil.MustNoErr(t, db.QueryRow(`SELECT recorded_at FROM counter_snapshots WHERE id = 2`).Scan(&at2), "snapshot 2's time")
	stamp := func(id int64) string {
		var ms int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT recorded_ms FROM counter_snapshots WHERE id = ?`, id).Scan(&ms), "a snapshot's ms")
		return stationlog.Stamp(time.UnixMilli(ms))
	}
	t2, err := time.Parse("2006-01-02 15:04:05", at2)
	testutil.MustNoErr(t, err, "snapshot 2's time")
	want := []string{
		v71Want(t, 2, stationlog.Reading{Process: 1, Point: 11, Style: 0, Value: 50, Delta: 0, At: stationlog.Stamp(t2)}),
		v71Want(t, 3, stationlog.Reading{Process: 1, Point: 11, Style: 1, CATID: "1001", Value: 51, Delta: 1, At: stamp(3)}),
		v71Want(t, 4, stationlog.Reading{Process: 2, Point: 12, Style: 2, Value: 900, Delta: 5, Anomaly: "jump", At: stamp(4)}),
		v71Want(t, 5, stationlog.Reading{Process: 1, Point: 11, Style: 0, Value: 52, Delta: 1, At: stamp(5)}),
		v71Want(t, 6, stationlog.Reading{Process: 1, Point: 11, Style: 1, CATID: "1001", Value: 0, Delta: 0, Anomaly: "reset", At: stamp(6)}),
		v71Want(t, 7, stationlog.Reading{Process: 1, Point: 11, Style: 1, CATID: "1001", Value: 1, Delta: 1, At: stamp(7)}),
		v71Want(t, 8, stationlog.Reading{Process: 2, Point: 12, Style: 2, CATID: "2001", Value: 901, Delta: 1, At: stationlog.Stamp(time.UnixMilli(newest))}),
	}
	got := v71History(t, db)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the readings history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var through int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT through FROM station_log_history_sent`).Scan(&through), "the stream's start")
	if through != 9 {
		t.Errorf("the stream starts below row %d, want 9 (above the newest history row): the whole kept history "+
			"goes, newest first, the ticks the old Edge published at or below its cursor (6) included", through)
	}
	_, err = db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (1, 1, 'start', '{"mark":"m","at":"t"}')`)
	testutil.MustNoErr(t, err, "the first live row")
	_, err = db.Exec(`UPDATE station_log_history_sent SET through = 7`)
	testutil.MustNoErr(t, err, "the stream moves on")

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v71Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if again := v71History(t, db); strings.Join(again, "\n") != strings.Join(got, "\n") {
		t.Errorf("a second run changed the history:\n%s", strings.Join(again, "\n"))
	}
	testutil.MustNoErr(t, db.QueryRow(`SELECT through FROM station_log_history_sent`).Scan(&through), "the stream's place")
	if through != 7 {
		t.Errorf("a second run moved the stream to %d, want it left at 7", through)
	}
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 71), "migrate down 71")
	if got := v62Count(t, path, v62Head); got != 70 {
		t.Errorf("head v%d after down 71, want v70", got)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log WHERE era < 0`); n != 0 {
		t.Errorf("%d history rows after down 71, want none", n)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log WHERE era = 1 AND id = 1`); n != 1 {
		t.Errorf("down 71 took the live row")
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'station_log_history_sent'`); n != 0 {
		t.Errorf("station_log_history_sent is still there after down 71")
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM counter_snapshots`); n != 8 {
		t.Errorf("down 71 left %d snapshots, want the 8 it found", n)
	}
}

// TestV71_AnEdgeAlreadyWritingTheLogTakesOnlyTheSnapshotsBeforeIt pins
// v71HistoryEnd: on an Edge whose log already holds point readings (one on
// v69 or v70 since the poll writes both), the history stops at the snapshot
// before the one the oldest reading was written with, so no reading is in
// both eras; with that snapshot purged, at the snapshots read before the
// reading's time; the stream starts above the newest of them. An Edge with no
// snapshot kept writes no stream's start.
func TestV71_AnEdgeAlreadyWritingTheLogTakesOnlyTheSnapshotsBeforeIt(t *testing.T) {
	t.Parallel()
	ids := func(t *testing.T, path string) []string {
		db, err := openAt(path, 71)
		testutil.MustNoErr(t, err, "v71 on the file")
		defer db.Close()
		var out []string
		for _, r := range v71History(t, db) {
			out = append(out, r[:strings.Index(r, ":")])
		}
		return out
	}
	live := func(t *testing.T, path string, point, value int64, msOf int64) {
		raw, err := sql.Open("sqlite", path)
		testutil.MustNoErr(t, err, "open")
		defer raw.Close()
		_, err = stationlog.Append(raw, protocol.LogKindStart, protocol.LogStartBody{Mark: "m", At: "t"})
		testutil.MustNoErr(t, err, "a start row")
		_, err = stationlog.Append(raw, stationlog.KindReading, stationlog.Reading{Process: 9, Counter: 3, Value: 4, Delta: 1, At: "x"})
		testutil.MustNoErr(t, err, "a station counter's reading")
		_, err = stationlog.Append(raw, stationlog.KindReading, stationlog.Reading{Process: 1, Point: point, Style: 1,
			Value: value, Delta: 1, At: stationlog.Stamp(time.UnixMilli(msOf).Add(456 * time.Microsecond))})
		testutil.MustNoErr(t, err, "the oldest point reading")
	}
	msOf := func(t *testing.T, path string, id int64) int64 {
		return int64(v62Count(t, path, `SELECT recorded_ms FROM counter_snapshots WHERE id = `+strconv.FormatInt(id, 10)))
	}
	t.Run("its snapshot held", func(t *testing.T) {
		path, _ := v71Fixture(t, 0)
		live(t, path, 11, 1, msOf(t, path, 7))
		if got := strings.Join(ids(t, path), " "); got != "2 3 4 5 6" {
			t.Errorf("history ids %s, want 2..6 (snapshot 7 on is the log's)", got)
		}
		if n := v62Count(t, path, `SELECT through FROM station_log_history_sent`); n != 7 {
			t.Errorf("the stream starts below row %d, want 7: above the newest history row (6)", n)
		}
	})
	t.Run("its snapshot purged", func(t *testing.T) {
		path, _ := v71Fixture(t, 0)
		at := msOf(t, path, 7)
		raw, err := sql.Open("sqlite", path)
		testutil.MustNoErr(t, err, "open")
		_, err = raw.Exec(`DELETE FROM counter_snapshots WHERE id = 7`)
		raw.Close()
		testutil.MustNoErr(t, err, "purge snapshot 7")
		live(t, path, 11, 1, at)
		if got := strings.Join(ids(t, path), " "); got != "2 3 4 5 6" {
			t.Errorf("history ids %s, want 2..6 (read before the oldest reading)", got)
		}
	})
	t.Run("nothing kept", func(t *testing.T) {
		path, _ := v71Fixture(t, 0)
		execAll(t, rawDB(t, path), `DELETE FROM counter_snapshots`)
		if got := ids(t, path); len(got) != 0 {
			t.Errorf("history ids %v with no snapshot kept, want none", got)
		}
		if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log_history_sent`); n != 0 {
			t.Errorf("an Edge with no snapshot kept holds a stream's start")
		}
	})
}

// TestV71_EachPointCarriesItsNewestCountedReadingAsTheLastCountWas: v71Counted
// on v71Fixture's v70 file plus point 12 read for process 1 (it has since moved
// to process 2's style). Each point starts at its newest counted reading read
// for its process now: 11 at history row 7, 12 at row 8, not row 9. A
// process's newest is the snapshots' (by the process each was read for) for
// process 2 and for process 3, which has none, and for process 1 its own
// point's: a point moved to another process does not answer for its old one. A second run changes nothing, the down step drops the columns, and a
// file that ran v71 without them (a build before the columns) runs it again and
// gets them.
func TestV71_EachPointCarriesItsNewestCountedReadingAsTheLastCountWas(t *testing.T) {
	t.Parallel()
	path, _ := v71Fixture(t, 0)
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v70 file")
	ms := time.Now().Add(-time.Minute).UnixMilli()
	_, err = raw.Exec(`INSERT INTO counter_snapshots (id, reporting_point_id, count_value, delta, operator_confirmed,
		recorded_at, recorded_ms, process_id, style_id, catid) VALUES (9, 12, 902, 1, 1, datetime('now', '-1 minutes'), ?, 1, 1, '1001')`, ms)
	testutil.MustNoErr(t, err, "point 12's snapshot read for process 1")
	old := map[int64]time.Time{}
	for _, process := range []int64{1, 2, 3} {
		var at sql.NullInt64
		err := raw.QueryRow(`SELECT recorded_ms FROM counter_snapshots WHERE process_id = ? AND delta > 0
			ORDER BY id DESC LIMIT 1`, process).Scan(&at)
		if err != sql.ErrNoRows {
			testutil.MustNoErr(t, err, "the old source")
			old[process] = time.UnixMilli(at.Int64)
		}
	}
	raw.Close()

	db, err := openAt(path, 71)
	testutil.MustNoErr(t, err, "v71 on the v70 file")
	points := func() string {
		var got []string
		rows, err := db.Query(`SELECT id, COALESCE(last_counted_era, 'null'), COALESCE(last_counted_id, 'null') FROM reporting_points ORDER BY id`)
		testutil.MustNoErr(t, err, "the points")
		defer rows.Close()
		for rows.Next() {
			var id int64
			var era, row string
			testutil.MustNoErr(t, rows.Scan(&id, &era, &row), "a point")
			got = append(got, strconv.FormatInt(id, 10)+"@"+era+"/"+row)
		}
		return strings.Join(got, " ")
	}
	if got, want := points(), "11@-1/7 12@-1/8"; got != want {
		t.Errorf("the points carry %s, want %s (each its newest counted reading read for its process now)", got, want)
	}
	for _, process := range []int64{1, 2, 3} {
		want := old[process]
		if process == 1 {
			want = time.UnixMilli(v71Ms(t, db, 7))
		}
		var at sql.NullString
		testutil.MustNoErr(t, db.QueryRow(`SELECT MAX(json_extract(l.body, '$.at')) FROM reporting_points rp
			JOIN styles st ON st.id = rp.style_id
			JOIN station_log l ON l.era = rp.last_counted_era AND l.id = rp.last_counted_id
			WHERE st.process_id = ?`, process).Scan(&at), "the newest counted reading")
		var got time.Time
		if at.Valid {
			got, err = time.Parse(time.RFC3339Nano, at.String)
			testutil.MustNoErr(t, err, "its time")
		}
		if !got.Equal(want) {
			t.Errorf("process %d's newest counted reading after the upgrade is %v, want %v (the old source's %v)", process, got, want, old[process])
		}
	}
	_, err = db.Exec(`UPDATE reporting_points SET last_counted_era = NULL, last_counted_id = NULL WHERE id = 11`)
	testutil.MustNoErr(t, err, "point 11 re-pointed")
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v71Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if got, want := points(), "11@null/null 12@-1/8"; got != want {
		t.Errorf("after a second run the points carry %s, want %s: the columns start once", got, want)
	}
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 71), "migrate down 71")
	if n := v62Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('reporting_points') WHERE name LIKE 'last_counted_%'`); n != 0 {
		t.Errorf("%d of the columns are there after down 71, want none", n)
	}
	db, err = openAt(path, 71)
	testutil.MustNoErr(t, err, "up again")
	if got, want := points(), "11@-1/7 12@-1/8"; got != want {
		t.Errorf("after down and up the points carry %s, want %s", got, want)
	}
	_, err = db.Exec(`ALTER TABLE reporting_points DROP COLUMN last_counted_era`)
	testutil.MustNoErr(t, err, "a file from a build before the columns")
	_, err = db.Exec(`ALTER TABLE reporting_points DROP COLUMN last_counted_id`)
	testutil.MustNoErr(t, err, "a file from a build before the columns")
	db.Close()
	db, err = openAt(path, 71)
	testutil.MustNoErr(t, err, "v71 again on it")
	defer db.Close()
	if got, want := points(), "11@-1/7 12@-1/8"; got != want {
		t.Errorf("a v71 file without the columns, run again: the points carry %s, want %s", got, want)
	}
}

// v71Ms is snapshot id's recorded_ms.
func v71Ms(t *testing.T, db *DB, id int64) int64 {
	t.Helper()
	var ms int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT recorded_ms FROM counter_snapshots WHERE id = ?`, id).Scan(&ms), "a snapshot's ms")
	return ms
}
