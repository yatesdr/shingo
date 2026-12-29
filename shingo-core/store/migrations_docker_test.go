//go:build docker

package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/internal/helpers"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
	"shingocore/store/schema"
)

// rowsOf is a one-text-column query's rows, in order.
func rowsOf(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "")
		out = append(out, s)
	}
	testutil.MustNoErr(t, rows.Err(), "")
	return out
}

// tableComment is a table's COMMENT, "" when it has none.
func tableComment(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var c sql.NullString
	testutil.MustNoErr(t, db.QueryRow(`SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, table).Scan(&c), "")
	return c.String
}

// TestV186_ReportRowsPerStationAndProcess: v186 keys plant_claims_reports by
// (station_uid, process_id), so two stations' rows for one process stand side
// by side. Down keeps one row per process, the one of the station the mirror
// names, else the newest, and puts the one-row-per-process key and v185's
// comment back; up again restores the key and the comment and keeps every row
// down kept; a re-run of up (its row deleted) changes nothing.
func TestV186_ReportRowsPerStationAndProcess(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	key := func() string { return schema.ConstraintDef(db, "plant_claims_reports", "plant_claims_reports_pkey") }
	const rowsQ = `SELECT process_id || ':' || station_uid || ':' || digest FROM plant_claims_reports ORDER BY process_id, station_uid`
	if got := key(); got != "PRIMARY KEY (station_uid, process_id)" {
		t.Fatalf("plant_claims_reports key at this build = %q, want the station and the process", got)
	}
	for _, q := range []string{
		// P1: two stations, the mirror names the older writer's; P2: one; P3:
		// two, no mirror row, so the newest is kept.
		`INSERT INTO plant_claims_reports (station_uid, process_id, digest, received_at) VALUES
		   ('stn-a', 'P1', 'a1', '2026-06-01T10:00:00Z'), ('stn-b', 'P1', 'b1', '2026-06-01T11:00:00Z'),
		   ('stn-a', 'P2', 'a2', '2026-06-01T10:00:00Z'),
		   ('stn-a', 'P3', 'a3', '2026-06-01T12:00:00Z'), ('stn-b', 'P3', 'b3', '2026-06-01T11:00:00Z')`,
		`INSERT INTO process_styles (process_id, style_id, station_uid) VALUES ('P1', 'S1', 'stn-a')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	upComment := tableComment(t, db.DB, "plant_claims_reports")

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 186), "down through 186")
	if got := key(); got != "PRIMARY KEY (process_id)" {
		t.Errorf("key after down = %q, want v185's, the process alone", got)
	}
	kept := []string{"P1:stn-a:a1", "P2:stn-a:a2", "P3:stn-a:a3"}
	if got := rowsOf(t, db.DB, rowsQ); !reflect.DeepEqual(got, kept) {
		t.Errorf("rows after down = %v, want %v (the mirror's station, else the newest)", got, kept)
	}
	if got, want := tableComment(t, db.DB, "plant_claims_reports"), "Per process, the station whose plant-claims report the mirror holds and the digest it carried (v143); read back onto each station's heartbeat ack."; got != want {
		t.Errorf("comment after down = %q, want v185's %q", got, want)
	}

	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up again (boot %d): %v", boot, err)
		}
		up.Close()
		if got := key(); got != "PRIMARY KEY (station_uid, process_id)" {
			t.Errorf("boot %d: key = %q, want the station and the process", boot, got)
		}
		if got := rowsOf(t, db.DB, rowsQ); !reflect.DeepEqual(got, kept) {
			t.Errorf("boot %d: rows = %v, want %v", boot, got, kept)
		}
		if got := tableComment(t, db.DB, "plant_claims_reports"); got != upComment {
			t.Errorf("boot %d: comment = %q, want the one this build is born with, %q", boot, got, upComment)
		}
		// The second boot re-runs v186 on its own result.
		if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 186`); err != nil {
			t.Fatal(err)
		}
	}
}

// TestV187_TheCatalogDigestColumn: v187 adds edge_cells.catalog_digest with
// an empty default; down drops it and keeps every cell; up again brings it back
// empty on every row (the next catalog an Edge sends writes it), and a re-run
// of up changes nothing.
func TestV187_TheCatalogDigestColumn(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, db.UpsertEdgeCells("stn-a", []store.EdgeCell{{CellLabel: "PLC-1"}}, "d1"), "")
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 187), "down through 187")
	if !schema.ColumnAbsent(db, "edge_cells", "catalog_digest") {
		t.Fatal("edge_cells.catalog_digest is there after down 187")
	}
	const cellsQ = `SELECT station_uid || ':' || cell_label || ':' || stale::text FROM edge_cells ORDER BY station_uid, cell_label`
	if got := rowsOf(t, db.DB, cellsQ); !reflect.DeepEqual(got, []string{"stn-a:PLC-1:false"}) {
		t.Errorf("cells after down = %v, want the one live cell", got)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up again (boot %d): %v", boot, err)
		}
		up.Close()
		if got := rowsOf(t, db.DB, `SELECT cell_label || ':' || catalog_digest FROM edge_cells ORDER BY cell_label`); !reflect.DeepEqual(got, []string{"PLC-1:"}) {
			t.Errorf("boot %d: cells = %v, want the cell with no digest", boot, got)
		}
		if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 187`); err != nil {
			t.Fatal(err)
		}
	}
}

// TestV188_NotesGoAndTheRegistryCommentsAreTrue: v188 drops
// cms_transactions.notes and corrects edge_registry's comments (an Edge mints
// its own uid; Core mints one only at enrollment). Down brings the column back
// with its default and v185's comments; up again drops it and applies the true
// text; a re-run of up changes nothing.
func TestV188_NotesGoAndTheRegistryCommentsAreTrue(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	stationUID := func() string {
		t.Helper()
		var c sql.NullString
		testutil.MustNoErr(t, db.QueryRow(`SELECT col_description('public.edge_registry'::regclass,
			(SELECT attnum FROM pg_attribute WHERE attrelid = 'public.edge_registry'::regclass AND attname = 'station_uid'))`).Scan(&c), "")
		return c.String
	}
	check := func(when string, notes bool, mints string) {
		t.Helper()
		if got := schema.ColumnExists(db, "cms_transactions", "notes"); got != notes {
			t.Errorf("%s: cms_transactions.notes there = %v, want %v", when, got, notes)
		}
		for what, c := range map[string]string{"table": tableComment(t, db.DB, "edge_registry"), "station_uid": stationUID()} {
			if !strings.Contains(c, mints) {
				t.Errorf("%s: edge_registry's %s comment does not say %q:\n%s", when, what, mints, c)
			}
		}
	}
	check("at this build", false, "by the Edge at its first boot")
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 188), "down through 188")
	check("after down", true, "Core mints")
	if _, err := db.Exec(`WITH n AS (INSERT INTO nodes (name) VALUES ('V188-N') RETURNING id)
		INSERT INTO cms_transactions (node_id, cat_id, source_type) SELECT id, 'C1', 'movement' FROM n`); err != nil {
		t.Fatalf("v0.18.0's insert, which names no notes: %v", err)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up again (boot %d): %v", boot, err)
		}
		up.Close()
		check(fmt.Sprintf("boot %d", boot), false, "by the Edge at its first boot")
		if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 188`); err != nil {
			t.Fatal(err)
		}
	}
}

// TestV189_CellConfigGoesAndV185StillReRuns: v189 drops cell_config. v185
// renames two of its columns and comments one, so a re-run of v185 on a
// database past v189 (its row deleted, as the runner does on a failed verify)
// must neither fail nor loop: it boots, twice. Down recreates the table empty
// in v185's shape, its key, index and comment; up again drops it.
func TestV189_CellConfigGoesAndV185StillReRuns(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	if !schema.TableAbsent(db, "cell_config") {
		t.Fatal("cell_config is there at this build")
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 185`); err != nil {
		t.Fatal(err)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("boot %d after v185's row went (v185 re-runs past v189): %v", boot, err)
		}
		up.Close()
	}
	var applied int
	if err := db.QueryRow(`SELECT count(*) FROM schema_migrations WHERE version = 185`).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("v185 recorded %d times (err %v) after its re-run, want once", applied, err)
	}

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 189), "down through 189")
	if got := schema.ConstraintDef(db, "cell_config", "cell_config_pkey"); got != "PRIMARY KEY (cell_label)" {
		t.Errorf("cell_config key after down = %q, want PRIMARY KEY (cell_label)", got)
	}
	if !schema.IndexExists(db, "cell_config_station_uid_idx") {
		t.Error("cell_config_station_uid_idx is missing after down")
	}
	var rows int
	var comment sql.NullString
	testutil.MustNoErr(t, db.QueryRow(`SELECT (SELECT count(*) FROM cell_config), col_description('public.cell_config'::regclass, 1)`).Scan(&rows, &comment), "")
	if rows != 0 || !strings.Contains(comment.String, "(cell_id until v185)") {
		t.Errorf("after down: %d rows, cell_label comment %q; want an empty table with v185's comment", rows, comment.String)
	}
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up again")
	up.Close()
	if !schema.TableAbsent(db, "cell_config") {
		t.Error("cell_config is there after up again")
	}
}

// TestV191_TheThirdPositionGoesAndDownTakesTheOldInsert: v191 drops
// style_claims.second_paired_core_node, the index press's third position. Down
// brings it back blank, and the release before this one's insert, which names
// it, and its read of the claimed nodes both run;
// up again drops it, the value with it; a re-run of up (its row deleted)
// changes nothing.
func TestV191_TheThirdPositionGoesAndDownTakesTheOldInsert(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() bool { return schema.ColumnExists(db, "style_claims", "second_paired_core_node") }
	if there() {
		t.Fatal("style_claims.second_paired_core_node is there at this build")
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 191), "down through 191")
	if !there() {
		t.Fatal("style_claims.second_paired_core_node is missing after down")
	}
	if got := rowsOf(t, db.DB, `SELECT data_type || '|' || is_nullable || '|' || coalesce(column_default, 'no default') FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'style_claims' AND column_name = 'second_paired_core_node'`); !reflect.DeepEqual(got, []string{"text|NO|''::text"}) {
		t.Errorf("the column after down = %v, want [text|NO|''::text], the baseline's", got)
	}
	if _, err := db.Exec(`INSERT INTO style_claims
		 (process_id, style_id, core_node_name, role, swap_mode, payload_code,
		  containment_destination, allowed_payload_codes, uop_capacity, reorder_point, seq,
		  inbound_source, outbound_destination, paired_core_node, second_paired_core_node,
		  partial_destination)
		 VALUES ('P1','S1','V191-A','produce','two_robot_press_index','','','[]',0,0,0,'','','V191-B','V191-C','')`); err != nil {
		t.Fatalf("the release before's insert, which names the third position: %v", err)
	}
	if got := rowsOf(t, db.DB, `SELECT p.name FROM style_claims sc
		CROSS JOIN LATERAL (VALUES (sc.core_node_name), (sc.paired_core_node), (sc.second_paired_core_node)) AS p(name)
		ORDER BY p.name`); !reflect.DeepEqual(got, []string{"V191-A", "V191-B", "V191-C"}) {
		t.Errorf("the release before's read of a claim's positions = %v, want [V191-A V191-B V191-C]", got)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up again (boot %d): %v", boot, err)
		}
		up.Close()
		if there() {
			t.Errorf("boot %d: style_claims.second_paired_core_node is there after up", boot)
		}
		if got := rowsOf(t, db.DB, `SELECT core_node_name || '|' || paired_core_node FROM style_claims`); !reflect.DeepEqual(got, []string{"V191-A|V191-B"}) {
			t.Errorf("boot %d: the claim after up = %v, want [V191-A|V191-B]: up drops the column, not the row", boot, got)
		}
		if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 191`); err != nil {
			t.Fatal(err)
		}
	}
}

// v192Seed is a loader with four windows, by name, and carrier types by code,
// written as the release before writes them: the loader page's list in
// bin_loader_home_bin_types, the nodes page's in node_bin_types with its mode.
type v192Seed struct {
	db     *store.DB
	types  map[string]int64
	nodeID map[string]int64
	loader int64
}

func newV192Seed(t *testing.T, db *store.DB, prefix string, windows ...string) *v192Seed {
	t.Helper()
	s := &v192Seed{db: db, types: map[string]int64{}, nodeID: map[string]int64{}}
	for _, c := range []string{"A", "B", "C"} {
		bt := &bins.BinType{Code: prefix + "-" + c}
		testutil.MustNoErr(t, db.CreateBinType(bt), "")
		s.types[c] = bt.ID
	}
	grp, err := db.CreateNodeGroup(prefix + "-G")
	testutil.MustNoErr(t, err, "")
	s.nodeID["G"] = grp
	if s.loader, err = db.CreateLoader(loaders.Loader{Name: prefix + "-L", Role: loaders.RoleProduce,
		Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator}); err != nil {
		t.Fatal(err)
	}
	for i, w := range windows {
		n := &nodes.Node{Name: prefix + "-" + w, Enabled: true}
		if strings.HasSuffix(w, "-IN-G") {
			n.ParentID = &grp
		}
		testutil.MustNoErr(t, db.CreateNode(n), "")
		s.nodeID[w] = n.ID
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: s.loader, PositionNodeID: n.ID, SortOrder: i}), "")
	}
	return s
}

func (s *v192Seed) ids(codes ...string) []int64 {
	out := make([]int64, 0, len(codes))
	for _, c := range codes {
		out = append(out, s.types[c])
	}
	return out
}

// nodeList gives a node its own Allowed Bin Types and mode, as the nodes page.
func (s *v192Seed) nodeList(t *testing.T, node, mode string, codes ...string) {
	t.Helper()
	testutil.MustNoErr(t, s.db.SetNodeBinTypes(s.nodeID[node], s.ids(codes...)), "")
	testutil.MustNoErr(t, s.db.SetNodeProperty(s.nodeID[node], "bin_type_mode", mode), "")
}

// windowList writes the loader page's list as the release before did (its
// SetHomeBinTypes: the window's rows replaced).
func (s *v192Seed) windowList(t *testing.T, window string, codes ...string) {
	t.Helper()
	if _, err := s.db.Exec(`DELETE FROM bin_loader_home_bin_types WHERE position_node_id=$1`, s.nodeID[window]); err != nil {
		t.Fatal(err)
	}
	for _, id := range s.ids(codes...) {
		if _, err := s.db.Exec(`INSERT INTO bin_loader_home_bin_types (position_node_id, bin_type_id) VALUES ($1,$2)`,
			s.nodeID[window], id); err != nil {
			t.Fatal(err)
		}
	}
}

// effective is a window's Allowed Bin Types as this build reads them, by code.
func (s *v192Seed) effective(t *testing.T, window string) string {
	t.Helper()
	bts, err := s.db.GetEffectiveBinTypes(s.nodeID[window])
	testutil.MustNoErr(t, err, "")
	codes := make([]string, 0, len(bts))
	for _, bt := range bts {
		codes = append(codes, bt.Code)
	}
	return strings.Join(codes, ",")
}

// v192OldRead is the release before's read of the loader page's lists (its
// ListHomeBinTypes, verbatim), as "window:codes" rows.
func v192OldRead(t *testing.T, db *sql.DB, loaderID int64) []string {
	t.Helper()
	rows, err := db.Query(`SELECT t.position_node_id, bt.code
		FROM bin_loader_home_bin_types t
		JOIN bin_types bt ON bt.id = t.bin_type_id
		JOIN bin_loader_homes h ON h.position_node_id = t.position_node_id
		WHERE h.loader_id=$1
		ORDER BY t.position_node_id, bt.code`, loaderID)
	testutil.MustNoErr(t, err, "the release before's read")
	defer rows.Close()
	byNode := map[int64][]string{}
	var order []int64
	for rows.Next() {
		var id int64
		var code string
		testutil.MustNoErr(t, rows.Scan(&id, &code), "")
		if _, seen := byNode[id]; !seen {
			order = append(order, id)
		}
		byNode[id] = append(byNode[id], code)
	}
	out := []string{}
	for _, id := range order {
		var name string
		testutil.MustNoErr(t, db.QueryRow(`SELECT name FROM nodes WHERE id=$1`, id).Scan(&name), "")
		out = append(out, name+":"+strings.Join(byNode[id], ","))
	}
	return out
}

// TestV192_TwoListsThatDisagreeRefuseTheUpgrade: v192 drops the loader page's
// own carrier list (bin_loader_home_bin_types) and loses no list. A window
// whose list differs from the Allowed Bin Types its node has, its own or the
// one it inherits from its group, refuses the upgrade, naming the window and
// both lists, and nothing changes (the table and its rows stay, v192 is not
// recorded). Made one, the upgrade carries a window's list into a node that
// has none and inherits none, keeps a node's own list that equals the
// window's, giving both 'specific', and leaves a node that inherits a list
// equal to the window's inheriting it, so it follows its group's list later;
// a window with no list of its own is left as it was.
func TestV192_TwoListsThatDisagreeRefuseTheUpgrade(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 192), "down through 192")
	s := newV192Seed(t, db, "V192R", "CARRY", "EQUAL", "DIFFER", "NONE-IN-G", "SAME-IN-G", "WIDER-IN-G")
	s.windowList(t, "CARRY", "A")
	s.nodeList(t, "EQUAL", "all", "A", "B")
	s.windowList(t, "EQUAL", "B", "A")
	s.nodeList(t, "DIFFER", "specific", "A")
	s.windowList(t, "DIFFER", "B")
	s.nodeList(t, "G", "specific", "C")
	s.windowList(t, "SAME-IN-G", "C")
	s.windowList(t, "WIDER-IN-G", "A", "C")

	_, err := store.Open(cfg)
	for _, want := range []string{
		"V192R-DIFFER: the loader page lists V192R-B; its Allowed Bin Types are V192R-A",
		"V192R-WIDER-IN-G: the loader page lists V192R-A, V192R-C; its Allowed Bin Types, from its group, are V192R-C",
	} {
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "2 window(s)") {
			t.Fatalf("up with two lists that differ: %v, want the refusal naming %q, of 2 windows", err, want)
		}
	}
	t.Logf("the refusal: %v", err)
	if !schema.TableExists(db, "bin_loader_home_bin_types") {
		t.Fatal("the refused upgrade dropped the table")
	}
	if got := rowsOf(t, db.DB, `SELECT count(*)::text FROM schema_migrations WHERE version = 192`); got[0] != "0" {
		t.Error("the refused upgrade recorded v192")
	}
	if got := s.effective(t, "CARRY"); got != "" {
		t.Errorf("the refused upgrade carried CARRY's list into its node: %q", got)
	}

	s.windowList(t, "DIFFER", "A")
	s.windowList(t, "WIDER-IN-G", "C")
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up with the two lists made one")
	up.Close()
	if !schema.TableAbsent(db, "bin_loader_home_bin_types") {
		t.Error("the table is there after up")
	}
	for _, c := range []struct{ window, mode, effective string }{
		{"CARRY", "specific", "V192R-A"},
		{"EQUAL", "specific", "V192R-A,V192R-B"},
		{"DIFFER", "specific", "V192R-A"},
		{"NONE-IN-G", "", "V192R-C"},
		{"SAME-IN-G", "", "V192R-C"},
		{"WIDER-IN-G", "", "V192R-C"},
	} {
		if got := db.GetNodeProperty(s.nodeID[c.window], "bin_type_mode"); got != c.mode {
			t.Errorf("%s's mode after up = %q, want %q", c.window, got, c.mode)
		}
		if got := s.effective(t, c.window); got != c.effective {
			t.Errorf("%s's Allowed Bin Types after up = %q, want %q", c.window, got, c.effective)
		}
	}
	// It inherits, and is no copy: the group's list changed, its window follows.
	s.nodeList(t, "G", "specific", "B")
	if got := s.effective(t, "SAME-IN-G"); got != "V192R-B" {
		t.Errorf("SAME-IN-G's Allowed Bin Types after its group's list changed = %q, want the group's, V192R-B", got)
	}
}

// TestV192_DownTakesTheOldReadsAndTheyAnswerAsThisBuild: down makes the loader
// page's list again as the baseline declared it and fills it with each window's
// Allowed Bin Types as this build reads them (its own, its group's, none for
// 'all'), so the release before's read (its ListHomeBinTypes, verbatim) returns
// the list this build's readers asked for every window, and its write runs.
// Up again keeps every list, an inheriting window goes on inheriting, and a
// re-run of up changes nothing.
func TestV192_DownTakesTheOldReadsAndTheyAnswerAsThisBuild(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	if schema.TableExists(db, "bin_loader_home_bin_types") {
		t.Fatal("bin_loader_home_bin_types is there at this build")
	}
	s := newV192Seed(t, db, "V192D", "OWN", "INHERITS-IN-G", "ALL", "NONE")
	s.nodeList(t, "OWN", "specific", "B", "A")
	s.nodeList(t, "G", "specific", "C")
	s.nodeList(t, "ALL", "all", "A")
	want := map[string]string{"OWN": "V192D-A,V192D-B", "INHERITS-IN-G": "V192D-C", "ALL": "", "NONE": ""}
	for w, e := range want {
		if got := s.effective(t, w); got != e {
			t.Fatalf("fixture: %s takes %q at this build, want %q", w, got, e)
		}
	}

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 192), "down through 192")
	if got := rowsOf(t, db.DB, `SELECT conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'public.bin_loader_home_bin_types'::regclass ORDER BY conname`); !reflect.DeepEqual(got, []string{
		"bin_loader_home_bin_types_bin_type_id_fkey FOREIGN KEY (bin_type_id) REFERENCES bin_types(id) ON DELETE CASCADE",
		"bin_loader_home_bin_types_pkey PRIMARY KEY (position_node_id, bin_type_id)",
		"bin_loader_home_bin_types_position_node_id_fkey FOREIGN KEY (position_node_id) REFERENCES bin_loader_homes(position_node_id) ON DELETE CASCADE",
	}) {
		t.Errorf("the table after down = %v, want the baseline's key and foreign keys", got)
	}
	if got := tableComment(t, db.DB, "bin_loader_home_bin_types"); got != "What each loader window can physically take (v75)." {
		t.Errorf("the table's comment after down = %q, want the baseline's", got)
	}
	if got := v192OldRead(t, db.DB, s.loader); !reflect.DeepEqual(got, []string{
		"V192D-OWN:V192D-A,V192D-B", "V192D-INHERITS-IN-G:V192D-C",
	}) {
		t.Errorf("the release before reads %v, want each window's Allowed Bin Types as this build read them "+
			"(OWN its own, INHERITS-IN-G its group's, ALL and NONE nothing)", got)
	}
	s.windowList(t, "NONE", "B")
	if got := v192OldRead(t, db.DB, s.loader); len(got) != 3 {
		t.Errorf("the release before's write and read after it = %v, want three windows listed", got)
	}
	s.windowList(t, "NONE")

	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up again (boot %d): %v", boot, err)
		}
		up.Close()
		if !schema.TableAbsent(db, "bin_loader_home_bin_types") {
			t.Errorf("boot %d: the table is there after up", boot)
		}
		for w, e := range want {
			if got := s.effective(t, w); got != e {
				t.Errorf("boot %d: %s takes %q after down and up, want %q", boot, w, got, e)
			}
		}
		if got := db.GetNodeProperty(s.nodeID["INHERITS-IN-G"], "bin_type_mode"); got != "" {
			t.Errorf("boot %d: INHERITS-IN-G's mode after down and up = %q, want \"\": it inherits its group's "+
				"list, which down wrote as its window's list", boot, got)
		}
		if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 192`); err != nil {
			t.Fatal(err)
		}
	}
}

// TestV193_UpRecordsThePairsGroupsAndGroupsNothing: v193 adds
// bin_loaders.group_node_id and, over a database the release before ran,
// records exactly the groups Core had made: a live pair's two stage groups, by
// the name the release before found them by (the pair's name and the stage),
// and never a stage's own inbound source named the same. It groups nothing: a
// dedicated loader with parentless homes and a plant group named as that loader
// stay as they were, an archived pair's leftover group stays unowned, and no
// node changes its parent. Down drops the column and the release before's read
// by name finds the same groups. A re-run of up (its row deleted) changes
// nothing.
func TestV193_UpRecordsThePairsGroupsAndGroupsNothing(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() bool { return schema.ColumnExists(db, "bin_loaders", "group_node_id") }
	if !there() {
		t.Fatal("bin_loaders.group_node_id is missing at this build")
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 193), "down through 193")
	if there() {
		t.Fatal("bin_loaders.group_node_id is there after down")
	}
	// The release before's shape, written as it wrote it.
	group := func(name string) int64 {
		id, err := db.CreateNodeGroup(name)
		if err != nil {
			t.Fatalf("group %s: %v", name, err)
		}
		return id
	}
	node := func(name string, parent int64) int64 {
		n := &nodes.Node{Name: name, Enabled: true}
		if parent != 0 {
			n.ParentID = &parent
		}
		if err := db.CreateNode(n); err != nil {
			t.Fatalf("node %s: %v", name, err)
		}
		return n.ID
	}
	loader := func(name, role, layout, inbound string, second *int64, archived bool) int64 {
		id, err := db.CreateLoader(loaders.Loader{Name: name, Role: role, Layout: layout, Replenishment: "operator",
			InboundSource: inbound, SecondStageLoaderID: second})
		if err != nil {
			t.Fatalf("loader %s: %v", name, err)
		}
		if archived {
			if _, err := db.Exec(`UPDATE bin_loaders SET archived_at = NOW() WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	g1, g2 := group("V193 PAIR · stage 1"), group("V193 PAIR · stage 2")
	node("V193-S1-A", g1)
	node("V193-S2-A", g2)
	node("V193-S2-B", g2)
	two := loader("V193 PAIR · stage 2", "produce", "shared_window", "", nil, false)
	loader("V193 PAIR · stage 1", "consume", "shared_window", "", &two, false)
	// A pull-mode pair whose plant wait group happens to carry the stage-2 name:
	// the release before never took a stage's inbound source as its own group.
	group("V193 PULL · stage 1")
	wait := group("V193 PULL · stage 2")
	pullTwo := loader("V193 PULL · stage 2", "produce", "shared_window", "V193 PULL · stage 2", nil, false)
	loader("V193 PULL · stage 1", "consume", "shared_window", "", &pullTwo, false)
	// A dedicated loader whose homes stand in no group, and a plant group that
	// carries its name: the name rule is a pair's only.
	group("V193 DED")
	ded := loader("V193 DED", "produce", "dedicated_positions", "", nil, false)
	for _, h := range []string{"V193-H1", "V193-H2"} {
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: ded, PositionNodeID: node(h, 0), PayloadCode: "", Kind: "home"}), "")
	}
	// An archived pair whose group was left behind.
	group("V193 GONE · stage 2")
	goneTwo := loader("V193 GONE · stage 2", "produce", "shared_window", "", nil, true)
	loader("V193 GONE · stage 1", "consume", "shared_window", "", &goneTwo, true)

	parents := func() []string {
		return rowsOf(t, db.DB, `SELECT name || '|' || coalesce(parent_id::text, '-') FROM nodes WHERE name LIKE 'V193%' ORDER BY name`)
	}
	before := parents()
	recorded := func() []string {
		return rowsOf(t, db.DB, `SELECT l.name || '|' || coalesce(g.name, '-') FROM bin_loaders l
			LEFT JOIN nodes g ON g.id = l.group_node_id WHERE l.name LIKE 'V193%' ORDER BY l.name`)
	}
	want := []string{
		"V193 DED|-",
		"V193 GONE · stage 1|-", "V193 GONE · stage 2|-",
		"V193 PAIR · stage 1|V193 PAIR · stage 1", "V193 PAIR · stage 2|V193 PAIR · stage 2",
		"V193 PULL · stage 1|V193 PULL · stage 1", "V193 PULL · stage 2|-",
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if !there() {
			t.Fatalf("boot %d: bin_loaders.group_node_id is missing after up", boot)
		}
		if got := recorded(); !reflect.DeepEqual(got, want) {
			t.Errorf("boot %d: the groups up recorded = %v,\n want %v", boot, got, want)
		}
		if got := parents(); !reflect.DeepEqual(got, before) {
			t.Errorf("boot %d: up moved a node: parents %v, were %v", boot, got, before)
		}
		if boot == 1 {
			if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 193`); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO bin_loaders (name, role, layout, replenishment, group_node_id)
		VALUES ('V193 SECOND', 'produce', 'shared_window', 'operator', $1)`, g1); err == nil {
		t.Error("a second loader recorded the pair's stage-1 group: one group is one loader's")
	}
	if _, err := db.Exec(`DELETE FROM nodes WHERE id = $1`, wait); err != nil {
		t.Fatal(err) // a plant group nobody's row names deletes as before
	}

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 193), "down through 193 again")
	if there() {
		t.Fatal("bin_loaders.group_node_id is there after the second down")
	}
	if got := rowsOf(t, db.DB, `SELECT g.name || '|' || count(c.id) FROM nodes g JOIN nodes c ON c.parent_id = g.id
		WHERE g.name IN ('V193 PAIR · stage 1', 'V193 PAIR · stage 2') AND g.is_synthetic GROUP BY g.name ORDER BY g.name`); !reflect.DeepEqual(got,
		[]string{"V193 PAIR · stage 1|1", "V193 PAIR · stage 2|2"}) {
		t.Errorf("the release before's read by name after down = %v, want both of the pair's groups with their windows", got)
	}
}

// TestV199_UpPlacesEveryCartAtAClaimedNodeOnce: v199 makes the placements and
// the stations' log tables. Up writes one upgrade placement, a fresh stamp
// each, per cart standing at a node a station claims (its own node, its paired
// node, a position it publishes), naming the node's one station at era 0 and
// applied row 0, or none where two stations claim it; a cart at a node no
// station claims and a retired cart get none. Every station a process names
// gets its applied row. A second boot writes nothing; down drops the three
// tables, and up again writes the upgrade placements again, with new stamps.
func TestV199_UpPlacesEveryCartAtAClaimedNodeOnce(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	tables := []string{"station_log", "station_log_applied", "bin_placements"}
	there := func() (n int) {
		for _, tb := range tables {
			if schema.TableExists(db, tb) {
				n++
			}
		}
		return n
	}
	if there() != len(tables) {
		t.Fatalf("v199's tables are missing at this build")
	}
	node := func(name string) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
		return n
	}
	own, back, pos, shared, nobody := node("V199-OWN"), node("V199-BACK"), node("V199-POS"), node("V199-SHARED"),
		node("V199-NOBODY")
	claim := func(process, station string, positions []string, claims ...plantclaims.ClaimRow) {
		for i := range claims {
			claims[i].ProcessID, claims[i].StyleID = process, process+"-RUN"
			claims[i].Role, claims[i].SwapMode, claims[i].PayloadCode = protocol.ClaimRoleConsume, protocol.SwapModeSequential, "PART-V199"
		}
		_, err := db.ReplacePlantClaimsFromStation(process, station,
			[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}}, claims, positions, 0)
		testutil.MustNoErr(t, err, "claims of "+station)
	}
	claim("V199-PA", "edge-v199-a.line", nil, plantclaims.ClaimRow{CoreNodeName: own.Name, PairedCoreNode: back.Name},
		plantclaims.ClaimRow{CoreNodeName: shared.Name})
	// V199-SHARED is a double claim made before Core refused a second
	// station's claim: v199 places its cart at no station.
	testdb.MirrorBeforeOneStation(t, db, "edge-v199-a.line", func() {
		claim("V199-PB", "edge-v199-b.line", []string{pos.Name}, plantclaims.ClaimRow{CoreNodeName: shared.Name})
	})
	retired := testdb.CreateBinAtNode(t, db, "PART-V199", own.ID, "V199-RETIRED")
	_, err := db.RetireBin(retired.ID, nil)
	testutil.MustNoErr(t, err, "retire a cart")

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 199), "down through 199")
	if n := there(); n != 0 {
		t.Fatalf("%d of v199's tables are there after down", n)
	}
	for _, n := range []*nodes.Node{own, back, pos, shared, nobody} {
		testdb.CreateBinAtNode(t, db, "PART-V199", n.ID, "V199-CART-"+strings.TrimPrefix(n.Name, "V199-"))
	}
	placed := func() []string {
		return rowsOf(t, db.DB, `SELECT b.label || '|' || n.name || '|' || p.source || '|' || COALESCE(p.to_station_uid, '-') ||
			'|' || COALESCE(p.to_era::text, '-') || '|' || COALESCE(p.to_applied::text, '-') || '|' || COALESCE(p.from_node_id::text, '-')
			FROM bin_placements p JOIN bins b ON b.id = p.bin_id JOIN nodes n ON n.id = p.to_node_id
			WHERE b.label LIKE 'V199-%' ORDER BY b.label`)
	}
	stamps := func() []string {
		return rowsOf(t, db.DB, `SELECT p.seq::text FROM bin_placements p JOIN bins b ON b.id = p.bin_id
			WHERE b.label LIKE 'V199-%' ORDER BY p.seq`)
	}
	want := []string{
		"V199-CART-BACK|V199-BACK|upgrade|edge-v199-a.line|0|0|-",
		"V199-CART-OWN|V199-OWN|upgrade|edge-v199-a.line|0|0|-",
		"V199-CART-POS|V199-POS|upgrade|edge-v199-b.line|0|0|-",
		"V199-CART-SHARED|V199-SHARED|upgrade|-|-|-|-",
	}
	var first []string
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if n := there(); n != len(tables) {
			t.Fatalf("boot %d: %d of v199's three tables after up", boot, n)
		}
		if got := placed(); !reflect.DeepEqual(got, want) {
			t.Errorf("boot %d: the upgrade placements = %v, want %v", boot, got, want)
		}
		if boot == 1 {
			first = stamps()
		} else if got := stamps(); !reflect.DeepEqual(got, first) {
			t.Errorf("boot 2: the upgrade stamps = %v, want boot 1's %v: up wrote twice", got, first)
		}
	}
	if got, want := rowsOf(t, db.DB, `SELECT station_uid || '|' || era || '|' || applied_id FROM station_log_applied
		WHERE station_uid LIKE 'edge-v199-%' ORDER BY 1`), []string{"edge-v199-a.line|0|0", "edge-v199-b.line|0|0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the stations' applied rows = %v, want %v", got, want)
	}

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 199), "down again")
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up again")
	up.Close()
	if got := placed(); !reflect.DeepEqual(got, want) {
		t.Errorf("up again: the upgrade placements = %v, want %v", got, want)
	}
	num := func(s string) (n int64) {
		_, err := fmt.Sscan(s, &n)
		testutil.MustNoErr(t, err, "a stamp")
		return n
	}
	if again := stamps(); len(again) != len(first) || num(again[0]) <= num(first[len(first)-1]) {
		t.Errorf("up again: stamps %v, want new ones after %v: the stamps down dropped stay drawn", again, first)
	}
}

// TestV200_UpAndDown: v200's two tables and edge_registry's five log columns
// are there at this build; down drops them all and leaves v199's tables; up
// brings them back, twice without error.
func TestV200_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() []string {
		var got []string
		for _, tb := range []string{"station_log_exceptions", "station_log_eras"} {
			if schema.TableExists(db, tb) {
				got = append(got, tb)
			}
		}
		for _, c := range []string{"log_era", "log_head", "log_core_era", "log_applied", "log_stood_acks"} {
			if schema.ColumnExists(db, "edge_registry", c) {
				got = append(got, "edge_registry."+c)
			}
		}
		return got
	}
	all := []string{"station_log_exceptions", "station_log_eras", "edge_registry.log_era", "edge_registry.log_head",
		"edge_registry.log_core_era", "edge_registry.log_applied", "edge_registry.log_stood_acks"}
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v200 holds %v, want %v", got, all)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 200), "down through 200")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v200 left %v", got)
	}
	if !schema.TableExists(db, "station_log") {
		t.Errorf("down through 200 took v199's station_log")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v200 holds %v, want %v", boot, got, all)
		}
	}
}

// TestV201_UpAndDown: at this build station_log_eras holds an open era
// (closed_before NULL) beside a closed one, each with its applied row, and
// edge_registry has placed_seq_high. Down through 201 deletes the open era,
// keeps the closed one and makes closed_before required again, and takes both
// columns out; up, twice, puts them back, the closed era's applied row read
// from Core's copy (its highest row, stored or set aside).
func TestV201_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	cols := func() []string {
		var got []string
		for _, c := range [][2]string{{"station_log_eras", "applied_id"}, {"edge_registry", "placed_seq_high"}} {
			if schema.ColumnExists(db, c[0], c[1]) {
				got = append(got, c[0]+"."+c[1])
			}
		}
		return got
	}
	all := []string{"station_log_eras.applied_id", "edge_registry.placed_seq_high"}
	if got := cols(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v201 holds %v, want %v", got, all)
	}
	for _, q := range []string{
		`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ('stn-v201', 1, 5, 7), ('stn-v201', 2, NULL, 3)`,
		`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ('stn-v201', 1, 6, 'reading', '{}')`,
		`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason) VALUES ('stn-v201', 1, 7, '', '\x00', 'bad')`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 201), "down through 201")
	if got := cols(); len(got) != 0 {
		t.Errorf("after down v201 left %v", got)
	}
	if got := rowsOf(t, db.DB, `SELECT era || '|' || closed_before FROM station_log_eras WHERE station_uid = 'stn-v201'`); !reflect.DeepEqual(got, []string{"1|5"}) {
		t.Errorf("after down the eras are %q, want the closed era 1|5 alone", got)
	}
	if _, err := db.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before) VALUES ('stn-v201', 3, NULL)`); err == nil {
		t.Errorf("after down an era with no close was taken: v200 requires closed_before")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := cols(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v201 holds %v, want %v", boot, got, all)
		}
	}
	if got := rowsOf(t, db.DB, `SELECT era || '|' || closed_before || '|' || applied_id FROM station_log_eras WHERE station_uid = 'stn-v201'`); !reflect.DeepEqual(got, []string{"1|5|7"}) {
		t.Errorf("after up the eras are %q, want era 1 closed before 5 at its highest row, 7", got)
	}
}

// TestV202_CopiesTheLastNinetyDaysOnceAndDownRemovesThem: v202 copies the
// ticks and applied bin deltas of the last 90 days into the copy's history
// eras, keyed by snapshot id and ledger id, a reading's at in the Edge's
// layout; a row past 90 days, a ledger row of another op or with no station
// stay out, at 1, 5, 10, 25 and 50% of the window either side. Every tick
// the release before kept is copied: a reused snapshot id's latest at the id,
// each earlier one at its tick's id negated (a run of ids an Edge restored
// from an older backup used again). A second up, past v211's drop of
// cell_part_events, writes nothing; down removes the history eras and their
// indexes and leaves a live era; a second down is a no-op.
func TestV202_CopiesTheLastNinetyDaysOnceAndDownRemovesThem(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 202), "down through 202")
	now := time.Now().UTC().Truncate(time.Microsecond)
	for k := 0; k <= 5; k++ {
		m := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -k, 0)
		_, err := db.Exec(fmt.Sprintf(`CREATE TABLE cell_part_events_%s PARTITION OF cell_part_events
			FOR VALUES FROM ('%s') TO ('%s')`, m.Format("2006_01"), m.Format("2006-01-02"), m.AddDate(0, 1, 0).Format("2006-01-02")))
		testutil.MustNoErr(t, err, "a month's partition, as the release before v211 made it")
	}
	// tickAt is the tick time each reading's applied_at must carry, by
	// (station, id): a snapshot's latest, and an earlier tick's at its id
	// negated (earlier).
	tickAt := map[string]time.Time{}
	tick := func(station string, snap int64, at time.Time, value int64, anomaly string) int64 {
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO cell_part_events (station_uid, recorded_at, edge_snapshot_id,
			count_value, delta, anomaly, process_id, style_id) VALUES ($1, $2, $3, $4, 1, $5, 4, 6) RETURNING id`,
			station, at, snap, value, anomaly).Scan(&id), "seed a tick")
		if k := fmt.Sprintf("%s|%d", station, snap); at.After(tickAt[k]) {
			tickAt[k] = at
		}
		return id
	}
	var ledgerID int64
	delta := func(station, op, reason, meta string, node any, at time.Time) int64 {
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_uop_ledger (bin_id, before_uop, after_uop, op, payload_code,
			station_uid, metadata, node_id, reason, applied_at) VALUES (11, 10, 9, $1, 'P-1', $2, $3, $4, $5, $6)
			RETURNING id`, op, station, meta, node, reason, at).Scan(&ledgerID), "seed a ledger row")
		return ledgerID
	}
	stamp := func(at time.Time) string { return at.Format(protocol.LogTimeLayout) }
	reading := func(station string, snap int64, at time.Time, value int64, anomaly string) string {
		a := ""
		if anomaly != "" {
			a = fmt.Sprintf(`"anomaly": %q, `, anomaly)
		}
		return fmt.Sprintf(`%s|-1|%d|reading|{%s"at": %q, "delta": 1, "style": 6, "value": %d, "process": 4}`,
			station, snap, a, stamp(at), value)
	}
	draw := func(station string, id int64, reason, extra string) string {
		return fmt.Sprintf(`%s|-2|%d|draw|{%s"part": "P-1", "after": 9, "before": 10, "reason": %q, "verdict": "stands", "before_log": true}`,
			station, id, extra, reason)
	}
	_, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ('v202.a', 1, 1, 'reading', '{}')`)
	testutil.MustNoErr(t, err, "a live era row")

	var want []string
	tick("v202.a", 1, now.Add(-time.Hour), 41, "")
	want = append(want, reading("v202.a", 1, now.Add(-time.Hour), 41, ""))
	tick("v202.a", 2, now.Add(-2*time.Hour), 3, "reset")
	want = append(want, reading("v202.a", 2, now.Add(-2*time.Hour), 3, "reset"))
	tick("v202.b", 1, now.Add(-time.Hour), 7, "")
	want = append(want, reading("v202.b", 1, now.Add(-time.Hour), 7, ""))
	// earlier ticks a reading a later tick of its snapshot id follows: it is
	// wanted at its tick's id negated.
	earlier := func(station string, snap int64, at time.Time, value int64) {
		id := tick(station, snap, at, value, "")
		tickAt[fmt.Sprintf("%s|%d", station, -id)] = at
		want = append(want, reading(station, -id, at, value, ""))
	}
	earlier("v202.a", 7, now.AddDate(0, 0, -10), 1)
	tick("v202.a", 7, now.AddDate(0, 0, -5), 2, "")
	want = append(want, reading("v202.a", 7, now.AddDate(0, 0, -5), 2, ""))
	// Hopkinsville: four ids ticked, the Edge restored from an older backup,
	// the same ids ticked again; a fifth id's first tick is past 90 days.
	for k := int64(0); k < 4; k++ {
		earlier("v202.h", 628264+k, now.AddDate(0, 0, -3).Add(time.Duration(k)*time.Minute), 900+k)
	}
	tick("v202.h", 628268, now.AddDate(0, 0, -100), 904, "")
	for k := int64(0); k < 5; k++ {
		at := now.AddDate(0, 0, -1).Add(time.Duration(k) * time.Minute)
		tick("v202.h", 628264+k, at, 40+k, "")
		want = append(want, reading("v202.h", 628264+k, at, 40+k, ""))
	}
	id := delta("v202.a", "bin_uop_delta", "consume_tick", `{"reason": "consume_tick", "healed": 0}`, 5, now.Add(-time.Hour))
	want = append(want, draw("v202.a", id, "consume_tick", `"cart": 11, "node_id": 5, `))
	id = delta("v202.a", "bin_uop_delta", "", `{"reason": "produce_tick", "healed": 2}`, nil, now.Add(-2*time.Hour))
	want = append(want, draw("v202.a", id, "produce_tick", `"cart": 11, "healed": 2, `))
	delta("v202.a", "manifest_set", "", `{}`, nil, now.Add(-time.Hour))
	delta("", "bin_uop_delta", "consume_tick", `{"reason": "consume_tick"}`, nil, now.Add(-time.Hour))
	window := 90 * 24 * time.Hour
	for i, pct := range []int{1, 5, 10, 25, 50} {
		in := now.Add(-window * time.Duration(100-pct) / 100)
		out := now.Add(-window * time.Duration(100+pct) / 100)
		tick("v202.a", int64(100+i), in, 1, "")
		want = append(want, reading("v202.a", int64(100+i), in, 1, ""))
		tick("v202.a", int64(200+i), out, 1, "")
		id = delta("v202.a", "bin_uop_delta", "consume_tick", `{"reason": "consume_tick"}`, nil, in)
		want = append(want, draw("v202.a", id, "consume_tick", `"cart": 11, `))
		delta("v202.a", "bin_uop_delta", "consume_tick", `{"reason": "consume_tick"}`, nil, out)
	}

	history := func() []string {
		return rowsOf(t, db.DB, `SELECT station_uid || '|' || era || '|' || id || '|' || kind || '|' || body::text
			FROM station_log WHERE era < 0 ORDER BY station_uid, era DESC, id`)
	}
	norm := func(rows []string) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			k := strings.LastIndex(r, "|")
			var body string
			testutil.MustNoErr(t, db.QueryRow(`SELECT $1::jsonb::text`, r[k+1:]).Scan(&body), "normalize "+r)
			out[i] = r[:k+1] + body
		}
		sort.Strings(out)
		return out
	}
	sorted := func(rows []string) []string { sort.Strings(rows); return rows }
	indexes := func() (got []string) {
		for _, ix := range []string{"idx_station_log_reading_at", "idx_station_log_draw_cart", "idx_station_log_start"} {
			if schema.IndexExists(db, ix) {
				got = append(got, ix)
			}
		}
		return got
	}
	if got := history(); len(got) != 0 || len(indexes()) != 0 {
		t.Fatalf("at v201 the copy holds history %v and indexes %v, want none", got, indexes())
	}
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up through 202")
	want = norm(want)
	first := sorted(history())
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("up wrote\n  %s\nwant\n  %s", strings.Join(first, "\n  "), strings.Join(want, "\n  "))
	}
	if got := indexes(); len(got) != 3 {
		t.Errorf("up made indexes %v, want all three", got)
	}
	readAt := map[string]time.Time{}
	rows, err := db.Query(`SELECT station_uid || '|' || id, applied_at FROM station_log WHERE era = -1`)
	testutil.MustNoErr(t, err, "readings' applied_at")
	for rows.Next() {
		var k string
		var at time.Time
		testutil.MustNoErr(t, rows.Scan(&k, &at), "a reading's applied_at")
		readAt[k] = at.UTC()
	}
	testutil.MustNoErr(t, rows.Close(), "")
	for k, at := range tickAt {
		if at.Before(now.AddDate(0, 0, -90)) {
			continue
		}
		if got, ok := readAt[k]; !ok || !got.Equal(at) {
			t.Errorf("reading %s carries applied_at %v (held %v), want its tick's time %v", k, got, ok, at)
		}
	}
	testutil.MustNoErr(t, store.RunMigrationStepForTest(up, 202, false), "up again")
	if got := sorted(history()); !reflect.DeepEqual(got, first) {
		t.Errorf("a second up changed the history to\n  %s", strings.Join(got, "\n  "))
	}
	up.Close()
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 202), "down through 202")
	if got := history(); len(got) != 0 || len(indexes()) != 0 {
		t.Errorf("down left history %v and indexes %v", got, indexes())
	}
	if got := rowsOf(t, db.DB, `SELECT station_uid || '|' || era || '|' || id FROM station_log`); !reflect.DeepEqual(got, []string{"v202.a|1|1"}) {
		t.Errorf("down left the copy %v, want the live era row v202.a|1|1 only", got)
	}
	testutil.MustNoErr(t, store.RunMigrationStepForTest(db, 202, true), "down again")
}

// TestV203_UpAndDown: v203's three tables and station_log_applied.acks are
// there at this build; down drops them all and leaves v200's tables; up brings
// them back, twice without error.
func TestV203_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() []string {
		var got []string
		for _, tb := range []string{"station_log_verdicts", "bin_declarations", "station_log_corrections"} {
			if schema.TableExists(db, tb) {
				got = append(got, tb)
			}
		}
		if schema.ColumnExists(db, "station_log_applied", "acks") {
			got = append(got, "station_log_applied.acks")
		}
		return got
	}
	all := []string{"station_log_verdicts", "bin_declarations", "station_log_corrections", "station_log_applied.acks"}
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v203 holds %v, want %v", got, all)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 203), "down through 203")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v203 left %v", got)
	}
	if !schema.TableExists(db, "station_log_eras") {
		t.Errorf("down through 203 took v200's station_log_eras")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v203 holds %v, want %v", boot, got, all)
		}
	}
}

// TestV204_UpAndDown: v204 adds plant_claims_reports.refused_nodes, empty on
// the rows already there, and bin_placements' several-stations marks, true on
// v199's upgrade rows with no station (only a node some station claims has
// one) and false on every other row; a mark beside a station is refused. Down
// drops the three and keeps the rows; up again brings them back, at two boots.
func TestV204_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	_, err := db.Exec(`INSERT INTO plant_claims_reports (station_uid, process_id, digest, received_at)
		VALUES ('edge.v204', 'V204-P', 'd1', now())`)
	testutil.MustNoErr(t, err, "a report row")
	refused := func() string {
		var got string
		testutil.MustNoErr(t, db.QueryRow(`SELECT refused_nodes::text FROM plant_claims_reports
			WHERE station_uid = 'edge.v204'`).Scan(&got), "the row's refused nodes")
		return got
	}
	if got := refused(); got != "{}" {
		t.Fatalf("at this build a report row is refused at %s, want none ({})", got)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 204), "down through 204")
	for _, c := range [][2]string{{"plant_claims_reports", "refused_nodes"},
		{"bin_placements", "from_claimed_by_several"}, {"bin_placements", "to_claimed_by_several"}} {
		if schema.ColumnExists(db, c[0], c[1]) {
			t.Errorf("after down v204 left %s.%s", c[0], c[1])
		}
	}
	// Placements as v199 and v200 wrote them: an upgrade row at a node one
	// station claims, one at a node several claim, and a hand move onto a
	// node none claims.
	_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied) VALUES
		(9202001, 9202001, 'upgrade', 9202001, 'edge.v204', 0, 0),
		(9202002, 9202002, 'upgrade', 9202002, NULL, NULL, NULL),
		(9202003, 9202003, 'hand_move', 9202003, NULL, NULL, NULL)`)
	testutil.MustNoErr(t, err, "the placements before v204")
	several := func() []string {
		return rowsOf(t, db.DB, `SELECT seq::text || ' ' || from_claimed_by_several || ' ' || to_claimed_by_several
			FROM bin_placements WHERE seq BETWEEN 9202001 AND 9202003 ORDER BY seq`)
	}
	var digest string
	testutil.MustNoErr(t, db.QueryRow(`SELECT digest FROM plant_claims_reports WHERE station_uid = 'edge.v204'`).Scan(&digest),
		"the report row after down")
	if digest != "d1" {
		t.Errorf("after down the report row's digest is %q, want d1", digest)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := refused(); got != "{}" {
			t.Errorf("boot %d: after up the report row is refused at %s, want none ({})", boot, got)
		}
		if got, want := several(), []string{"9202001 false false", "9202002 false true", "9202003 false false"}; !reflect.DeepEqual(got, want) {
			t.Errorf("boot %d: the placements' several marks (seq from to) = %q, want %q", boot, got, want)
		}
	}
	for _, q := range []string{
		`UPDATE bin_placements SET to_claimed_by_several = true WHERE seq = 9202001`,
		`UPDATE bin_placements SET from_claimed_by_several = true, from_station_uid = 'edge.v204' WHERE seq = 9202003`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("%s: a side marked several beside its station was taken, want the check to refuse it", q)
		}
	}
}

// TestV205_UpCollapsesEachDisagreementToOneRow: seat corrections as v203
// wrote them, one per flagged draw (seat 11 held cart A, or B at row 7, where
// Core holds none), with a draw standing at seat 11 at row 4 and a person's
// count there at row 9; a lifecycle count at row 12 and a draw standing at
// seat 12 at row 14 settle nothing at seat 11. Up keeps one row per
// disagreement, its last draw's: rows 3, 6, 7 (B), 8 (A again) and 15 (10 to
// 15); seat 12's rows 16-17 keep 17; the count corrections stay as they are.
// Down drops the two columns; up again at two boots.
func TestV205_UpCollapsesEachDisagreementToOneRow(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 205), "down through 205")
	for _, c := range [][2]string{{"station_log_corrections", "seat_cart"}, {"station_log_corrections", "sent_at"}} {
		if schema.ColumnExists(db, c[0], c[1]) {
			t.Errorf("after down v205 left %s.%s", c[0], c[1])
		}
	}
	const station = "edge-v205.line"
	seatRow := func(seat, id, held int64) string {
		return fmt.Sprintf(`('%s', %d, 'SYN-V205', 'seat', 0, NULL, 1, %d, 'row %d: the seat held cart %d where Core holds 0', 'held')`,
			station, seat, id, id, held)
	}
	vals := []string{}
	for _, r := range [][3]int64{{11, 1, 901}, {11, 2, 901}, {11, 3, 901}, {11, 5, 901}, {11, 6, 901}, {11, 7, 902},
		{11, 8, 901}, {11, 10, 901}, {11, 11, 901}, {11, 13, 901}, {11, 15, 901}, {12, 16, 901}, {12, 17, 901}} {
		vals = append(vals, seatRow(r[0], r[1], r[2]))
	}
	vals = append(vals,
		`('`+station+`', NULL, 'SYN-V205', 'count', 903, 29, 1, 3, 'a row re-placed from the Edge''s cart', 'held')`,
		`('`+station+`', NULL, 'SYN-V205', 'count', 903, 28, 1, 6, 'a row re-placed from the Edge''s cart', 'held')`)
	for _, q := range []string{
		`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, count, as_of_era, as_of, cause, state)
			VALUES ` + strings.Join(vals, ", "),
		`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict) VALUES
			('` + station + `', 1, 4, 'draw', 11, 'SYN-V205', 3, 'stands'),
			('` + station + `', 1, 14, 'draw', 12, 'SYN-V205', 3, 'stands')`,
		`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES
			('` + station + `', 1, 9, 'count', '{"seat":11,"cart":901,"count":7,"reason":"fenced","by":"SYN-PERSON"}'),
			('` + station + `', 1, 12, 'count', '{"seat":11,"cart":901,"count":7,"reason":"core","by":"core"}')`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	want := []string{"count 0>903 @3 -", "count 0>903 @6 -", "seat 11 901>0 @3 -", "seat 11 901>0 @6 -",
		"seat 11 902>0 @7 -", "seat 11 901>0 @8 -", "seat 11 901>0 @15 -", "seat 12 901>0 @17 -"}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		got := rowsOf(t, db.DB, `SELECT kind || COALESCE(' ' || seat, '') || ' ' || seat_cart || '>' || cart || ' @' || as_of
			|| ' ' || COALESCE(sent_at::text, '-') FROM station_log_corrections WHERE station_uid = '`+station+`'
			ORDER BY kind, seat NULLS FIRST, as_of`)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("boot %d: after up the corrections are %q, want %q: one per disagreement, its last draw's", boot, got, want)
		}
	}
}

// TestV206_UpAndDown: v206's four indexes and the corrections' key over the
// unsent rows are there at this build, and the ledger's old prefix index
// (bin_id, applied_at DESC) is not: a count correction sent at a row and its
// successor at that row are both kept, a second unsent one there is refused.
// Down drops the indexes, puts back the prefix index as it was, leaves the
// tables' other indexes, and puts back v203's key, keeping the newest of the
// two that share it (count 7); up brings it all back, twice without error.
func TestV206_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	names := []string{"idx_station_log_verdicts_node", "idx_bin_uop_ledger_bin_time_id",
		"idx_station_log_verdicts_cart_time", "idx_station_log_core_link"}
	there := func() []string {
		got := []string{}
		for _, n := range names {
			if schema.IndexExists(db, n) {
				got = append(got, n)
			}
		}
		return got
	}
	const (
		v203Key = "UNIQUE (station_uid, kind, node, cart, as_of_era, as_of)"
		v206Key = "CREATE UNIQUE INDEX station_log_corrections_unsent_once ON public.station_log_corrections" +
			" USING btree (station_uid, kind, node, cart, as_of_era, as_of) WHERE (sent_at IS NULL)"
	)
	indexDef := func(name string) string {
		return strings.Join(rowsOf(t, db.DB, `SELECT indexdef FROM pg_indexes
			WHERE schemaname = 'public' AND indexname = '`+name+`'`), "")
	}
	keys := func() string {
		return schema.ConstraintDef(db, "station_log_corrections", "station_log_corrections_once") + "|" +
			indexDef("station_log_corrections_unsent_once")
	}
	const prefix = "CREATE INDEX idx_bin_uop_ledger_bin_time ON public.bin_uop_ledger USING btree (bin_id, applied_at DESC)"
	if got := there(); !reflect.DeepEqual(got, names) {
		t.Fatalf("at this build v206 holds %v, want %v", got, names)
	}
	if got := indexDef("idx_bin_uop_ledger_bin_time"); got != "" {
		t.Errorf("at this build the ledger holds the prefix index %q, want it dropped", got)
	}
	if got := keys(); got != "|"+v206Key {
		t.Fatalf("at this build the corrections' keys (v203's|v206's) are %q, want %q", got, "|"+v206Key)
	}
	const correction = `INSERT INTO station_log_corrections (station_uid, node, kind, cart, count, as_of_era, as_of,
		cause, state, sent_at) VALUES ('edge-v206.line', 'SYN-V206', 'count', 9204, $1, 1, 7, 'a count made at Core',
		'held', $2::timestamptz)`
	_, err := db.Exec(correction, 5, time.Now())
	testutil.MustNoErr(t, err, "a count correction sent")
	_, err = db.Exec(correction, 7, nil)
	testutil.MustNoErr(t, err, "its successor at its row, unsent")
	if _, err := db.Exec(correction, 8, nil); err == nil {
		t.Errorf("a second unsent correction at the row was kept, want the key to refuse it")
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 206), "down through 206")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v206 left %v", got)
	}
	if !schema.IndexExists(db, "idx_station_log_verdicts_cart") {
		t.Errorf("down through 206 took idx_station_log_verdicts_cart, which v206 did not add")
	}
	if got := indexDef("idx_bin_uop_ledger_bin_time"); got != prefix {
		t.Errorf("after down the ledger's prefix index is %q, want %q", got, prefix)
	}
	if got := keys(); got != v203Key+"|" {
		t.Errorf("after down the corrections' keys (v203's|v206's) are %q, want %q", got, v203Key+"|")
	}
	if got := rowsOf(t, db.DB, `SELECT count::text FROM station_log_corrections WHERE station_uid = 'edge-v206.line'`); !reflect.DeepEqual(got, []string{"7"}) {
		t.Errorf("after down the corrections at the row hold counts %q, want the newest alone [7]", got)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, names) {
			t.Errorf("boot %d: after up v206 holds %v, want %v", boot, got, names)
		}
		if got := keys(); got != "|"+v206Key {
			t.Errorf("boot %d: after up the corrections' keys (v203's|v206's) are %q, want %q", boot, got, "|"+v206Key)
		}
		if got := indexDef("idx_bin_uop_ledger_bin_time"); got != "" {
			t.Errorf("boot %d: after up the ledger holds the prefix index %q, want it dropped", boot, got)
		}
	}
}

// TestV207_UpAndDown: v207's column (station_log_verdicts.core_count) and
// index (idx_station_log_cutover) are there at this build, with
// bin_declarations' comment naming the cutover's op; down drops both, puts
// back v203's comment and leaves the verdicts' other columns; up brings them
// back, twice without error.
func TestV207_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() []string {
		got := []string{}
		if schema.ColumnExists(db, "station_log_verdicts", "core_count") {
			got = append(got, "core_count")
		}
		if schema.IndexExists(db, "idx_station_log_cutover") {
			got = append(got, "idx_station_log_cutover")
		}
		var comment string
		testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(obj_description('bin_declarations'::regclass, 'pg_class'), '')`).
			Scan(&comment), "bin_declarations' comment")
		if strings.Contains(comment, "cutover") {
			got = append(got, "comment")
		}
		return got
	}
	all := []string{"core_count", "idx_station_log_cutover", "comment"}
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v207 holds %v, want %v", got, all)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 207), "down through 207")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v207 left %v", got)
	}
	if !schema.ColumnExists(db, "station_log_verdicts", "parts") {
		t.Errorf("down through 207 took station_log_verdicts.parts, which v207 did not add")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v207 holds %v, want %v", boot, got, all)
		}
	}
}

// TestV208_UpAndDown: below v212 (which drops the column) bins.lifted_at's
// comment says an arrival leaves it and the next bump that is not a lift's
// clears it; down puts back v185's text (comments.sql), which said the arrival
// clears it; up brings the correction back, twice without error, and v212
// takes the column again.
func TestV208_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 212), "down through 212: the column back")
	comment := func() string {
		var c string
		testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(col_description('public.bins'::regclass,
			(SELECT attnum FROM pg_attribute WHERE attrelid = 'public.bins'::regclass AND attname = 'lifted_at')), '')`).
			Scan(&c), "bins.lifted_at's comment")
		return c
	}
	const corrected, v185 = "An arrival leaves it", "cleared at the arrival"
	if got := comment(); !strings.Contains(got, corrected) || strings.Contains(got, v185) {
		t.Fatalf("at this build bins.lifted_at's comment is %q, want v208's (%q)", got, corrected)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 208), "down through 208")
	if got := comment(); !strings.Contains(got, v185) {
		t.Errorf("after down v208 bins.lifted_at's comment is %q, want v185's (%q)", got, v185)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if schema.ColumnExists(db, "bins", "lifted_at") {
			t.Errorf("boot %d: after up bins.lifted_at is there; v212 drops it", boot)
		}
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 212), "down through 212 again")
	if got := comment(); !strings.Contains(got, corrected) {
		t.Errorf("after up and down v212 bins.lifted_at's comment is %q, want v208's (%q)", got, corrected)
	}
}

// TestV209_UpAndDown: v209 adds orders.remaining_uop_log_era and
// remaining_uop_log_id; down takes both and leaves remaining_uop, and up puts
// them back on each of two boots.
func TestV209_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	all := []string{"remaining_uop_log_era", "remaining_uop_log_id"}
	there := func() []string {
		got := []string{}
		for _, c := range all {
			if schema.ColumnExists(db, "orders", c) {
				got = append(got, c)
			}
		}
		return got
	}
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v209 holds %v, want %v", got, all)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 209), "down through 209")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v209 left %v", got)
	}
	if !schema.ColumnExists(db, "orders", "remaining_uop") {
		t.Errorf("down through 209 took orders.remaining_uop, which v209 did not add")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v209 holds %v, want %v", boot, got, all)
		}
	}
}

// TestV210_UpAndDown: at this build station_log_eras carries next_era and
// declared_through, station_log_first_since_close is there, and the two
// tables' comments name v210 (closed rows count; m6_row 9); down drops the
// columns and the table and puts back v201's and v203's comments, leaving
// the eras' other columns; up brings them back, twice without error.
func TestV210_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	comment := func(table string) string {
		var c string
		testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(obj_description($1::regclass, 'pg_class'), '')`, table).
			Scan(&c), table+"'s comment")
		return c
	}
	there := func() []string {
		got := []string{}
		for _, col := range []string{"next_era", "declared_through"} {
			if schema.ColumnExists(db, "station_log_eras", col) {
				got = append(got, col)
			}
		}
		if schema.TableExists(db, "station_log_first_since_close") {
			got = append(got, "station_log_first_since_close")
		}
		for _, table := range []string{"station_log_eras", "station_log_verdicts"} {
			if strings.Contains(comment(table), "v210") {
				got = append(got, table+" comment")
			}
		}
		return got
	}
	all := []string{"next_era", "declared_through", "station_log_first_since_close", "station_log_eras comment",
		"station_log_verdicts comment"}
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("at this build v210 holds %v, want %v", got, all)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 210), "down through 210")
	if got := there(); len(got) != 0 {
		t.Errorf("after down v210 left %v", got)
	}
	if !schema.ColumnExists(db, "station_log_eras", "applied_id") {
		t.Errorf("down through 210 took station_log_eras.applied_id, which v210 did not add")
	}
	for table, was := range map[string]string{"station_log_eras": "(v200, v201)", "station_log_verdicts": "m6_row 0 to 8;"} {
		if c := comment(table); !strings.Contains(c, was) {
			t.Errorf("after down %s's comment is %q, want the one before v210 (%q)", table, c, was)
		}
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); !reflect.DeepEqual(got, all) {
			t.Errorf("boot %d: after up v210 holds %v, want %v", boot, got, all)
		}
	}
}

// TestV211_UpAndDown: at this build cell_part_events, bin_uop_delta_daily and
// edge_registry's four tick columns are gone. Down puts them back, empty, as
// the release before v211 writes them: the partitioned table takes a month's
// partition, a tick by its defaults and its unique key on the partition; the
// roll-up its key; tick_rejected reads 0; both tables carry v185's comments.
// Up drops them again with their rows, twice without error.
func TestV211_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	cols := []string{"tick_pending", "tick_oldest_unsent_age_ms", "tick_reported_at", "tick_rejected"}
	there := func() []string {
		got := []string{}
		for _, table := range []string{"cell_part_events", "bin_uop_delta_daily"} {
			if schema.TableExists(db, table) {
				got = append(got, table)
			}
		}
		for _, col := range cols {
			if schema.ColumnExists(db, "edge_registry", col) {
				got = append(got, col)
			}
		}
		return got
	}
	all := append([]string{"cell_part_events", "bin_uop_delta_daily"}, cols...)
	if got := there(); len(got) != 0 {
		t.Fatalf("at this build v211 left %v", got)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 211), "down through 211")
	if got := there(); !reflect.DeepEqual(got, all) {
		t.Fatalf("after down v211 restored %v, want %v", got, all)
	}
	for _, q := range []string{
		`CREATE TABLE cell_part_events_2031_06 PARTITION OF cell_part_events FOR VALUES FROM ('2031-06-01') TO ('2031-07-01')`,
		`INSERT INTO cell_part_events (station_uid, recorded_at, edge_snapshot_id) VALUES ('v211.a', '2031-06-02', 1)`,
		`INSERT INTO bin_uop_delta_daily (day, bin_id, epoch_seq, ticks, consumed, added) VALUES ('2031-06-02', 1, 0, 1, 1, 0)`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	if _, err := db.Exec(`INSERT INTO cell_part_events (station_uid, recorded_at, edge_snapshot_id) VALUES ('v211.a', '2031-06-02', 1)`); err == nil {
		t.Error("a second tick of one snapshot went in: uq_cell_part_events_tick does not reach the partition")
	}
	var id int64
	var rejected, nullable, cpe, daily string
	testutil.MustNoErr(t, db.QueryRow(`SELECT (SELECT id FROM cell_part_events),
		(SELECT column_default || '|' || is_nullable FROM information_schema.columns
		  WHERE table_name = 'edge_registry' AND column_name = 'tick_rejected'),
		(SELECT is_nullable FROM information_schema.columns WHERE table_name = 'edge_registry' AND column_name = 'tick_pending'),
		COALESCE(obj_description('cell_part_events'::regclass, 'pg_class'), ''),
		COALESCE(obj_description('bin_uop_delta_daily'::regclass, 'pg_class'), '')`).
		Scan(&id, &rejected, &nullable, &cpe, &daily), "after down")
	if id != 1 || rejected != "0|NO" || nullable != "YES" {
		t.Errorf("after down: tick id %d, tick_rejected %q, tick_pending nullable %q; want 1, 0|NO, YES", id, rejected, nullable)
	}
	if !strings.Contains(cpe, "(cell_id until v185)") || !strings.Contains(daily, "(v94)") {
		t.Errorf("after down the comments are %q and %q, want v185's", cpe, daily)
	}
	if got, want := schema.ConstraintDef(db, "bin_uop_delta_daily", "bin_uop_delta_daily_pkey"),
		"PRIMARY KEY (day, bin_id, epoch_seq, payload_code, reason, station_uid)"; got != want {
		t.Errorf("bin_uop_delta_daily's key after down = %q, want %q", got, want)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); len(got) != 0 {
			t.Errorf("boot %d: after up v211 left %v", boot, got)
		}
	}
}

// TestV212_UpAndDown: at this build bins has no lifted_at and no
// lifted_from_node_id; down puts both back, NULL on a bin that was there, the
// node key holding (a lifted_from_node_id naming no node is refused) and the
// comments the v211 baseline carried; up takes both away again on each of two
// boots.
func TestV212_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	cols := []string{"lifted_at", "lifted_from_node_id"}
	there := func() []string {
		got := []string{}
		for _, col := range cols {
			if schema.ColumnExists(db, "bins", col) {
				got = append(got, col)
			}
		}
		return got
	}
	if got := there(); len(got) != 0 {
		t.Fatalf("at this build bins still has %v: v212 drops both", got)
	}
	testdb.SetupStandardData(t, db)
	var binID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, label) SELECT id, 'V212-BIN' FROM bin_types LIMIT 1
		RETURNING id`).Scan(&binID), "a bin before down")
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 212), "down through 212")
	if got := there(); !reflect.DeepEqual(got, cols) {
		t.Fatalf("after down v212 restored %v, want %v", got, cols)
	}
	var lifted, from sql.NullString
	var liftedComment, fromComment string
	testutil.MustNoErr(t, db.QueryRow(`SELECT lifted_at::text, lifted_from_node_id::text,
		COALESCE(col_description('public.bins'::regclass, (SELECT attnum FROM pg_attribute
		  WHERE attrelid = 'public.bins'::regclass AND attname = 'lifted_at')), ''),
		COALESCE(col_description('public.bins'::regclass, (SELECT attnum FROM pg_attribute
		  WHERE attrelid = 'public.bins'::regclass AND attname = 'lifted_from_node_id')), '')
		FROM bins WHERE id = $1`, binID).Scan(&lifted, &from, &liftedComment, &fromComment), "after down")
	if lifted.Valid || from.Valid {
		t.Errorf("after down the bin reads lifted_at %v, lifted_from_node_id %v; want both NULL", lifted, from)
	}
	if !strings.Contains(liftedComment, "(v208)") || !strings.Contains(fromComment, "(v175)") {
		t.Errorf("after down the comments are %q and %q, want v208's and v185's", liftedComment, fromComment)
	}
	if _, err := db.Exec(`UPDATE bins SET lifted_from_node_id = -1 WHERE id = $1`, binID); err == nil {
		t.Error("after down a lifted_from_node_id naming no node went in: bins_lifted_from_node_id_fkey is not back")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); len(got) != 0 {
			t.Errorf("boot %d: after up v212 left %v", boot, got)
		}
	}
}

// TestV213_DeclaresEachBinWithNoneOnceAndDownRemovesThem: v213 declares each
// bin with no declaration at its count, op upgrade, anchored as a count made
// at Core: at the applied row of the one station claiming its node (a style's
// claim or a position) whatever its era (OWN, POS; ZERO at era 0, row 0, and
// NOROW, whose station has no applied row, the same), else at none (SHARED,
// two stations; NOBODY; no node; retired). Its stamp is the bin's latest
// placement. A bin already declared gets none. Up again writes nothing. Down
// deletes exactly the upgrade rows, leaving the earlier declaration and a
// later count of a declared bin, and puts back v207's comment; up then
// declares only the bins with none again.
func TestV213_DeclaresEachBinWithNoneOnceAndDownRemovesThem(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 213), "down through v213")
	ids := map[string]int64{}
	for _, name := range []string{"V213-OWN", "V213-POS", "V213-SHARED", "V213-ZERO", "V213-NOBODY", "V213-NOROW"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
		ids[name] = n.ID
	}
	for _, q := range []string{
		`INSERT INTO process_styles (process_id, style_id, is_active, station_uid) VALUES
			('V213-PA', 'S1', true, 'edge-v213-a.line'), ('V213-PB', 'S1', true, 'edge-v213-b.line'),
			('V213-PC', 'S1', true, 'edge-v213-c.line'), ('V213-PD', 'S1', true, 'edge-v213-d.line')`,
		`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code) VALUES
			('V213-PA', 'S1', 'V213-OWN', 'consume', 'single_robot', 'P-V213'),
			('V213-PA', 'S1', 'V213-SHARED', 'consume', 'single_robot', 'P-V213'),
			('V213-PB', 'S1', 'V213-SHARED', 'consume', 'single_robot', 'P-V213'),
			('V213-PC', 'S1', 'V213-ZERO', 'consume', 'single_robot', 'P-V213'),
			('V213-PD', 'S1', 'V213-NOROW', 'consume', 'single_robot', 'P-V213')`,
		`INSERT INTO process_positions (process_id, core_node_name) VALUES ('V213-PA', 'V213-POS')`,
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ('edge-v213-a.line', 1, 7),
			('edge-v213-b.line', 3, 4), ('edge-v213-c.line', 0, 0)
			ON CONFLICT (station_uid) DO UPDATE SET era = EXCLUDED.era, applied_id = EXCLUDED.applied_id`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, "seed the stations' claims")
	}
	testdb.SetupStandardData(t, db)
	bin := func(label, node string, count int, status string) int64 {
		var id int64
		var at any
		if node != "" {
			at = ids[node]
		}
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, status, uop_remaining)
			SELECT id, $1, $2, $3, $4 FROM bin_types ORDER BY id LIMIT 1 RETURNING id`, label, at, status, count).Scan(&id),
			"bin "+label)
		ids[label] = id
		return id
	}
	own := bin("V213-B-OWN", "V213-OWN", 24, "available")
	bin("V213-B-POS", "V213-POS", 11, "available")
	bin("V213-B-SHARED", "V213-SHARED", 13, "available")
	bin("V213-B-ZERO", "V213-ZERO", 5, "staged")
	bin("V213-B-NOBODY", "V213-NOBODY", 8, "available")
	bin("V213-B-NOROW", "V213-NOROW", 6, "available")
	bin("V213-B-NONODE", "", 3, "available")
	bin("V213-B-RETIRED", "", 2, "retired")
	declared := bin("V213-B-DECLARED", "V213-OWN", 40, "available")
	_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES (91301, $1, 'arrival', $2, 'edge-v213-a.line', 1, 6), (91302, $1, 'arrival', $2, 'edge-v213-a.line', 1, 7)`,
		own, ids["V213-OWN"])
	testutil.MustNoErr(t, err, "OWN's placements")
	_, err = db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 40, 'set_for_production', 0)`, declared)
	testutil.MustNoErr(t, err, "the declared bin's count")

	decls := func() []string {
		return rowsOf(t, db.DB, `SELECT b.label || '|' || d.count || '|' || d.op || '|' || COALESCE(d.station_uid, '-') || '|' ||
			COALESCE(d.era::text, '-') || '|' || COALESCE(d.anchor::text, '-') || '|' || d.edge || '|' || d.stamp
			FROM bin_declarations d JOIN bins b ON b.id = d.bin_id WHERE b.label LIKE 'V213-%' ORDER BY b.label, d.id`)
	}
	withIDs := func() []string {
		return rowsOf(t, db.DB, `SELECT d.id || '|' || d.bin_id || '|' || d.op FROM bin_declarations d ORDER BY d.id`)
	}
	before := []string{"V213-B-DECLARED|40|set_for_production|-|-|-|false|0"}
	if got := decls(); !reflect.DeepEqual(got, before) {
		t.Fatalf("at v212 the declarations are %v, want only %v", got, before)
	}
	upgraded := []string{
		"V213-B-DECLARED|40|set_for_production|-|-|-|false|0",
		"V213-B-NOBODY|8|upgrade|-|-|-|false|0",
		"V213-B-NONODE|3|upgrade|-|-|-|false|0",
		"V213-B-NOROW|6|upgrade|edge-v213-d.line|0|0|false|0",
		"V213-B-OWN|24|upgrade|edge-v213-a.line|1|7|false|91302",
		"V213-B-POS|11|upgrade|edge-v213-a.line|1|7|false|0",
		"V213-B-RETIRED|2|upgrade|-|-|-|false|0",
		"V213-B-SHARED|13|upgrade|-|-|-|false|0",
		"V213-B-ZERO|5|upgrade|edge-v213-c.line|0|0|false|0",
	}
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up through v213")
	if got := decls(); !reflect.DeepEqual(got, upgraded) {
		t.Fatalf("up wrote\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(upgraded, "\n  "))
	}
	if c := tableComment(t, db.DB, "bin_declarations"); !strings.Contains(c, "(v203, v207, v213)") || !strings.Contains(c, "upgrade for") {
		t.Errorf("after up bin_declarations' comment is %q, want v213's, naming op upgrade", c)
	}
	first := withIDs()
	testutil.MustNoErr(t, store.RunMigrationStepForTest(up, 213, false), "up again")
	if got := withIDs(); !reflect.DeepEqual(got, first) {
		t.Errorf("a second up changed the declarations to %v from %v", got, first)
	}
	up.Close()

	_, err = db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 20, 'cycle_count', 91302)`, own)
	testutil.MustNoErr(t, err, "a later count of OWN's bin")
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 213), "down v213")
	downed := []string{"V213-B-DECLARED|40|set_for_production|-|-|-|false|0", "V213-B-OWN|20|cycle_count|-|-|-|false|91302"}
	if got := decls(); !reflect.DeepEqual(got, downed) {
		t.Errorf("down left %v, want %v: exactly the upgrade rows deleted", got, downed)
	}
	if c := tableComment(t, db.DB, "bin_declarations"); !strings.Contains(c, "(v203, v207)") || strings.Contains(c, "v213") {
		t.Errorf("after down bin_declarations' comment is %q, want v207's", c)
	}
	again, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up after down")
	again.Close()
	var want []string
	for _, r := range upgraded {
		if strings.HasPrefix(r, "V213-B-OWN|") {
			r = "V213-B-OWN|20|cycle_count|-|-|-|false|91302"
		}
		want = append(want, r)
	}
	if got := decls(); !reflect.DeepEqual(got, want) {
		t.Errorf("up after down wrote\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// v214Seed is the shapes v214 meets, written by hand below v214: a group with
// the ASRS switch off and its algorithm keys, a group with it on and a key, a
// group's children at no depth, 1 and 3, a LANE with a depth of its own and a
// slot at 2, a plain parent's child at 4, and the dead keys.
type v214Seed struct{ id map[string]int64 }

func newV214Seed(t *testing.T, db *sql.DB) *v214Seed {
	t.Helper()
	s := &v214Seed{id: map[string]int64{}}
	node := func(name, typeCode string, synthetic bool, parent string, depth any) {
		t.Helper()
		var parentID any
		if parent != "" {
			parentID = s.id[parent]
		}
		var typeID any
		if typeCode != "" {
			typeID = s.typeID(t, db, typeCode)
		}
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name, is_synthetic, node_type_id, parent_id, depth, enabled)
			VALUES ($1, $2, $3, $4, $5, true) RETURNING id`, "V214-"+name, synthetic, typeID, parentID, depth).Scan(&id), "node "+name)
		s.id[name] = id
	}
	node("OFF", "NGRP", true, "", nil)
	node("ON", "NGRP", true, "", nil)
	node("G", "NGRP", true, "", 2)
	node("NONE", "", false, "G", nil)
	node("ONE", "", false, "G", 1)
	node("THREE", "", false, "G", 3)
	node("LANE", "LANE", true, "G", 2)
	node("SLOT", "", false, "LANE", 2)
	node("PLAIN", "", false, "", nil)
	node("UNDER-PLAIN", "", false, "PLAIN", 4)
	for _, p := range []struct{ node, key, value string }{
		{"OFF", "asrs_enabled", "off"},
		{"OFF", "retrieve_algorithm", "FIFO"},
		{"OFF", "store_algorithm", "LKND"},
		{"ON", "asrs_enabled", "on"},
		{"ON", "retrieve_algorithm", "COST"},
		{"G", "maintenance_station", ""},
		{"G", "strict_sourcing", "off"},
		{"G", "group_wait_points", "V214-PT"},
		{"NONE", "role", "slot"},
		{"LANE", "lane_gate_point", "V214-OWN"},
	} {
		_, err := db.Exec(`INSERT INTO node_properties (node_id, key, value) VALUES ($1, $2, $3)`, s.id[p.node], p.key, p.value)
		testutil.MustNoErr(t, err, "property "+p.key)
	}
	return s
}

func (s *v214Seed) typeID(t *testing.T, db *sql.DB, code string) int64 {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM node_types WHERE code = $1`, code).Scan(&id), "type "+code)
	return id
}

// state is every seeded node's depth and every property row on them, as text.
func (s *v214Seed) state(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return rowsOf(t, db, `SELECT n.name || ' depth=' || COALESCE(n.depth::text, 'none')
		FROM nodes n WHERE n.name LIKE 'V214-%'
		UNION ALL
		SELECT n.name || ' ' || p.key || '=' || p.value
		FROM node_properties p JOIN nodes n ON n.id = p.node_id WHERE n.name LIKE 'V214-%'
		ORDER BY 1`)
}

// TestV214_TheGroupRowsAndDownPutsThemBack: v214 deletes the ASRS switch and
// the algorithm keys of a group it had off, gives a group's physical children
// depth 1, takes a LANE's own depth, and deletes the dead keys; it touches no
// lane slot, no plain parent's child, no group's own depth and no other key.
// Down puts every row back as it was, and up again does the same as the first.
func TestV214_TheGroupRowsAndDownPutsThemBack(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 214), "down through 214")
	s := newV214Seed(t, db.DB)
	before := s.state(t, db.DB)

	after := []string{
		"V214-G depth=2",
		"V214-G group_wait_points=V214-PT",
		"V214-LANE depth=none",
		"V214-NONE depth=1",
		"V214-OFF depth=none",
		"V214-ON depth=none",
		"V214-ON retrieve_algorithm=COST",
		"V214-ONE depth=1",
		"V214-PLAIN depth=none",
		"V214-SLOT depth=2",
		"V214-THREE depth=1",
		"V214-UNDER-PLAIN depth=4",
	}
	for round := 1; round <= 2; round++ {
		up, err := store.Open(cfg)
		testutil.MustNoErr(t, err, fmt.Sprintf("up, round %d", round))
		up.Close()
		if got := s.state(t, db.DB); !reflect.DeepEqual(got, after) {
			t.Fatalf("round %d: after up\n got %q\nwant %q", round, got, after)
		}
		if got := rowsOf(t, db.DB, `SELECT count(*)::text FROM audit_log WHERE actor = 'migration v214'`); got[0] != "11" {
			t.Errorf("round %d: %s audit rows, want 11: 3 depths and 8 property rows", round, got[0])
		}
		testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 214), fmt.Sprintf("down, round %d", round))
		if got := s.state(t, db.DB); !reflect.DeepEqual(got, before) {
			t.Fatalf("round %d: after down\n got %q\nwant %q", round, got, before)
		}
		if got := rowsOf(t, db.DB, `SELECT count(*)::text FROM audit_log WHERE actor = 'migration v214'`); got[0] != "0" {
			t.Errorf("round %d: %s audit rows after down, want none", round, got[0])
		}
	}
}

// TestV215_TheDepthRulesHoldAndDownDropsThem: up refuses a database where a
// parented physical node has no depth or two slots of a lane share one,
// naming them, and records nothing; with both fixed it adds the rules. Then a
// node parented with no depth is refused at the statement, two slots at one
// depth at commit (nodes.ErrLaneDepthTaken, naming the lane), and a reorder
// inside one transaction passes. Down drops both rules.
func TestV215_TheDepthRulesHoldAndDownDropsThem(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 215), "down through 215")
	ids := map[string]int64{}
	node := func(name, typeCode string, synthetic bool, parent string, depth any) {
		t.Helper()
		var parentID, typeID any
		if parent != "" {
			parentID = ids[parent]
		}
		if typeCode != "" {
			var id int64
			testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM node_types WHERE code = $1`, typeCode).Scan(&id), typeCode)
			typeID = id
		}
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name, is_synthetic, node_type_id, parent_id, depth, enabled)
			VALUES ($1, $2, $3, $4, $5, true) RETURNING id`, "V215-"+name, synthetic, typeID, parentID, depth).Scan(&id), name)
		ids[name] = id
	}
	node("G", "NGRP", true, "", nil)
	node("LANE", "LANE", true, "G", nil)
	node("A", "", false, "LANE", 2)
	node("B", "", false, "LANE", 2)
	node("LOOSE", "", false, "G", nil)

	_, err := store.Open(cfg)
	for _, want := range []string{"no depth: V215-LOOSE (in V215-G)", "one depth: V215-A and V215-B at 2 (in V215-LANE)"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("up over the broken rows: %v, want the refusal naming %q", err, want)
		}
	}
	if got := rowsOf(t, db.DB, `SELECT count(*)::text FROM schema_migrations WHERE version = 215`); got[0] != "0" {
		t.Fatal("the refused upgrade recorded v215")
	}
	_, err = db.Exec(`UPDATE nodes SET depth = 1 WHERE id IN ($1, $2)`, ids["LOOSE"], ids["A"])
	testutil.MustNoErr(t, err, "fix the rows")
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "up with the rows fixed")
	up.Close()

	_, err = db.Exec(`INSERT INTO nodes (name, is_synthetic, parent_id, enabled) VALUES ('V215-NONE', false, $1, true)`, ids["G"])
	if err == nil || !strings.Contains(err.Error(), "nodes_parented_has_depth") {
		t.Errorf("a parented node with no depth: %v, want the check's refusal", err)
	}
	two, lane := 2, ids["LANE"]
	taken := &nodes.Node{Name: "V215-TAKEN", Enabled: true, ParentID: &lane, Depth: &two}
	err = db.CreateNode(taken)
	if !errors.Is(err, nodes.ErrLaneDepthTaken) || !strings.Contains(err.Error(), "V215-LANE") {
		t.Errorf("a slot at a taken depth: %v, want ErrLaneDepthTaken naming the lane", err)
	}
	// A reorder in one transaction: A takes B's depth before B leaves it.
	swap, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the reorder")
	defer swap.Rollback() //nolint:errcheck
	_, err = swap.Exec(`UPDATE nodes SET depth = 2 WHERE id = $1`, ids["A"])
	testutil.MustNoErr(t, err, "A to 2, where B stands")
	_, err = swap.Exec(`UPDATE nodes SET depth = 1 WHERE id = $1`, ids["B"])
	testutil.MustNoErr(t, err, "B to 1")
	testutil.MustNoErr(t, swap.Commit(), "a reorder in one transaction")

	// Two transactions take one depth: the first to commit keeps it.
	first, err := db.Begin()
	testutil.MustNoErr(t, err, "begin first")
	defer first.Rollback() //nolint:errcheck
	_, err = first.Exec(`INSERT INTO nodes (name, is_synthetic, parent_id, depth, enabled) VALUES ('V215-FIRST', false, $1, 3, true)`, ids["LANE"])
	testutil.MustNoErr(t, err, "first's slot")
	_, err = db.Exec(`INSERT INTO nodes (name, is_synthetic, parent_id, depth, enabled) VALUES ('V215-SECOND', false, $1, 3, true)`, ids["LANE"])
	testutil.MustNoErr(t, err, "second's slot, committed")
	if err := first.Commit(); err == nil || !strings.Contains(err.Error(), "V215-SECOND") {
		t.Errorf("the later commit at a taken depth: %v, want it refused naming the slot", err)
	}

	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 215), "down 215")
	if got := rowsOf(t, db.DB, `SELECT count(*)::text FROM pg_trigger WHERE tgname = 'nodes_lane_depth_unique'`); got[0] != "0" {
		t.Error("the trigger is there after down")
	}
	_, err = db.Exec(`INSERT INTO nodes (name, is_synthetic, parent_id, enabled) VALUES ('V215-AFTER', false, $1, true)`, ids["G"])
	testutil.MustNoErr(t, err, "a parented node with no depth after down")
}

// TestV216_UpAndDown: v216's partial index (idx_station_log_verdicts_catch_up,
// the verdicts at m6_row 2) is there at this build, with that predicate; down
// drops it and leaves the verdicts' other indexes; up brings it back, twice
// without error.
func TestV216_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	const index = "idx_station_log_verdicts_catch_up"
	there := func() string {
		got := rowsOf(t, db.DB, `SELECT COALESCE((SELECT pg_get_expr(i.indpred, i.indrelid) FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = '`+index+`'), '')`)
		return got[0]
	}
	const want = "(m6_row = 2)"
	if got := there(); got != want {
		t.Fatalf("at this build %s's predicate is %q, want %q", index, got, want)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 216), "down through 216")
	if got := there(); got != "" {
		t.Errorf("after down %s is there, predicate %q", index, got)
	}
	if !schema.IndexExists(db, "idx_station_log_verdicts_node") {
		t.Errorf("down through 216 took idx_station_log_verdicts_node, which v216 did not add")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); got != want {
			t.Errorf("boot %d: after up %s's predicate is %q, want %q", boot, index, got, want)
		}
	}
}

// TestV217_UpAndDown: v217's index (idx_station_log_verdicts_cart_stay) is
// there at this build, on the columns the fold's read asks for; down drops it
// and leaves the cart's other indexes; up brings it back, twice without error.
func TestV217_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	const index = "idx_station_log_verdicts_cart_stay"
	there := func() string {
		return rowsOf(t, db.DB, `SELECT COALESCE((SELECT indexdef FROM pg_indexes WHERE indexname = '`+index+`'), '')`)[0]
	}
	const want = "CREATE INDEX " + index + " ON public.station_log_verdicts USING btree " +
		"(cart, COALESCE(stay_seq, told, (0)::bigint), station_uid, era, id) WHERE (cart IS NOT NULL)"
	if got := there(); got != want {
		t.Fatalf("at this build %s is %q, want %q", index, got, want)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 217), "down through 217")
	if got := there(); got != "" {
		t.Errorf("after down %s is there: %q", index, got)
	}
	for _, other := range []string{"idx_station_log_verdicts_cart", "idx_station_log_verdicts_cart_time"} {
		if !schema.IndexExists(db, other) {
			t.Errorf("down through 217 took %s, which v217 did not add", other)
		}
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); got != want {
			t.Errorf("boot %d: after up %s is %q, want %q", boot, index, got, want)
		}
	}
}

// TestV218_UpAndDown: at this build orders.recovers_order_id's comment is
// v218's, naming the set-down return and the bins page's Return beside the
// deck; down puts v185's text back, and up brings v218's back, twice without
// error.
func TestV218_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	comment := func() string {
		return rowsOf(t, db.DB, `SELECT COALESCE(col_description('public.orders'::regclass,
			(SELECT attnum FROM pg_attribute WHERE attrelid = 'public.orders'::regclass AND attname = 'recovers_order_id')), '')`)[0]
	}
	const corrected, v185 = "or set down short of its last drop, or, on the bins page's Return", "left on a robot's deck by a cancel"
	if got := comment(); !strings.Contains(got, corrected) || strings.Contains(got, v185) {
		t.Fatalf("at this build orders.recovers_order_id's comment is %q, want v218's (%q)", got, corrected)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 218), "down through 218")
	if got := comment(); !strings.Contains(got, v185) {
		t.Errorf("after down v218 orders.recovers_order_id's comment is %q, want v185's (%q)", got, v185)
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := comment(); !strings.Contains(got, corrected) {
			t.Errorf("boot %d: after up orders.recovers_order_id's comment is %q, want v218's (%q)", boot, got, corrected)
		}
	}
}

// TestV219_UpAndDown: v219's index (idx_orders_home_clear, the live clears'
// orders by delivery node) is there at this build, its predicate the clauses a
// live clear's reads render (helpers.LiveClearOnNodeSQL), so the planner can use
// it; down drops it and leaves orders' delivery_node index; up brings it back,
// twice without error.
func TestV219_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	const index = "idx_orders_home_clear"
	there := func() string {
		return rowsOf(t, db.DB, `SELECT COALESCE((SELECT indexdef FROM pg_indexes WHERE indexname = '`+index+`'), '')`)[0]
	}
	const want = "CREATE INDEX " + index + " ON public.orders USING btree (delivery_node) " +
		"WHERE ((edge_uuid ~~ 'core-clear-%'::text) AND (status <> ALL (ARRAY['cancelled'::text, " +
		"'confirmed'::text, 'failed'::text, 'skipped'::text])))"
	if got := there(); got != want {
		t.Fatalf("at this build %s is %q, want %q", index, got, want)
	}
	for _, clause := range []string{"edge_uuid LIKE 'core-clear-%'", "status NOT IN ('cancelled','confirmed','failed','skipped')"} {
		if !strings.Contains(helpers.LiveClearOnNodeSQL("n"), clause) {
			t.Errorf("a live clear's reads no longer say %q, which %s is partial on, so the planner cannot "+
				"use it: a new migration remakes the index on the clauses they say", clause, index)
		}
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 219), "down through 219")
	if got := there(); got != "" {
		t.Errorf("after down %s is there: %q", index, got)
	}
	if !schema.IndexExists(db, "idx_orders_delivery_node") {
		t.Errorf("down through 219 took idx_orders_delivery_node, which v219 did not add")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); got != want {
			t.Errorf("boot %d: after up %s is %q, want %q", boot, index, got, want)
		}
	}
}

// TestV220_UpAndDown: v220's index (idx_station_log_person_count) is there at
// this build, by station, seat and row and partial on a person's count, in the
// words the readers' helper says (helpers.PersonCountSQL): a plan uses a
// partial index only where the query says its predicate. Down drops it and
// leaves the log's other indexes; up brings it back, twice without error.
func TestV220_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	const index = "idx_station_log_person_count"
	there := func() string {
		return rowsOf(t, db.DB, `SELECT COALESCE((SELECT indexdef FROM pg_indexes WHERE indexname = '`+index+`'), '')`)[0]
	}
	const want = "CREATE INDEX " + index + " ON public.station_log USING btree " +
		"(station_uid, ((body -> 'seat'::text)), era, id) WHERE (((kind = 'count'::text) OR ((kind = 'bind'::text) " +
		"AND ((body ->> 'reason'::text) = 'count'::text))) AND (COALESCE((body ->> 'by'::text), ''::text) <> ALL " +
		"(ARRAY[''::text, 'core'::text])))"
	if got := there(); got != want {
		t.Fatalf("at this build %s is %q, want %q", index, got, want)
	}
	for _, clause := range []string{"(kind = 'count' OR kind = 'bind' AND body->>'reason' = 'count')",
		"COALESCE(body->>'by', '') NOT IN ('', 'core')"} {
		if !strings.Contains(helpers.PersonCountSQL, clause) {
			t.Errorf("helpers.PersonCountSQL no longer says %q, which %s is partial on, so the planner cannot use it: "+
				"a new migration remakes the index on the clauses it says", clause, index)
		}
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 220), "down through 220")
	if got := there(); got != "" {
		t.Errorf("after down %s is there: %q", index, got)
	}
	if !schema.IndexExists(db, "idx_station_log_start") {
		t.Errorf("down through 220 took idx_station_log_start, which v220 did not add")
	}
	for boot := 1; boot <= 2; boot++ {
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("up (boot %d): %v", boot, err)
		}
		up.Close()
		if got := there(); got != want {
			t.Errorf("boot %d: after up %s is %q, want %q", boot, index, got, want)
		}
	}
}

// TestV221_UpAndDown: v221's table (station_acts) is there at this build with
// its columns, its key and its three indexes, a set-aside record says how many
// rows of the log it stands for (1 where nobody says), and the exceptions'
// comment says what a row there may be. Down drops the table and the count and
// puts v200's comment back; up brings all of it again, twice without error. A
// database an earlier build of v221 made, with neither column and the index on
// the tries alone, is brought to the same shape by the next start.
func TestV221_UpAndDown(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() string {
		return strings.Join(rowsOf(t, db.DB, `SELECT column_name || ' ' || data_type || CASE is_nullable WHEN 'NO' THEN ' not null' ELSE '' END
			  FROM information_schema.columns WHERE table_name = 'station_acts' ORDER BY ordinal_position`), "\n") + "\n" +
			strings.Join(rowsOf(t, db.DB, `SELECT column_name || ' ' || data_type || ' default ' || column_default FROM information_schema.columns
			  WHERE table_name = 'station_acts' AND column_name = 'given_back'
			     OR table_name = 'station_log_exceptions' AND column_name = 'rows' ORDER BY 1`), "\n") + "\n" +
			strings.Join(rowsOf(t, db.DB, `SELECT indexdef FROM pg_indexes WHERE tablename = 'station_acts' ORDER BY indexname`), "\n")
	}
	const want = `station_uid text not null
act text not null
era bigint not null
row_id bigint not null
kind text not null
bin_id bigint not null
listed_at timestamp with time zone
stored_at timestamp with time zone
tries integer not null
tried_at timestamp with time zone
closed_at timestamp with time zone
status integer
sentence text not null
answer jsonb
epoch bigint
given_back integer not null
given_back integer default 0
rows integer default 1
CREATE INDEX idx_station_acts_bin ON public.station_acts USING btree (bin_id) WHERE (bin_id <> 0)
CREATE INDEX idx_station_acts_given_up ON public.station_acts USING btree (closed_at) WHERE ((tries >= 3) OR (given_back >= 15))
CREATE INDEX idx_station_acts_open ON public.station_acts USING btree (station_uid, era, row_id) WHERE (closed_at IS NULL)
CREATE UNIQUE INDEX station_acts_pkey ON public.station_acts USING btree (station_uid, act)`
	if got := there(); got != want {
		t.Fatalf("at this build station_acts is\n%s\nwant\n%s", got, want)
	}
	aside := tableComment(t, db.DB, "station_log_exceptions")
	if !strings.Contains(aside, "read, judge or count") {
		t.Errorf("station_log_exceptions' comment says only what Core could not store: %q", aside)
	}
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 221), "down through 221")
	if schema.TableExists(db, "station_acts") || schema.ColumnExists(db, "station_log_exceptions", "rows") {
		t.Error("after down station_acts or station_log_exceptions.rows is there")
	}
	if got := tableComment(t, db.DB, "station_log_exceptions"); !strings.Contains(got, "could not store in station_log (v200)") {
		t.Errorf("after down station_log_exceptions' comment is %q, want v200's", got)
	}
	start := func(when string) {
		t.Helper()
		up, err := store.Open(cfg)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		up.Close()
		if got := there(); got != want || tableComment(t, db.DB, "station_log_exceptions") != aside {
			t.Errorf("%s: station_acts is\n%s\nwant\n%s", when, got, want)
		}
	}
	start("the start after down")
	start("the start after that")
	for _, earlier := range [][]string{
		{`ALTER TABLE station_acts DROP COLUMN given_back`,
			`CREATE INDEX idx_station_acts_given_up ON station_acts (closed_at) WHERE tries >= 3`},
		{`ALTER TABLE station_log_exceptions DROP COLUMN rows`},
	} {
		for _, q := range earlier {
			_, err := db.Exec(q)
			testutil.MustNoErr(t, err, q)
		}
		start("the start after " + earlier[0])
	}
}
