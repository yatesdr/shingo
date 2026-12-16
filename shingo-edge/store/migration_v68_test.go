package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

const v68Col = `SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'told_seq'`

// v68Seats is a born database at path, brought down to v69 (where the closed
// cart is a column), with five seats on one process, each in a shape v68
// starts the told stamp from: a placed_seq and a cart (6801 at 41), a
// placed_seq and no cart (the cart left; 7), a cart and no placed_seq (6803),
// only a closed cart and no placed_seq (6804), and nothing.
func v68Seats(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v68.db")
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
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V68')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES
			(1, 1, 'V68-A', 'V68-A', 'V68-A'), (2, 1, 'V68-B', 'V68-B', 'V68-B'), (3, 1, 'V68-C', 'V68-C', 'V68-C'),
			(4, 1, 'V68-D', 'V68-D', 'V68-D'), (5, 1, 'V68-E', 'V68-E', 'V68-E')`,
		`INSERT INTO process_node_runtime_states (process_node_id, active_bin_id, closed_bin_id, placed_seq) VALUES
			(1, 6801, NULL, 41), (2, NULL, NULL, 7), (3, 6803, NULL, NULL), (4, NULL, 6804, NULL), (5, NULL, NULL, NULL)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return path
}

// toldSeqs is every seat's told stamp at path, by process node, -1 for none.
func toldSeqs(t *testing.T, path string) map[int64]int64 {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	defer raw.Close()
	rows, err := raw.Query(`SELECT process_node_id, COALESCE(told_seq, -1) FROM process_node_runtime_states`)
	testutil.MustNoErr(t, err, "read the told stamps")
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, seq int64
		testutil.MustNoErr(t, rows.Scan(&id, &seq), "scan")
		out[id] = seq
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// TestV68_TheToldStampStartsFromWhatTheSeatHolds pins v68's three starts on a
// v67 database: a seat with a placed_seq starts at it, cart or none; one
// holding a cart with none starts at 0; one holding nothing starts with no
// told stamp. One holding only a closed cart starts with none at v68, and v70,
// which writes its RELEASE row, starts it at 0.
func TestV68_TheToldStampStartsFromWhatTheSeatHolds(t *testing.T) {
	t.Parallel()
	path := v68Seats(t)
	for v := v62Count(t, path, v62Head); v >= 68; v-- { // to v67, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down")
	}
	if n := v62Count(t, path, v68Col); n != 0 {
		t.Fatalf("the database brought down to v67 still has told_seq")
	}
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build on the v67 database")
	db.Close()
	got := toldSeqs(t, path)
	for id, want := range map[int64]int64{1: 41, 2: 7, 3: 0, 4: 0, 5: -1} {
		if got[id] != want {
			t.Errorf("seat %d starts at told stamp %d, want %d (-1: none)", id, got[id], want)
		}
	}
}

// TestV68_DownLeavesWhatV67Runs pins v68's way back: a born database whose
// seats hold told stamps, brought down through `migrate down 68`, is at v67
// with the column gone and every seat's cart and placed_seq kept; this
// build's start puts the column back.
func TestV68_DownLeavesWhatV67Runs(t *testing.T) {
	t.Parallel()
	path := v68Seats(t)
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	_, err = raw.Exec(`UPDATE process_node_runtime_states SET told_seq = 90 WHERE process_node_id IN (1, 5)`)
	raw.Close()
	testutil.MustNoErr(t, err, "tell two seats")
	for v := v62Count(t, path, v62Head); v > 68; v-- { // the versions above v68, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down")
	}
	testutil.MustNoErr(t, MigrateDown(path, 68), "migrate down 68")
	if got := v62Count(t, path, v62Head); got != 67 {
		t.Errorf("head v%d after down 68, want v67", got)
	}
	if n := v62Count(t, path, v68Col); n != 0 {
		t.Errorf("process_node_runtime_states still has told_seq after down 68")
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM process_node_runtime_states WHERE
		(process_node_id = 1 AND active_bin_id = 6801 AND placed_seq = 41) OR
		(process_node_id = 4 AND closed_bin_id = 6804)`); n != 2 {
		t.Errorf("%d of the two seats kept their carts and stamps after down 68", n)
	}
	db, err := Open(path)
	testutil.MustNoErr(t, err, "this build after down 68")
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
	if got := toldSeqs(t, path); got[1] != 41 || got[5] != -1 {
		t.Errorf("after the start the told stamps are %v, want seat 1 at 41 and seat 5 with none", got)
	}
}
