package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// v72Fixture is a v71 file with what an Edge on the old stream holds at a
// clean stop: bin scopes of two generations of one cart, one of another cart
// untouched for a week, a level scope; unsent and sent bin deltas and an
// unsent message of another subject; and open and resolved CATID holds.
func v72Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v72.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 71; v-- {
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v71")
	}
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v71 file")
	defer raw.Close()
	for _, q := range []string{
		`INSERT INTO inventory_delta_seq (scope_kind, scope_key, epoch, next_seq, net, updated_at) VALUES
			('bin', '41', 3, 9, -40, datetime('now', '-2 hours')),
			('bin', '41', 4, 2, -7, datetime('now', '-1 minute')),
			('bin', '52', 1, 5, -12, datetime('now', '-7 days')),
			('level', 'pile-1', 0, 6, 30, datetime('now'))`,
		`INSERT INTO outbox (id, topic, payload, msg_type, sent_at) VALUES
			(1, 't', x'00', 'inventory.bin_uop_delta', NULL),
			(2, 't', x'00', 'inventory.bin_uop_delta', '2026-01-01 00:00:00'),
			(3, 't', x'00', 'edge.heartbeat', NULL),
			(4, 't', x'00', 'inventory.bin_uop_delta', NULL)`,
		`INSERT INTO catid_holds (id, process_id, catid, process_node_id, payload_code, reason, qty, strokes,
			first_tick_at, last_tick_at, resolved_at, resolution, resolved_by) VALUES
			(1, 1, '1001', 5, 'PART-A', 'no_bin', 3, 3, 't', 't', NULL, '', ''),
			(2, 1, '1003', 5, 'PART-A', 'no_bin', 2, 2, 't', 't', NULL, '', ''),
			(3, 1, '1002', 6, 'PART-B', 'no_bin', 4, 1, 't', 't', NULL, '', ''),
			(4, 1, '1004', 6, 'PART-B', 'no_bin', 9, 9, 't', 't', '2026-01-01', 'charged', 'op')`,
	} {
		_, err := raw.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	return path
}

// v72Rows is the live log's rows of kind as their bodies, in key order.
func v72Rows(t *testing.T, db *DB, kind string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT body FROM station_log WHERE era > 0 AND kind = ? ORDER BY era, id`, kind)
	testutil.MustNoErr(t, err, "read the log's "+kind+" rows")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		testutil.MustNoErr(t, rows.Scan(&body), "scan a "+kind+" row")
		out = append(out, body)
	}
	testutil.MustNoErr(t, rows.Err(), "the log's "+kind+" rows")
	return out
}

// v72Open is the open holds' ids, and the unsent outbox rows' ids, each
// comma-joined in id order.
func v72Open(t *testing.T, db *DB) (holds, unsent string) {
	t.Helper()
	testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(group_concat(id, ','), '') FROM
		(SELECT id FROM catid_holds WHERE resolved_at IS NULL ORDER BY id)`).Scan(&holds), "the open holds")
	testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(group_concat(id, ','), '') FROM
		(SELECT id FROM outbox WHERE sent_at IS NULL ORDER BY id)`).Scan(&unsent), "the unsent outbox rows")
	return holds, unsent
}

// TestV72_TheCutoverCarriesEveryBinScopeAndDropsTheHolds pins v72 on an Edge
// upgraded from the old stream at a clean stop: one cutover row carrying each
// cart's bin scope of its latest generation, however long untouched, its next
// seq and net (R1), and no level scope; every unsent bin delta marked sent and
// nothing else; every open CATID hold dropped, with one hold_dropped row per
// seat and part holding its parts, by the upgrade, with a reason that is not
// a style flip's. `migrate down 72` reopens the holds it dropped and leaves
// the log and the outbox; a second run writes no second cutover row.
func TestV72_TheCutoverCarriesEveryBinScopeAndDropsTheHolds(t *testing.T) {
	t.Parallel()
	path := v72Fixture(t)
	db, err := openAt(path, 72)
	testutil.MustNoErr(t, err, "open at v72")

	wantCut := []string{`{"carried":[{"bin":41,"epoch":4,"seq":2,"net":-7},{"bin":52,"epoch":1,"seq":5,"net":-12}]}`}
	if got := v72Rows(t, db, "cutover"); strings.Join(got, "|") != strings.Join(wantCut, "|") {
		t.Errorf("cutover rows = %q, want %q", got, wantCut)
	}
	wantDrops := []string{
		`{"seat":5,"part":"PART-A","parts":5,"reason":"upgrade","by":"edge:upgrade"}`,
		`{"seat":6,"part":"PART-B","parts":4,"reason":"upgrade","by":"edge:upgrade"}`,
	}
	if got := v72Rows(t, db, "hold_dropped"); strings.Join(got, "|") != strings.Join(wantDrops, "|") {
		t.Errorf("hold_dropped rows = %q, want %q", got, wantDrops)
	}
	if holds, unsent := v72Open(t, db); holds != "" || unsent != "3" {
		t.Errorf("open holds %q, unsent outbox rows %q; want none open and only the heartbeat (3) unsent", holds, unsent)
	}
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 72), "migrate down 72")
	db, err = openAt(path, 72)
	testutil.MustNoErr(t, err, "reopen: v72 runs again")
	defer db.Close()
	if got := v72Rows(t, db, "cutover"); len(got) != 1 {
		t.Errorf("after down and up the log holds %d cutover rows, want the first alone: %q", len(got), got)
	}
	if got := v72Rows(t, db, "hold_dropped"); len(got) != 4 {
		t.Errorf("after down and up the log holds %d hold_dropped rows, want 4 (the reopened holds dropped again): %q",
			len(got), got)
	}
	if holds, unsent := v72Open(t, db); holds != "" || unsent != "3" {
		t.Errorf("after down and up: open holds %q, unsent %q; want none open and only 3 unsent", holds, unsent)
	}
}

// TestV72_TheDownStepReopensTheHoldsItDropped pins v72's down step: the holds
// v72 dropped are open again as they were, a hold resolved before it stays
// resolved, and the log's rows stay.
func TestV72_TheDownStepReopensTheHoldsItDropped(t *testing.T) {
	t.Parallel()
	path := v72Fixture(t)
	db, err := openAt(path, 72)
	testutil.MustNoErr(t, err, "open at v72")
	db.Close()
	testutil.MustNoErr(t, MigrateDown(path, 72), "migrate down 72")
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open the v71 file")
	defer raw.Close()
	var holds string
	testutil.MustNoErr(t, raw.QueryRow(`SELECT group_concat(id || ':' || COALESCE(resolved_at, '-') || ':' || resolution
		|| ':' || resolved_by, ',') FROM (SELECT * FROM catid_holds ORDER BY id)`).Scan(&holds), "the holds")
	if want := "1:-::,2:-::,3:-::,4:2026-01-01:charged:op"; holds != want {
		t.Errorf("holds after the down step = %q, want %q", holds, want)
	}
	var cuts int
	testutil.MustNoErr(t, raw.QueryRow(`SELECT COUNT(*) FROM station_log WHERE kind = 'cutover'`).Scan(&cuts), "cutover rows")
	if cuts != 1 {
		t.Errorf("the down step left %d cutover rows, want 1: the log's rows are never deleted", cuts)
	}
}

// TestV72_ABornEdgeWritesNoCutoverRow pins D27 (2): a database born at the
// head (the baseline) runs no upgrade migration, so it holds no cutover row
// and counts from its log's start.
func TestV72_ABornEdgeWritesNoCutoverRow(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "born.db"))
	testutil.MustNoErr(t, err, "born")
	defer db.Close()
	if got := v72Rows(t, db, "cutover"); len(got) != 0 {
		t.Errorf("a born Edge holds cutover rows %q, want none", got)
	}
}
