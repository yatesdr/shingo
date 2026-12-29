package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

const v67Col = `SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'closed_bin_id'`

// TestV67_DownLeavesWhatV66Runs pins v67's way back: a born database with a
// seat holding a closed cart (seeded at v69, where the column is), brought
// down through `migrate down 67`, is at v66 with the column gone and the seat
// kept as the empty seat the release before leaves; this build's start
// writes no RELEASE row for it, every seat open.
func TestV67_DownLeavesWhatV66Runs(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v67.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 70; v-- { // the versions above v70, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down above v70")
	}
	testutil.MustNoErr(t, MigrateDown(path, 70), "migrate down 70, to the release that has the column")
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V67')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES (1, 1, 'V67-SEAT', 'V67-SEAT', 'V67-SEAT')`,
		`INSERT INTO process_node_runtime_states (process_node_id, last_bin_id, closed_bin_id) VALUES (1, 6701, 6701)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()
	for v := v62Count(t, path, v62Head); v > 67; v-- { // the versions above v67, newest first
		if err := MigrateDown(path, v); err != nil {
			t.Fatalf("migrate down %d: %v", v, err)
		}
	}
	if got := v62Count(t, path, v62Head); got != 67 {
		t.Fatalf("the born database brought down to v67 is at v%d", got)
	}
	testutil.MustNoErr(t, MigrateDown(path, 67), "migrate down 67")
	if got := v62Count(t, path, v62Head); got != 66 {
		t.Errorf("head v%d after down 67, want v66", got)
	}
	if n := v62Count(t, path, v67Col); n != 0 {
		t.Errorf("process_node_runtime_states still has closed_bin_id after down 67")
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM process_node_runtime_states
		WHERE process_node_id = 1 AND active_bin_id IS NULL AND last_bin_id = 6701`); n != 1 {
		t.Errorf("%d empty seats that last held 6701 after down 67, want the one kept", n)
	}
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 67")
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM station_log WHERE kind = 'release'`); n != 0 {
		t.Errorf("%d RELEASE rows after the start, want none: the seat is open", n)
	}
}
