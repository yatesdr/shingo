package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// v64History is every table v64 keeps on purpose: no statement of the sweep
// writes one.
var v64History = []string{"orders", "order_history", "process_changeovers", "changeover_node_tasks",
	"changeover_station_tasks", "changeover_participants", "hourly_counts", "hourly_counts_local_legacy",
	"counter_snapshots"}

// v64Dump is every row of table, in rowid order, as text: the before and after
// of the sweep compared whole.
func v64Dump(t *testing.T, raw *sql.DB, table, where string) string {
	t.Helper()
	q := `SELECT * FROM "` + table + `"`
	if where != "" {
		q += ` WHERE ` + where
	}
	rows, err := raw.Query(q + ` ORDER BY rowid`)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	testutil.MustNoErr(t, err, "")
	var b strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		testutil.MustNoErr(t, rows.Scan(ptrs...), "")
		for i, v := range vals {
			// v64's own column and v66's process_nodes.derived: absent from the
			// fixture, which is written at v63.
			if cols[i] == "deleted_at" || cols[i] == "derived" {
				continue
			}
			fmt.Fprintf(&b, "%v|", v)
		}
		b.WriteByte('\n')
	}
	testutil.MustNoErr(t, rows.Err(), "")
	return b.String()
}

// TestV64_TheSweepLeavesNoOrphanAndNoHistoryMoves pins the one-time sweep on a
// fixture of each orphan shape it handles (synthetic names): after v64,
// foreign_key_check reads 0; every history table holds the rows it held,
// unchanged; a live process's rows are untouched; and what the sweep did to
// the orphans is what v64's comment says: config of gone parents deleted, the
// live children of gone processes retired, and a tombstone, deleted or
// retired, for every parent history still names.
func TestV64_TheSweepLeavesNoOrphanAndNoHistoryMoves(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v64.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 63; v-- { // the versions above v64, down past it so its up runs again
		testutil.MustNoErr(t, MigrateDown(path, v), fmt.Sprintf("migrate down %d", v))
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	for _, q := range []string{
		// A live process with one of everything: untouched.
		`INSERT INTO processes (id, name) VALUES (2, 'SYN-LIVE-PRESS')`,
		`INSERT INTO styles (id, process_id, name) VALUES (5, 2, 'SYN-LIVE-STYLE')`,
		`INSERT INTO operator_stations (id, process_id, code, name) VALUES (3, 2, 'live', 'SYN-LIVE-SCREEN')`,
		`INSERT INTO process_nodes (id, process_id, operator_station_id, core_node_name, code, name)
			VALUES (30, 2, 3, 'SYN-LINE', 'line', 'SYN-LINE')`,
		`INSERT INTO style_node_claims (id, style_id, core_node_name, swap_mode) VALUES (40, 5, 'SYN-LINE', 'simple')`,
		`INSERT INTO process_routing_nodes (process_id, core_node_name, role) VALUES (2, 'SYN-SRC', 'source')`,
		`INSERT INTO process_payloads (process_id, payload_code) VALUES (2, 'SYN-PART')`,
		// A runtime row of the live line pointing at a claim that is gone.
		`INSERT INTO process_node_runtime_states (process_node_id, active_claim_id) VALUES (30, 55)`,
		// A process deleted before its delete retired anything: its screen, a
		// live node on it with a runtime row, a live style with a live claim, a
		// deleted style with live claims.
		`INSERT INTO operator_stations (id, process_id, code, name) VALUES (9, 14, 'test', 'SYN-TEST-SCREEN')`,
		`INSERT INTO process_nodes (id, process_id, operator_station_id, core_node_name, code, name)
			VALUES (65, 14, 9, 'SYN-SLN-01', 'sln', 'SYN-SLN-01')`,
		`INSERT INTO process_node_runtime_states (process_node_id) VALUES (65)`,
		`INSERT INTO styles (id, process_id, name) VALUES (62, 14, 'Default')`,
		`INSERT INTO style_node_claims (id, style_id, core_node_name, swap_mode) VALUES (68, 62, 'SYN-SLN-01', 'simple')`,
		`INSERT INTO styles (id, process_id, name, deleted_at) VALUES (137, 22, 'SYN-OLD', datetime('now'))`,
		`INSERT INTO style_node_claims (id, style_id, core_node_name, swap_mode) VALUES (81, 137, 'SYN-ULN-02', 'simple')`,
		// A process deleted through the engine: retired nodes still pointing
		// at the screen the delete removed.
		`INSERT INTO process_nodes (id, process_id, operator_station_id, core_node_name, code, name, deleted_at)
			VALUES (108, 22, 24, 'SYN-ULN-02', 'uln', 'SYN-ULN-02', datetime('now'))`,
		// Claims of a style that is gone: one a changeover names, one nothing names.
		`INSERT INTO style_node_claims (id, style_id, core_node_name, swap_mode) VALUES (1, 8, 'SYN-ALN-01', 'simple')`,
		`INSERT INTO style_node_claims (id, style_id, core_node_name, swap_mode) VALUES (99, 8, 'SYN-ALN-02', 'simple')`,
		// History naming parents that are gone.
		`INSERT INTO process_changeovers (id, process_id, from_style_id, to_style_id, state) VALUES (1, 1, 4, 5, 'completed')`,
		`INSERT INTO process_changeovers (id, process_id, from_style_id, to_style_id, state) VALUES (2, 2, 8, 5, 'completed')`,
		`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id, from_claim_id, to_claim_id)
			VALUES (2, 19, 1, 18)`,
		`INSERT INTO changeover_station_tasks (process_changeover_id, operator_station_id) VALUES (2, 4)`,
		`INSERT INTO changeover_participants (process_changeover_id, core_node_name, process_node_id, role)
			VALUES (2, 'SYN-ALN-03', 106, 'task')`,
		`INSERT INTO orders (uuid, order_type, process_node_id) VALUES ('o-19', 'retrieve', 19), ('o-9', 'retrieve', 9)`,
		`INSERT INTO order_history (order_id, old_status, new_status) VALUES (1, 'pending', 'confirmed')`,
		`INSERT INTO hourly_counts (process_id, style_id, bucket_start, delta) VALUES (2, 32, 1787734800, 3)`,
		// Config of gone parents: a runtime row of a gone node, routing and
		// payload rows of a gone process.
		`INSERT INTO process_node_runtime_states (process_node_id) VALUES (50)`,
		`INSERT INTO process_routing_nodes (process_id, core_node_name, role) VALUES (16, 'SYN-GONE-SRC', 'source')`,
		`INSERT INTO process_payloads (process_id, payload_code) VALUES (16, 'SYN-GONE-PART')`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	history := map[string]string{}
	for _, table := range v64History {
		history[table] = v64Dump(t, raw, table, "")
	}
	// The live process's own rows. A tombstone history names may land beside
	// them (its deleted screen 4, its style's deleted claim 18): those are
	// asserted deleted below, not compared here.
	liveRows := map[string]string{"processes": "id = 2", "styles": "id = 5", "operator_stations": "id = 3",
		"process_nodes": "id = 30", "style_node_claims": "id = 40", "process_routing_nodes": "process_id = 2",
		"process_payloads": "process_id = 2"}
	live := map[string]string{}
	for table, where := range liveRows {
		live[table] = v64Dump(t, raw, table, where)
	}
	raw.Close()

	db, err = openAt(path, 64)
	testutil.MustNoErr(t, err, "v64 on the fixture")
	defer db.Close()

	var fk []string
	rows, err := db.Query(`SELECT "table", parent, count(*) FROM pragma_foreign_key_check GROUP BY 1, 2`)
	testutil.MustNoErr(t, err, "")
	for rows.Next() {
		var child, parent string
		var n int
		testutil.MustNoErr(t, rows.Scan(&child, &parent, &n), "")
		fk = append(fk, fmt.Sprintf("%s -> %s: %d", child, parent, n))
	}
	rows.Close()
	if len(fk) != 0 {
		t.Errorf("foreign_key_check after v64 reads %v, want nothing", fk)
	}
	for _, table := range v64History {
		if got := v64Dump(t, db.DB, table, ""); got != history[table] {
			t.Errorf("history table %s moved:\nbefore %s\nafter  %s", table, history[table], got)
		}
	}
	for table, where := range liveRows {
		if got := v64Dump(t, db.DB, table, where); got != live[table] {
			t.Errorf("the live process's %s moved:\nbefore %s\nafter  %s", table, live[table], got)
		}
	}
	for _, c := range []struct {
		what, q string
		want    int
	}{
		{"the live line's runtime pointer to a gone claim, cleared",
			`SELECT COUNT(*) FROM process_node_runtime_states WHERE process_node_id = 30 AND active_claim_id IS NULL`, 1},
		{"the ghost node retired, its runtime row gone",
			`SELECT COUNT(*) FROM process_nodes WHERE id = 65 AND deleted_at IS NOT NULL
			   AND NOT EXISTS (SELECT 1 FROM process_node_runtime_states WHERE process_node_id = 65)`, 1},
		{"the gone processes' live style deleted, and every claim of theirs retired",
			`SELECT COUNT(*) FROM styles s WHERE s.id = 62 AND s.deleted_at IS NOT NULL
			   AND NOT EXISTS (SELECT 1 FROM style_node_claims c WHERE c.id IN (68, 81) AND c.retired_at IS NULL)`, 1},
		{"the gone process's screen tombstoned", `SELECT COUNT(*) FROM operator_stations WHERE id = 9 AND deleted_at IS NOT NULL`, 1},
		{"the retired node's pointer to a gone screen cleared",
			`SELECT COUNT(*) FROM process_nodes WHERE id = 108 AND operator_station_id IS NULL`, 1},
		{"the gone style's claim nothing names, deleted", `SELECT COUNT(*) FROM style_node_claims WHERE id = 99`, 0},
		{"the gone style's claim a changeover names, kept and retired",
			`SELECT COUNT(*) FROM style_node_claims WHERE id = 1 AND retired_at IS NOT NULL`, 1},
		{"the gone node's runtime row, and the gone process's routing and payload rows, deleted",
			`SELECT (SELECT COUNT(*) FROM process_node_runtime_states WHERE process_node_id = 50)
			      + (SELECT COUNT(*) FROM process_routing_nodes WHERE process_id = 16)
			      + (SELECT COUNT(*) FROM process_payloads WHERE process_id = 16)`, 0},
		{"no tombstone is live",
			`SELECT (SELECT COUNT(*) FROM processes WHERE id <> 2 AND deleted_at IS NULL)
			      + (SELECT COUNT(*) FROM styles WHERE id IN (4, 8, 32) AND deleted_at IS NULL)
			      + (SELECT COUNT(*) FROM process_nodes WHERE id IN (9, 19, 106) AND deleted_at IS NULL)
			      + (SELECT COUNT(*) FROM operator_stations WHERE id IN (4, 24) AND deleted_at IS NULL)
			      + (SELECT COUNT(*) FROM style_node_claims WHERE id = 18 AND retired_at IS NULL)`, 0},
		{"the node no changeover names is under the placeholder process",
			`SELECT COUNT(*) FROM process_nodes n JOIN processes p ON p.id = n.process_id
			  WHERE n.id = 9 AND p.name = '` + v64Placeholder + `'`, 1},
		{"the nodes a changeover names are under its process",
			`SELECT COUNT(*) FROM process_nodes WHERE id IN (19, 106) AND process_id = 2`, 2},
	} {
		if got := v62Count(t, path, c.q); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
	procs, err := processes.List(db.DB)
	testutil.MustNoErr(t, err, "")
	if len(procs) != 1 || procs[0].ID != 2 {
		t.Errorf("the process list after v64 is %v, want only the live process", procs)
	}
}

// TestV64_DownLeavesWhatV63Runs pins v64's way back: a process deleted through
// its door is a tombstone at v64; `migrate down 64` deletes the row, as the
// release before deleted it, keeps a live process, drops both columns and
// leaves the file at v63; this build's start takes it to v64 again.
func TestV64_DownLeavesWhatV63Runs(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v64down.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	pid, err := db.CreateProcess("SYN-DOWN", "", "", "", false)
	testutil.MustNoErr(t, err, "")
	keep, err := db.CreateProcess("SYN-KEEP", "", "", "", false)
	testutil.MustNoErr(t, err, "")
	testutil.MustNoErr(t, db.DeleteProcess(pid), "the delete")
	db.Close()
	if n := v62Count(t, path, `SELECT COUNT(*) FROM processes WHERE deleted_at IS NOT NULL`); n != 1 {
		t.Fatalf("%d tombstoned processes at v64, want the one deleted", n)
	}
	for v := latestVersion(); v > 63; v-- { // the versions above v64, down past it so its up runs again
		testutil.MustNoErr(t, MigrateDown(path, v), fmt.Sprintf("migrate down %d", v))
	}
	if got := v62Count(t, path, v62Head); got != 63 {
		t.Errorf("head v%d after down 64, want v63", got)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('processes') WHERE name = 'deleted_at'`) +
		v62Count(t, path, `SELECT COUNT(*) FROM pragma_table_info('operator_stations') WHERE name = 'deleted_at'`); n != 0 {
		t.Errorf("%d of the two tables still have deleted_at after down 64, want none", n)
	}
	if n := v62Count(t, path, fmt.Sprintf(`SELECT COUNT(*) FROM processes WHERE id IN (%d, %d)`, pid, keep)); n != 1 {
		t.Errorf("%d of the deleted and the kept process after down 64, want the kept one", n)
	}
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 64")
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
}
