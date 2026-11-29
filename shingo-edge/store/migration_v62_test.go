package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// v61File is a database as the release before v62 leaves it: born on this
// build, then `migrate down 63` and `migrate down 62`. rows is SQL run on it
// at v61, each statement on its own.
func v61File(t *testing.T, rows ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v61.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("born: %v", err)
	}
	db.Close()
	for v := latestVersion(); v >= 62; v-- { // every version above v61, newest first
		if err := MigrateDown(path, v); err != nil {
			t.Fatalf("migrate down %d: %v", v, err)
		}
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range append([]string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V62')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'LIVE-STYLE'), (2, 1, 'GONE-STYLE')`,
		`UPDATE styles SET deleted_at = datetime('now') WHERE id = 2`,
	}, rows...) {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return path
}

// v62Count is one count read off the file at path.
func v62Count(t *testing.T, path, query string) int {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

const (
	v62Head      = `SELECT MAX(version) FROM schema_migrations`
	v62ClaimsCol = `SELECT COUNT(*) FROM pragma_table_info('style_node_claims') WHERE name = 'second_paired_core_node'`
	v62QuarCol   = `SELECT COUNT(*) FROM pragma_table_info('style_node_claims_quarantine') WHERE name = 'second_paired_core_node'`
)

// TestV62_ALiveThirdPositionRefusesTheUpgrade pins v62's refusal: a start on a
// v61 file where a style or a recipe that can still run names a third position
// fails, naming each one, and leaves the file at v61 with every third position
// where it was; a file whose third positions no style can run (a retired claim,
// a deleted style's, an archived recipe's) is upgraded, the column gone.
func TestV62_ALiveThirdPositionRefusesTheUpgrade(t *testing.T) {
	t.Parallel()
	claim := func(style int, node, third, retired string) string {
		return `INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, paired_core_node,
			second_paired_core_node, retired_at) VALUES (` + map[int]string{1: "1", 2: "2", 9: "9"}[style] + `, '` + node +
			`', 'produce', 'two_robot_press_index', '` + node + `-B', '` + third + `', ` + retired + `)`
	}
	recipe := func(name, archived string) string {
		return `INSERT INTO flow_presets (process_id, name, flow_json, archived_at) VALUES (1, '` + name +
			`', '{"cells":[{"core_node_name":"R1","paired_core_node":"R1-B","second_paired_core_node":"R1-C"}]}', ` + archived + `)`
	}
	for _, c := range []struct {
		name  string
		rows  []string
		names []string // what the refusal names; none: the upgrade runs
	}{
		{"a live style's claim", []string{claim(1, "L1", "L1-C", "NULL")},
			[]string{"style 'LIVE-STYLE'", "line L1 (third position L1-C)"}},
		{"a recipe not archived", []string{recipe("REC-LIVE", "NULL")},
			[]string{"recipe 'REC-LIVE' v1", "line R1 (third position R1-C)"}},
		{"both, each named", []string{claim(1, "L1", "L1-C", "NULL"), recipe("REC-LIVE", "NULL")},
			[]string{"2 still name a third position", "LIVE-STYLE", "REC-LIVE"}},
		{"no style can run them", []string{
			claim(1, "L2", "L2-C", "datetime('now')"), // a retired claim
			claim(2, "L3", "L3-C", "NULL"),            // a deleted style's
			claim(9, "L4", "L4-C", "NULL"),            // a style row that is gone (a plant has one)
			recipe("REC-OLD", "datetime('now')"),      // an archived recipe
			claim(1, "L5", "", "NULL"),                // a live two-position press
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := v61File(t, c.rows...)
			thirds := `SELECT COUNT(*) FROM style_node_claims WHERE second_paired_core_node <> ''`
			before := v62Count(t, path, thirds)
			db, err := Open(path)
			if c.names == nil {
				if err != nil {
					t.Fatalf("start: %v, want the upgrade", err)
				}
				db.Close()
				if got := v62Count(t, path, v62Head); got != latestVersion() {
					t.Errorf("head v%d, want v%d (v62, then the versions above it)", got, latestVersion())
				}
				if v62Count(t, path, v62ClaimsCol)+v62Count(t, path, v62QuarCol) != 0 {
					t.Error("the third position's column is still there")
				}
				return
			}
			if err == nil {
				db.Close()
				t.Fatal("the start upgraded a file where a third position can still run; want the refusal")
			}
			for _, n := range c.names {
				if !strings.Contains(err.Error(), n) {
					t.Errorf("the refusal does not name %q: %v", n, err)
				}
			}
			if !strings.Contains(err.Error(), "Nothing was changed") {
				t.Errorf("the refusal does not say nothing was changed: %v", err)
			}
			if got := v62Count(t, path, v62Head); got != 61 {
				t.Errorf("head v%d after the refusal, want v61", got)
			}
			if got := v62Count(t, path, thirds); got != before {
				t.Errorf("%d third positions after the refusal, want the %d there were", got, before)
			}
		})
	}
}

// TestV62_DownLeavesWhatV61Runs pins v62's way back: `migrate down 62` takes
// the file to v61 with both columns back, typed as v61 had them and blank on
// every row (what every live claim was when v62 ran), and this build's next
// start runs v62 again.
func TestV62_DownLeavesWhatV61Runs(t *testing.T) {
	t.Parallel()
	path := v61File(t, `INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, paired_core_node)
		VALUES (1, 'D1', 'produce', 'two_robot_press_index', 'D1-B')`)
	if got := v62Count(t, path, v62Head); got != 61 {
		t.Fatalf("head v%d after down 62, want v61", got)
	}
	for _, c := range []struct{ query, want string }{
		{`SELECT type || '|' || "notnull" || '|' || COALESCE(dflt_value, '') FROM pragma_table_info('style_node_claims')
			WHERE name = 'second_paired_core_node'`, "TEXT|1|''"},
		{`SELECT type || '|' || "notnull" || '|' || COALESCE(dflt_value, '') FROM pragma_table_info('style_node_claims_quarantine')
			WHERE name = 'second_paired_core_node'`, "TEXT|0|"},
	} {
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		err = raw.QueryRow(c.query).Scan(&got)
		raw.Close()
		if err != nil || got != c.want {
			t.Errorf("%s = %q (%v), want %q", c.query, got, err, c.want)
		}
	}
	if n := v62Count(t, path, `SELECT COUNT(*) FROM style_node_claims WHERE second_paired_core_node <> ''`); n != 0 {
		t.Errorf("%d claims read a third position after down 62, want none", n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("this build after down 62: %v", err)
	}
	db.Close()
	if got := v62Count(t, path, v62Head); got != latestVersion() {
		t.Errorf("head v%d after the start, want v%d (v62, then the versions above it)", got, latestVersion())
	}
}
