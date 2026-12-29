package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

const v66Col = `SELECT COUNT(*) FROM pragma_table_info('process_nodes') WHERE name = 'derived'`

// TestV66_DownLeavesWhatV65Runs pins v66's way back: a born database with a
// derived seat row, brought down through `migrate down 66`, is at v65 with the
// column gone and the row kept as a live row on no screen, what a changeover
// START's mint leaves for the release before; this build's start puts the
// column back, every row unmarked.
func TestV66_DownLeavesWhatV65Runs(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v66.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "")
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V66')`,
		`INSERT INTO process_nodes (process_id, core_node_name, code, name, derived) VALUES (1, 'V66-BACK', 'V66-BACK', 'V66-BACK', 1)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()
	for v := latestVersion(); v > 66; v-- { // the versions above v66, newest first
		if err := MigrateDown(path, v); err != nil {
			t.Fatalf("migrate down %d: %v", v, err)
		}
	}
	if got := v62Count(t, path, v62Head); got != 66 {
		t.Fatalf("the born database brought down to v66 is at v%d", got)
	}
	testutil.MustNoErr(t, MigrateDown(path, 66), "migrate down 66")
	if got := v62Count(t, path, v62Head); got != 65 {
		t.Errorf("head v%d after down 66, want v65", got)
	}
	if n := v62Count(t, path, v66Col); n != 0 {
		t.Errorf("process_nodes still has derived after down 66")
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM process_nodes
		WHERE core_node_name = 'V66-BACK' AND deleted_at IS NULL AND operator_station_id IS NULL`); n != 1 {
		t.Errorf("%d live rows on no screen for V66-BACK after down 66, want the one kept", n)
	}
	db, err = Open(path)
	testutil.MustNoErr(t, err, "this build after down 66")
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM process_nodes WHERE derived = 0`); n != 1 {
		t.Errorf("%d unmarked rows after the start, want the one", n)
	}
}
