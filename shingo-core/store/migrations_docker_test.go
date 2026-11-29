//go:build docker

package store_test

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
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
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tableComment is a table's COMMENT, "" when it has none.
func tableComment(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var c sql.NullString
	if err := db.QueryRow(`SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, table).Scan(&c); err != nil {
		t.Fatal(err)
	}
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

	if err := testdb.MigrateDownThrough(cfg, 186); err != nil {
		t.Fatalf("down through 186: %v", err)
	}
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
	if err := db.UpsertEdgeCells("stn-a", []store.EdgeCell{{CellLabel: "PLC-1"}}, "d1"); err != nil {
		t.Fatal(err)
	}
	if err := testdb.MigrateDownThrough(cfg, 187); err != nil {
		t.Fatalf("down through 187: %v", err)
	}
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
		if err := db.QueryRow(`SELECT col_description('public.edge_registry'::regclass,
			(SELECT attnum FROM pg_attribute WHERE attrelid = 'public.edge_registry'::regclass AND attname = 'station_uid'))`).Scan(&c); err != nil {
			t.Fatal(err)
		}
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
	if err := testdb.MigrateDownThrough(cfg, 188); err != nil {
		t.Fatalf("down through 188: %v", err)
	}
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

	if err := testdb.MigrateDownThrough(cfg, 189); err != nil {
		t.Fatalf("down through 189: %v", err)
	}
	if got := schema.ConstraintDef(db, "cell_config", "cell_config_pkey"); got != "PRIMARY KEY (cell_label)" {
		t.Errorf("cell_config key after down = %q, want PRIMARY KEY (cell_label)", got)
	}
	if !schema.IndexExists(db, "cell_config_station_uid_idx") {
		t.Error("cell_config_station_uid_idx is missing after down")
	}
	var rows int
	var comment sql.NullString
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM cell_config), col_description('public.cell_config'::regclass, 1)`).Scan(&rows, &comment); err != nil {
		t.Fatal(err)
	}
	if rows != 0 || !strings.Contains(comment.String, "(cell_id until v185)") {
		t.Errorf("after down: %d rows, cell_label comment %q; want an empty table with v185's comment", rows, comment.String)
	}
	up, err := store.Open(cfg)
	if err != nil {
		t.Fatalf("up again: %v", err)
	}
	up.Close()
	if !schema.TableAbsent(db, "cell_config") {
		t.Error("cell_config is there after up again")
	}
}

// TestV191_TheThirdPositionGoesAndDownTakesTheOldInsert: v191 drops
// style_claims.second_paired_core_node, the index press's third position. Down
// brings it back blank, and the release before this one's insert, which names
// it, and its read of the claimed nodes (9ab6851d plantclaims.go) both run;
// up again drops it, the value with it; a re-run of up (its row deleted)
// changes nothing.
func TestV191_TheThirdPositionGoesAndDownTakesTheOldInsert(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	there := func() bool { return schema.ColumnExists(db, "style_claims", "second_paired_core_node") }
	if there() {
		t.Fatal("style_claims.second_paired_core_node is there at this build")
	}
	if err := testdb.MigrateDownThrough(cfg, 191); err != nil {
		t.Fatalf("down through 191: %v", err)
	}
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
		if err := db.CreateBinType(bt); err != nil {
			t.Fatal(err)
		}
		s.types[c] = bt.ID
	}
	grp, err := db.CreateNodeGroup(prefix + "-G")
	if err != nil {
		t.Fatal(err)
	}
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
		if err := db.CreateNode(n); err != nil {
			t.Fatal(err)
		}
		s.nodeID[w] = n.ID
		if err := db.UpsertLoaderHome(loaders.Home{LoaderID: s.loader, PositionNodeID: n.ID, SortOrder: i}); err != nil {
			t.Fatal(err)
		}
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
	if err := s.db.SetNodeBinTypes(s.nodeID[node], s.ids(codes...)); err != nil {
		t.Fatal(err)
	}
	if err := s.db.SetNodeProperty(s.nodeID[node], "bin_type_mode", mode); err != nil {
		t.Fatal(err)
	}
}

// windowList writes the loader page's list as the release before did (its
// SetHomeBinTypes at a61bf2c4: the window's rows replaced).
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
	if err != nil {
		t.Fatal(err)
	}
	codes := make([]string, 0, len(bts))
	for _, bt := range bts {
		codes = append(codes, bt.Code)
	}
	return strings.Join(codes, ",")
}

// v192OldRead is the release before's read of the loader page's lists (its
// ListHomeBinTypes at a61bf2c4, verbatim), as "window:codes" rows.
func v192OldRead(t *testing.T, db *sql.DB, loaderID int64) []string {
	t.Helper()
	rows, err := db.Query(`SELECT t.position_node_id, bt.code
		FROM bin_loader_home_bin_types t
		JOIN bin_types bt ON bt.id = t.bin_type_id
		JOIN bin_loader_homes h ON h.position_node_id = t.position_node_id
		WHERE h.loader_id=$1
		ORDER BY t.position_node_id, bt.code`, loaderID)
	if err != nil {
		t.Fatalf("the release before's read: %v", err)
	}
	defer rows.Close()
	byNode := map[int64][]string{}
	var order []int64
	for rows.Next() {
		var id int64
		var code string
		if err := rows.Scan(&id, &code); err != nil {
			t.Fatal(err)
		}
		if _, seen := byNode[id]; !seen {
			order = append(order, id)
		}
		byNode[id] = append(byNode[id], code)
	}
	out := []string{}
	for _, id := range order {
		var name string
		if err := db.QueryRow(`SELECT name FROM nodes WHERE id=$1`, id).Scan(&name); err != nil {
			t.Fatal(err)
		}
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
	if err := testdb.MigrateDownThrough(cfg, 192); err != nil {
		t.Fatalf("down through 192: %v", err)
	}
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
	if err != nil {
		t.Fatalf("up with the two lists made one: %v", err)
	}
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

// TestV192_DownTakesTheOldReadsAndTheyAnswerAsThisBuild: down makes the
// loader page's list again as the baseline declared it (its key, its two
// foreign keys, its comment) and fills it with each loader window's Allowed
// Bin Types as this build reads them (its own, or its group's, none for 'all'),
// so the release before's read (its ListHomeBinTypes, verbatim) returns, for
// every window, the list this build's readers asked, and its write runs. The
// release before's pulls read both lists and its clear, cancelled return and
// carrier mix the window's: with the two equal it picks and pulls as this
// build did. Up again keeps every window's list, and a window that inherits
// its group's list (down wrote it as its window's) goes on inheriting it; a
// re-run of up (its row deleted) changes nothing.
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

	if err := testdb.MigrateDownThrough(cfg, 192); err != nil {
		t.Fatalf("down through 192: %v", err)
	}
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
	if err := testdb.MigrateDownThrough(cfg, 193); err != nil {
		t.Fatalf("down through 193: %v", err)
	}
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
		if err := db.UpsertLoaderHome(loaders.Home{LoaderID: ded, PositionNodeID: node(h, 0), PayloadCode: "", Kind: "home"}); err != nil {
			t.Fatal(err)
		}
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

	if err := testdb.MigrateDownThrough(cfg, 193); err != nil {
		t.Fatalf("down through 193 again: %v", err)
	}
	if there() {
		t.Fatal("bin_loaders.group_node_id is there after the second down")
	}
	if got := rowsOf(t, db.DB, `SELECT g.name || '|' || count(c.id) FROM nodes g JOIN nodes c ON c.parent_id = g.id
		WHERE g.name IN ('V193 PAIR · stage 1', 'V193 PAIR · stage 2') AND g.is_synthetic GROUP BY g.name ORDER BY g.name`); !reflect.DeepEqual(got,
		[]string{"V193 PAIR · stage 1|1", "V193 PAIR · stage 2|2"}) {
		t.Errorf("the release before's read by name after down = %v, want both of the pair's groups with their windows", got)
	}
}
