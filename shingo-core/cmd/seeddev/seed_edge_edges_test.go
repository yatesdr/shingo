package main

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/plantspec"
)

// seed_edge_edges_test.go — one plant file seeds each Edge with its own
// processes, a style's pin reaches the Edge's styles row, and a run's
// unseeded_paired_nodes leaves a process's back positions unmade, and a run's
// SHINGO_SEED_NO_CLAIMS a process's claims.

// TestSeedEdge_AnEdgeGetsOnlyItsOwnProcesses: the fixture's processes split
// over two Edges; each Edge's database holds its own and none of the other's.
func TestSeedEdge_AnEdgeGetsOnlyItsOwnProcesses(t *testing.T) {
	t.Parallel()
	plant := loadFixture(t)
	if len(plant.Processes) < 2 {
		t.Fatalf("the fixture has %d processes; this needs two", len(plant.Processes))
	}
	moved := plant.Processes[len(plant.Processes)-1].Name
	plant.Processes[len(plant.Processes)-1].Edge = "edge2.line1"
	testutil.MustNoErr(t, plant.Validate(), "the split fixture")

	for _, station := range plant.Edges() {
		db := freshEdgeDB(t)
		if err := seedEdgeDB(db, plant.ForEdge(station), map[string]int64{}); err != nil {
			t.Fatalf("seed %s: %v", station, err)
		}
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM processes WHERE name = ?`, moved).Scan(&n), "")
		want := 0
		if station == "edge2.line1" {
			want = 1
		}
		if n != want {
			t.Errorf("%s holds %d row(s) of %s, want %d", station, n, moved, want)
		}
		var total int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM processes`).Scan(&total), "")
		if exp := len(plant.ForEdge(station).Processes); total != exp {
			t.Errorf("%s holds %d processes, want its own %d", station, total, exp)
		}
	}
}

// TestSeedEdge_AStylesPinIsSeeded: expected_catid on a style lands on the
// Edge's styles row.
func TestSeedEdge_AStylesPinIsSeeded(t *testing.T) {
	t.Parallel()
	plant := loadFixture(t)
	plant.Styles[0].ExpectedCATID = "1001"
	db := freshEdgeDB(t)
	testutil.MustNoErr(t, seedEdgeDB(db, plant, map[string]int64{}), "seed")
	var pin string
	testutil.MustNoErr(t, db.QueryRow(`SELECT expected_catid FROM styles WHERE name = ?`, plant.Styles[0].Name).Scan(&pin), "")
	if pin != "1001" {
		t.Errorf("%s expected_catid = %q, want 1001", plant.Styles[0].Name, pin)
	}
}

// TestSeedEdge_UnseededPairedNodesLeavesTheBackPositionUnmade: with the switch
// off, PRESS-1 (two_robot_press_index) gets rows for its front PLN_001 and its
// paired back PLN_002; with it on, only the front, still bound to its seeded
// cart. PRESS-2's A/B claims pair each other's own node, so both its rows stay
// with the switch on. Every other process seeds as with it off.
func TestSeedEdge_UnseededPairedNodesLeavesTheBackPositionUnmade(t *testing.T) {
	t.Parallel()
	rows := func(on bool) map[string]bool {
		plant := loadFixture(t)
		if on {
			testutil.MustNoErr(t, applyUnseededPaired(plant, "PRESS-1"), "the switch")
			// PRESS-2 by the field: the env refuses it, having nothing to leave.
			for i := range plant.Processes {
				if plant.Processes[i].Name == "PRESS-2" {
					plant.Processes[i].UnseededPairedNodes = true
				}
			}
		}
		db := freshEdgeDB(t)
		testutil.MustNoErr(t, seedEdgeInTx(t, db, plant), "seed")
		got := map[string]bool{}
		r, err := db.Query(`SELECT p.name, pn.core_node_name, r.active_bin_id IS NOT NULL
			FROM process_nodes pn JOIN processes p ON p.id = pn.process_id
			LEFT JOIN process_node_runtime_states r ON r.process_node_id = pn.id`)
		testutil.MustNoErr(t, err, "read process_nodes")
		defer r.Close()
		for r.Next() {
			var proc, node string
			var bound bool
			testutil.MustNoErr(t, r.Scan(&proc, &node, &bound), "scan")
			got[proc+"/"+node] = bound
		}
		testutil.MustNoErr(t, r.Err(), "rows")
		return got
	}
	off, on := rows(false), rows(true)
	for _, key := range []string{"PRESS-1/PLN_001", "PRESS-1/PLN_002", "PRESS-2/PLN_003", "PRESS-2/PLN_004"} {
		if _, ok := off[key]; !ok {
			t.Fatalf("switch off: no process_nodes row %s; the fixture no longer has the shape this checks", key)
		}
	}
	if _, ok := on["PRESS-1/PLN_002"]; ok {
		t.Errorf("switch on: PRESS-1's paired back PLN_002 has a process_nodes row; want none (unseeded_paired_nodes)")
	}
	if !on["PRESS-1/PLN_001"] {
		t.Errorf("switch on: PRESS-1's front PLN_001 is missing or unbound (%v); the switch leaves the claimed node as it was", on)
	}
	for _, key := range []string{"PRESS-2/PLN_003", "PRESS-2/PLN_004"} {
		if _, ok := on[key]; !ok {
			t.Errorf("switch on: %s has no row; an A/B side is a claim's own node, which the switch keeps", key)
		}
	}
	var extra, lost []string
	for key, bound := range off {
		if key == "PRESS-1/PLN_002" {
			continue
		}
		if b, ok := on[key]; !ok || b != bound {
			lost = append(lost, key)
		}
	}
	for key := range on {
		if _, ok := off[key]; !ok {
			extra = append(extra, key)
		}
	}
	if len(extra)+len(lost) > 0 {
		t.Errorf("switch on: rows beyond PRESS-1/PLN_002 changed: missing or rebound %v, new %v", lost, extra)
	}
}

// TestSeedEdge_UnseededPairedEnvRefusesAProcessWithNothingToLeave: the run's
// list names processes; one the plant lacks, or one whose every pairing names
// a claimed node (PRESS-2's A/B), is refused rather than seeded whole, and an
// empty list sets nothing.
func TestSeedEdge_UnseededPairedEnvRefusesAProcessWithNothingToLeave(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ list, wantErr string }{
		{"NO-SUCH-PROCESS", "is not in the plant"},
		{"PRESS-2", "nothing would be left unseeded"},
		{"", ""},
		{" , ", ""},
	} {
		plant := loadFixture(t)
		err := applyUnseededPaired(plant, c.list)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("list %q: %v, want accepted", c.list, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("list %q: %v, want refused with %q", c.list, err, c.wantErr)
		}
		if c.wantErr == "" {
			for _, pr := range plant.Processes {
				if pr.UnseededPairedNodes {
					t.Errorf("list %q set unseeded_paired_nodes on %s", c.list, pr.Name)
				}
			}
		}
	}
}

// TestSeedEdge_NoClaimsLeavesTheProcessCountingWithNoSeat: with PRESS-1 named
// in SHINGO_SEED_NO_CLAIMS, the Edge seed makes no claim, process node or
// runtime row for PRESS-1, and still makes the process, its styles and its
// reporting point, so its line counts with no seat; PRESS-2 seeds as with the
// switch off, and the plant Core is seeded from keeps PRESS-1's claims.
func TestSeedEdge_NoClaimsLeavesTheProcessCountingWithNoSeat(t *testing.T) {
	t.Parallel()
	count := func(db *sql.DB, q, proc string) int {
		t.Helper()
		var n int
		testutil.MustNoErr(t, db.QueryRow(q, proc).Scan(&n), q)
		return n
	}
	const (
		claims = `SELECT count(*) FROM style_node_claims c JOIN styles s ON s.id = c.style_id
			JOIN processes p ON p.id = s.process_id WHERE p.name = ?`
		nodes  = `SELECT count(*) FROM process_nodes pn JOIN processes p ON p.id = pn.process_id WHERE p.name = ?`
		styles = `SELECT count(*) FROM styles s JOIN processes p ON p.id = s.process_id WHERE p.name = ?`
		points = `SELECT count(*) FROM reporting_points rp JOIN styles s ON s.id = rp.style_id
			JOIN processes p ON p.id = s.process_id WHERE p.name = ?`
	)
	seed := func(list string) (*sql.DB, *plantspec.Plant) {
		plant := loadFixture(t)
		edge := plant.ForEdge(plant.Station())
		testutil.MustNoErr(t, applyNoClaims(plant, edge, list), "the switch")
		db := freshEdgeDB(t)
		testutil.MustNoErr(t, seedEdgeInTx(t, db, edge), "seed")
		return db, plant
	}
	off, _ := seed("")
	on, whole := seed("PRESS-1")
	for _, q := range []string{claims, nodes} {
		if count(off, q, "PRESS-1") == 0 {
			t.Fatalf("switch off: PRESS-1 has none of %q; the fixture no longer has the shape this checks", q)
		}
		if n := count(on, q, "PRESS-1"); n != 0 {
			t.Errorf("switch on: PRESS-1 has %d of %q; want none", n, q)
		}
		if a, b := count(off, q, "PRESS-2"), count(on, q, "PRESS-2"); a != b || a == 0 {
			t.Errorf("PRESS-2's %q: %d with the switch off, %d on; want the same, above zero", q, a, b)
		}
	}
	for _, q := range []string{styles, points} {
		if a, b := count(off, q, "PRESS-1"), count(on, q, "PRESS-1"); a != b || a == 0 {
			t.Errorf("PRESS-1's %q: %d with the switch off, %d on; want the same, above zero: the line still counts", q, a, b)
		}
	}
	var runtimes int
	testutil.MustNoErr(t, on.QueryRow(`SELECT count(*) FROM process_node_runtime_states r
		JOIN process_nodes pn ON pn.id = r.process_node_id JOIN processes p ON p.id = pn.process_id
		WHERE p.name = 'PRESS-1'`).Scan(&runtimes), "runtimes")
	if runtimes != 0 {
		t.Errorf("switch on: PRESS-1 has %d runtime rows; want none", runtimes)
	}
	kept := 0
	for _, c := range whole.Claims {
		if strings.HasPrefix(c.Style, "PRESS-1-") {
			kept++
		}
	}
	if kept == 0 {
		t.Error("the plant Core is seeded from lost PRESS-1's claims; only the Edge's leaves them out")
	}
}

// TestSeedEdge_NoClaimsEnvRefusesAProcessWithNothingToLeaveOut: a name the
// plant lacks, or a process with no claim, is refused rather than seeded as
// if the line had none; a process another Edge runs leaves this Edge's claims
// as they are; an empty list drops nothing.
func TestSeedEdge_NoClaimsEnvRefusesAProcessWithNothingToLeaveOut(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ list, wantErr string }{
		{"NO-SUCH-PROCESS", "is not in the plant"},
		{"IDLE-1", "has no claim"},
		{"ELSEWHERE-1", ""},
		{"", ""},
		{" , ", ""},
	} {
		plant := loadFixture(t)
		plant.Processes = append(plant.Processes, plantspec.Process{Name: "IDLE-1"}, plantspec.Process{Name: "ELSEWHERE-1"})
		plant.Styles = append(plant.Styles, plantspec.Style{Name: "ELSEWHERE-1-RUN", Process: "ELSEWHERE-1"})
		plant.Claims = append(plant.Claims, plantspec.Claim{Style: "ELSEWHERE-1-RUN", CoreNode: "PLN_999"})
		edge := *plant
		edge.Processes = slices.DeleteFunc(slices.Clone(plant.Processes), func(p plantspec.Process) bool { return p.Name == "ELSEWHERE-1" })
		before := len(edge.Claims)
		err := applyNoClaims(plant, &edge, c.list)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("list %q: %v, want accepted", c.list, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("list %q: %v, want refused with %q", c.list, err, c.wantErr)
		}
		if c.wantErr == "" && len(edge.Claims) != before {
			t.Errorf("list %q left out %d claims; want none", c.list, before-len(edge.Claims))
		}
	}
}
