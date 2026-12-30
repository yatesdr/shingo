package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

const v70Col = `SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'closed_bin_id'`

// v70Seats is a born database at path brought down to v69, with four seats on
// one process: one closed (7001) that the log has no row for, as a seat closed
// before the log began; one open (7002, stamp 5); one empty; and one closed
// (7004) whose leave row, as the release before wrote it, says so.
func v70Seats(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v70.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 70; v-- { // the versions above v70, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down above v70")
	}
	testutil.MustNoErr(t, MigrateDown(path, 70), "migrate down 70")
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	defer raw.Close()
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V70')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES
			(1, 1, 'V70-A', 'V70-A', 'V70-A'), (2, 1, 'V70-B', 'V70-B', 'V70-B'), (3, 1, 'V70-C', 'V70-C', 'V70-C'),
			(4, 1, 'V70-D', 'V70-D', 'V70-D')`,
		`INSERT INTO process_node_runtime_states (process_node_id, active_bin_id, active_bin_epoch, closed_bin_id,
			placed_seq, told_seq) VALUES
			(1, NULL, 3, 7001, NULL, NULL), (2, 7002, 1, NULL, 5, 5), (3, NULL, 0, NULL, NULL, NULL), (4, NULL, 2, 7004, NULL, NULL)`,
		`INSERT INTO station_log (era, id, kind, body) VALUES (1, 1, 'leave',
			'{"seat":4,"cart":7004,"reason":"close","after":{"cart":7004,"closed":true,"count":0,"held":0,"held_part":"","stopped":false,"told":null}}')`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return path
}

// v70Read is what the four seats hold at path on this build, the closed cart
// as the store reads it, and the log's rows.
func v70Read(t *testing.T, path string) (seats, log string) {
	t.Helper()
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build")
	defer db.Close()
	var b strings.Builder
	for id := int64(1); id <= 4; id++ {
		rt, err := db.GetProcessNodeRuntime(id)
		testutil.MustNoErr(t, err, "read a seat")
		var told int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(told_seq, -1) FROM process_node_runtime_states
			WHERE process_node_id = ?`, id).Scan(&told), "read a seat's told stamp")
		fmt.Fprintf(&b, "%d: open %d closed %d told %d; ", id, binOr0(rt.ActiveBinID), binOr0(rt.ClosedBinID), told)
	}
	rows, err := db.Query(`SELECT era || '/' || id || ' ' || kind || ' ' || body FROM station_log ORDER BY era, id`)
	testutil.MustNoErr(t, err, "read the log")
	defer rows.Close()
	var l []string
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "scan")
		l = append(l, s)
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return b.String(), strings.Join(l, "\n")
}

func binOr0(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// TestV70_UpDownUpKeepsEverySeatsClosedCart pins v70 on seats closed, open and
// empty. Up writes one RELEASE row, for the closed seat the log has no row
// for, starts the told stamp of both closed seats at 0, and drops the column,
// which v67's post-condition then does not ask back; v86 puts each closed cart the
// log shows on its seat's row, where the store reads it. Down puts the column back set from the log, the
// rows kept; up again writes no row.
func TestV70_UpDownUpKeepsEverySeatsClosedCart(t *testing.T) {
	t.Parallel()
	path := v70Seats(t)
	const want = "1: open 0 closed 7001 told 0; 2: open 7002 closed 0 told 5; 3: open 0 closed 0 told -1; " +
		"4: open 0 closed 7004 told 0; "
	seats, log := v70Read(t, path)
	if seats != want {
		t.Errorf("after up the seats hold %s\nwant %s", seats, want)
	}
	rows := strings.Split(log, "\n")
	if len(rows) != 2 || !strings.HasPrefix(rows[1], "1/2 release ") ||
		!strings.Contains(rows[1], `"seat":1,`) || !strings.Contains(rows[1], `"cart":7001,`) ||
		!strings.Contains(rows[1], `"close":true`) || !strings.Contains(rows[1], `"node":"V70-A"`) {
		t.Errorf("after up the log holds\n%s\nwant the release before's leave row and one RELEASE closing 7001 at seat 1", log)
	}
	if n := v62Count(t, path, v70Col); n != 0 {
		t.Errorf("process_node_runtime_states has closed_bin_id after up")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	held := v67Verify(raw)
	raw.Close()
	if !held {
		t.Errorf("v67's post-condition fails at v70: every start would put closed_bin_id back and v70 drop it again")
	}

	for v := latestVersion(); v > 70; v-- { // the versions above v70, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down above v70")
	}
	testutil.MustNoErr(t, MigrateDown(path, 70), "migrate down 70")
	if got := v62Count(t, path, v62Head); got != 69 {
		t.Errorf("head v%d after down 70, want v69", got)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM process_node_runtime_states WHERE
		(process_node_id = 1 AND closed_bin_id = 7001) OR (process_node_id = 4 AND closed_bin_id = 7004) OR
		(process_node_id IN (2, 3) AND closed_bin_id IS NULL)`); n != 4 {
		t.Errorf("%d of the four seats hold their closed cart in closed_bin_id after down 70, want 4", n)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log`); n != 2 {
		t.Errorf("the log holds %d rows after down 70, want both kept", n)
	}

	seats, again := v70Read(t, path)
	if seats != want || again != log {
		t.Errorf("up again: the seats hold %s, the log\n%s\nwant %s and the log as up left it\n%s", seats, again, want, log)
	}
}
