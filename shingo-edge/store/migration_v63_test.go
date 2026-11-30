package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

const (
	v63ClaimsCol = `SELECT COUNT(*) FROM pragma_table_info('style_node_claims') WHERE name = 'changeover_paired_staging'`
	v63QuarCol   = `SELECT COUNT(*) FROM pragma_table_info('style_node_claims_quarantine') WHERE name = 'changeover_paired_staging'`
)

// TestV63_DownLeavesWhatV62Runs pins v63's way back: a born database with a
// paired position's pick on a claim, brought down through `migrate down 63`, is at
// v62 with the column gone from both tables and the claim kept (the pick is
// what the down step loses: the release before plans the paired position at
// its source, which is what a blank pick plans here); this build's start puts
// both columns back, blank, at v63.
func TestV63_DownLeavesWhatV62Runs(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v63.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("born: %v", err)
	}
	db.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V63')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'STYLE-V63')`,
		`INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, paired_core_node, changeover_paired_staging)
			VALUES (1, 'V63-PRESS', 'produce', 'two_robot_press_index', 'V63-PRESS-B', 'V63-STAGE')`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()
	for v := latestVersion(); v > 63; v-- { // the versions above v63, newest first
		if err := MigrateDown(path, v); err != nil {
			t.Fatalf("migrate down %d: %v", v, err)
		}
	}
	if got := v62Count(t, path, v62Head); got != 63 {
		t.Fatalf("the born database brought down to v63 is at v%d", got)
	}
	if err := MigrateDown(path, 63); err != nil {
		t.Fatalf("migrate down 63: %v", err)
	}
	if got := v62Count(t, path, v62Head); got != 62 {
		t.Errorf("head v%d after down 63, want v62", got)
	}
	if n := v62Count(t, path, v63ClaimsCol) + v62Count(t, path, v63QuarCol); n != 0 {
		t.Errorf("%d of the two tables still have changeover_paired_staging after down 63, want none", n)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM style_node_claims WHERE core_node_name = 'V63-PRESS'`); n != 1 {
		t.Errorf("%d claims on V63-PRESS after down 63, want the one kept", n)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatalf("this build after down 63: %v", err)
	}
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d", got, latestVersion())
	}
	if n := v62Count(t, path, v63ClaimsCol) + v62Count(t, path, v63QuarCol); n != 2 {
		t.Errorf("%d of the two tables have changeover_paired_staging after the start, want both", n)
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM style_node_claims WHERE changeover_paired_staging = ''`); n != 1 {
		t.Errorf("%d claims read a blank pick after the start, want the one", n)
	}
}
