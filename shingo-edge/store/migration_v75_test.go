package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v75Fixture is a v74 file holding each kind of auto-reorder hold the release
// before wrote, and each way a keep-staged stop stood or was re-armed. Line 1
// is switched back on, line 2 is switched off; line 2 has a changeover armed,
// so its kept spot is the target style's.
func v75Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v75.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 74; v-- { // v75 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v74")
	}
	raw := rawDB(t, path)
	execAll(t, raw,
		`INSERT INTO processes (id, name) VALUES (1, 'SYN-LINE-ON'), (2, 'SYN-LINE-OFF')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'SYN-STYLE-A'), (2, 2, 'SYN-STYLE-B'), (3, 2, 'SYN-STYLE-C')`,
		`UPDATE processes SET active_style_id = 1 WHERE id = 1`,
		`UPDATE processes SET active_style_id = 2, target_style_id = 3 WHERE id = 2`,
		`INSERT INTO auto_reorder_flips (process_id, turned_on, by, source, at) VALUES
			(1, 0, 'SYN-LEAD', 'processes', '2026-01-01 08:00:00'),
			(1, 1, 'SYN-LEAD', 'processes', '2026-01-01 09:00:00'),
			(2, 0, 'SYN-LEAD', 'station', '2026-01-01 08:30:00')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES
			(1, 1, 'SYN-N1', 'n1', 'SYN-N1'), (2, 1, 'SYN-N2', 'n2', 'SYN-N2'), (3, 1, 'SYN-N3', 'n3', 'SYN-N3'),
			(4, 1, 'SYN-N4', 'n4', 'SYN-N4'), (5, 1, 'SYN-N5', 'n5', 'SYN-N5'), (6, 1, 'SYN-N6', 'n6', 'SYN-N6'),
			(7, 2, 'SYN-N7', 'n7', 'SYN-N7')`,
		`INSERT INTO process_node_runtime_states (process_node_id, reorder_hold, reorder_hold_at, reorder_hold_note,
			reorder_go_at, keep_staged_resumed_at) VALUES
			(1, 'paused', '2026-01-02 10:00:00', 'a person cancelled order 21', '', ''),
			(2, 'paused', '2026-01-02 10:01:00', 'Core cancelled order 12 (no route)', '', ''),
			(3, 'off', '2026-01-02 10:02:00', 'the line counted no part for 1h and the robots waiting here were sent back', '', '2026-01-02 11:00:00'),
			(4, 'off', '2026-01-02 10:03:00', 'Core gave up waiting on order 14 (abandoned: waited too long)', '', ''),
			(5, 'person_off', '2026-01-02 10:04:00', 'SYN-LEAD', '', ''),
			(6, '', '', '', '2026-01-02 09:00:00', ''),
			(7, 'person_off', '2026-01-01 08:30:00', 'SYN-LEAD', '', '')`,
		// Each line's claim keeps a spot, saved before the orders below.
		`INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, payload_code, keep_staged_node, updated_at) VALUES
			(1, 'SYN-N1', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT1', '2026-01-01 00:00:00'),
			(1, 'SYN-N2', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT2', '2026-01-01 00:00:00'),
			(1, 'SYN-N3', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT3', '2026-01-01 00:00:00'),
			(1, 'SYN-N4', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT4', '2026-01-01 00:00:00'),
			(1, 'SYN-N5', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT5', '2026-01-02 12:00:00'),
			(1, 'SYN-N6', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT6', '2026-01-01 00:00:00'),
			(2, 'SYN-N7', 'consume', 'simple', 'SYN-PART', '', '2026-01-01 00:00:00'),
			(3, 'SYN-N7', 'consume', 'simple', 'SYN-PART', 'SYN-SPOT7', '2026-01-01 00:00:00')`,
		`INSERT INTO orders (id, uuid, order_type, status, process_node_id, source_node, delivery_node, created_at, updated_at) VALUES
			(21, 'V75-21', 'retrieve', 'cancelled', 1, 'SYN-STORE', 'SYN-SPOT1', '2026-01-02 09:50:00', '2026-01-02 10:00:00'),
			(22, 'V75-22', 'retrieve', 'confirmed', 2, 'SYN-STORE', 'SYN-SPOT2', '2026-01-02 09:00:00', '2026-01-02 09:10:00'),
			(23, 'V75-23', 'move', 'failed', 2, 'SYN-SPOT2', 'SYN-STORE', '2026-01-02 09:55:00', '2026-01-02 10:05:00'),
			(24, 'V75-24', 'retrieve', 'cancelled', 3, 'SYN-STORE', 'SYN-SPOT3', '2026-01-02 09:50:00', '2026-01-02 10:00:00'),
			(25, 'V75-25', 'retrieve', 'skipped', 4, 'SYN-STORE', 'SYN-SPOT4', '2026-01-02 09:50:00', '2026-01-02 10:00:00'),
			(26, 'V75-26', 'retrieve', 'confirmed', 4, 'SYN-STORE', 'SYN-N4', '2026-01-02 10:30:00', '2026-01-02 10:40:00'),
			(27, 'V75-27', 'retrieve', 'cancelled', 5, 'SYN-STORE', 'SYN-SPOT5', '2026-01-02 09:50:00', '2026-01-02 10:00:00'),
			(28, 'V75-28', 'retrieve', 'confirmed', 6, 'SYN-STORE', 'SYN-SPOT6', '2026-01-02 09:50:00', '2026-01-02 10:00:00'),
			(29, 'V75-29', 'retrieve', 'cancelled', 7, 'SYN-STORE', 'SYN-SPOT7', '2026-01-02 09:50:00', '2026-01-02 10:00:00')`)
	return path
}

// v75Keepers is every keeper row, one line a row in position and keeper order.
func v75Keepers(t *testing.T, q interface {
	Query(string, ...any) (*sql.Rows, error)
}) string {
	t.Helper()
	rows, err := q.Query(`SELECT process_node_id || ' ' || keeper || ' ' || quote(held) || ' ' || quote(held_at) || ' ' ||
		quote(held_by) || ' ' || quote(held_why) || ' ' || quote(held_order_id) || ' ' || quote(restarted_at)
		FROM keeper_states ORDER BY process_node_id, keeper`)
	testutil.MustNoErr(t, err, "the keeper rows")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "a keeper row")
		out = append(out, s)
	}
	testutil.MustNoErr(t, rows.Err(), "the keeper rows")
	return strings.Join(out, "\n")
}

// v75Moved is what v75 writes from v75Fixture.
const v75Moved = `1 auto_reorder 'retry' '2026-01-02 10:00:00' 'a person' 'a person cancelled order 21' NULL ''
1 keep_staged 'person' '2026-01-02 10:00:00' 'a person' 'the last refill to SYN-SPOT1 was cancelled' 21 ''
2 auto_reorder 'retry' '2026-01-02 10:01:00' 'Core' 'Core cancelled order 12 (no route)' NULL ''
2 keep_staged 'person' '2026-01-02 10:05:00' 'Core' 'the last return from SYN-SPOT2 was failed' 23 ''
3 auto_reorder 'idle' '2026-01-02 10:02:00' 'the idle rule' 'the line counted no part for 1h and the robots waiting here were sent back' NULL ''
4 auto_reorder 'idle' '2026-01-02 10:03:00' 'Core' 'Core gave up waiting on order 14 (abandoned: waited too long)' NULL ''
5 auto_reorder 'person' '2026-01-02 10:04:00' 'SYN-LEAD' 'switched auto-reorder off here' NULL ''
6 auto_reorder '' '' '' '' NULL '2026-01-02 09:00:00'
7 keep_staged 'person' '2026-01-02 10:00:00' 'a person' 'the last refill to SYN-SPOT7 was cancelled' 29 ''`

// TestV75_TodaysHoldsMoveAndTheColumnsGo pins v75 on a v74 file. A pause is a
// retry at its stamp, by a person where a person's cancel wrote it, else Core;
// an off is idle, by the idle rule where the rule wrote it, else Core; a
// person's off is dropped where the line is switched off, else kept; the last
// go is the restart. A keep-staged stop decided from the orders is a person's
// hold at the order's end, by Core for a failure or a skip; a later resume,
// order or claim save leaves none, nor does a refill not ended; a line with a
// changeover armed is read by its target style's claim. The five columns go,
// every seat keeps its other columns, and a second run changes nothing.
func TestV75_TodaysHoldsMoveAndTheColumnsGo(t *testing.T) {
	t.Parallel()
	path := v75Fixture(t)
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build on the v74 file")
	defer db.Close()
	before := seatsOver(t, rawDB(t, path), v75RuntimeColumns)

	if got := v75Keepers(t, db); got != v75Moved {
		t.Errorf("the keeper rows after v75:\n%s\nwant\n%s", got, v75Moved)
	}
	var cols []string
	rows, err := db.Query(`SELECT name FROM pragma_table_info('process_node_runtime_states') ORDER BY cid`)
	testutil.MustNoErr(t, err, "the seat's columns")
	for rows.Next() {
		var c string
		testutil.MustNoErr(t, rows.Scan(&c), "a column")
		cols = append(cols, c)
	}
	rows.Close()
	if got, want := strings.Join(cols, " "), strings.Join(v75RuntimeColumns, " "); got != want {
		t.Errorf("the seat's columns after v75:\n %s\nwant\n %s", got, want)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM process_node_runtime_states`); n != 7 {
		t.Errorf("%d seats after v75, want the fixture's 7", n)
	}

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v75Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if got := v75Keepers(t, db); got != v75Moved {
		t.Errorf("a second run changed the keeper rows:\n%s", got)
	}
	if again := seatsOver(t, db, v75RuntimeColumns); again != before {
		t.Errorf("a second run changed the seats:\n%s\nwant\n%s", again, before)
	}
}

// TestV75_TheDownStepPutsTheHoldsBack pins v75's down step. After a person
// restarted node 1's keep-staged: each auto-reorder row goes back into the
// columns as the release before wrote it (a retry a pause, idle an off, a
// person's off its who), every position of the switched-off line takes the
// switch's off, every position whose keep-staged is not held takes the resume
// stamp (node 1, and node 3, whose resume v75 read), and keeper_states goes. v74's down step runs on what it left, and this build's
// start on it moves the same holds again and reaches a born database's shape.
func TestV75_TheDownStepPutsTheHoldsBack(t *testing.T) {
	t.Parallel()
	path := v75Fixture(t)
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build on the v74 file")
	_, err = db.Exec(`UPDATE keeper_states SET held = '', held_at = '', held_by = '', held_why = '', held_order_id = NULL
		WHERE process_node_id = 1 AND keeper = 'keep_staged'`)
	testutil.MustNoErr(t, err, "a person restarts node 1's keep-staged")
	held := func(q interface {
		Query(string, ...any) (*sql.Rows, error)
	}) string {
		got := v75Keepers(t, q)
		var out []string
		for _, l := range strings.Split(got, "\n") {
			if !strings.Contains(l, " '' '' '' '' NULL ''") {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}
	want := held(db)
	db.Close()

	for v := latestVersion(); v > 75; v-- { // the versions above v75, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v75")
	}
	testutil.MustNoErr(t, MigrateDown(path, 75), "migrate down 75")
	raw := rawDB(t, path)
	if n := v73Count(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'keeper_states'`); n != 0 {
		t.Error("keeper_states is still there after down 75")
	}
	got := seatsOver(t, raw, []string{"process_node_id", "reorder_hold", "reorder_hold_at", "reorder_hold_note", "reorder_go_at"})
	const back = `1,'paused','2026-01-02 10:00:00','a person cancelled order 21',''
2,'paused','2026-01-02 10:01:00','Core cancelled order 12 (no route)',''
3,'off','2026-01-02 10:02:00','the line counted no part for 1h and the robots waiting here were sent back',''
4,'off','2026-01-02 10:03:00','Core gave up waiting on order 14 (abandoned: waited too long)',''
5,'person_off','2026-01-02 10:04:00','SYN-LEAD',''
6,'','','','2026-01-02 09:00:00'
7,'person_off','2026-01-01 08:30:00','SYN-LEAD',''`
	if got != back {
		t.Errorf("the hold columns after down 75:\n%s\nwant\n%s", got, back)
	}
	var unstamped string
	testutil.MustNoErr(t, raw.QueryRow(`SELECT group_concat(process_node_id, ' ') FROM (SELECT process_node_id
		FROM process_node_runtime_states WHERE keep_staged_resumed_at = '' ORDER BY process_node_id)`).Scan(&unstamped),
		"the positions with no resume stamp")
	if unstamped != "2 7" {
		t.Errorf("positions %q hold no resume stamp after down 75, want 2 7: the two whose keep-staged is held", unstamped)
	}

	testutil.MustNoErr(t, MigrateDown(path, 74), "v74's down step on what down 75 left")
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 74 and 75")
	defer db.Close()
	if again := held(db); again != want {
		t.Errorf("the holds after down and up:\n%s\nwant\n%s", again, want)
	}
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}

// TestV75_ARunAfterAColumnCameBackDropsItAgain: a file at v75 that a release
// before this one started may hold one of the five columns again, with a hold
// that release wrote in it; this build's next start runs v75 again
// (v75Verify), which moves that hold over the row, keeps the row's restart and
// every other row, decides node 3's keep-staged stop as that release did (its
// resume stamp came back blank), and drops the column.
func TestV75_ARunAfterAColumnCameBackDropsItAgain(t *testing.T) {
	t.Parallel()
	path := v75Fixture(t)
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build on the v74 file")
	_, err = db.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN reorder_hold TEXT NOT NULL DEFAULT ''`)
	testutil.MustNoErr(t, err, "a column back")
	_, err = db.Exec(`UPDATE process_node_runtime_states SET reorder_hold = 'paused' WHERE process_node_id = 6`)
	testutil.MustNoErr(t, err, "the release before pauses node 6")
	db.Close()

	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build's next start")
	defer db.Close()
	if !v75Verify(db) {
		t.Error("v75's state is not there after the start")
	}
	want := strings.Replace(v75Moved, `6 auto_reorder '' '' '' '' NULL '2026-01-02 09:00:00'`,
		`6 auto_reorder 'retry' '' 'Core' '' NULL '2026-01-02 09:00:00'`, 1)
	want = strings.Replace(want, "\n4 auto_reorder", "\n3 keep_staged 'person' '2026-01-02 10:00:00' 'a person' "+
		"'the last refill to SYN-SPOT3 was cancelled' 24 ''\n4 auto_reorder", 1)
	if got := v75Keepers(t, db); got != want {
		t.Errorf("the keeper rows after v75 ran again:\n%s\nwant\n%s", got, want)
	}
	if n := v73Count(t, path, `SELECT COUNT(*) FROM schema_migrations WHERE version = 75`); n != 1 {
		t.Errorf("v75 is recorded %d times, want once", n)
	}
}
