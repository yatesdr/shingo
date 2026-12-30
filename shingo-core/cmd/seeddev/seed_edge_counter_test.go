package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"shingo/protocol/testutil"
	"shingocore/plantspec"
)

// The process has to count: a production counter's line_counters row, and
// counter_enabled on the process. The tie from the spec's reporting point to a
// process runs through the style: plantspec.ReportingPoint.Style names a style,
// plantspec.Style.Process its process (seedEdgeDB's styleProc).

// loadFixture returns a fresh copy of the seed fixture for a test that mutates it.
func loadFixture(t *testing.T) *plantspec.Plant {
	t.Helper()
	plant, err := plantspec.Load("testdata/seed-fixture.yaml")
	testutil.MustNoErr(t, err, "load seed fixture")
	testutil.MustNoErr(t, plant.Validate(), "validate fixture")
	return plant
}

// freshEdgeDB opens an empty edge DB with the hand-mirrored DDL.
func freshEdgeDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "edge.db")+"?_foreign_keys=on")
	testutil.MustNoErr(t, err, "open edge sqlite")
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(edgeDDL); err != nil {
		t.Fatalf("apply edge DDL: %v", err)
	}
	return db
}

// TestSeedEdge_ProcessDeclaresItsCounter: after a seed, a process the spec gives
// a reporting point has one production counter on its PLC and tag, unread, under
// a number of its own, and counts; one it gives none is left alone.
//
// Scar: the seeder once wrote the poll's row and left the process's own counter
// columns at their defaults, so the demo counted while every process declared
// no counter, and drainOf answered DrainUnknown plant-wide.
func TestSeedEdge_ProcessDeclaresItsCounter(t *testing.T) {
	db, _, plant := openSeededEdge(t)

	// What the yaml asked for: process name → the counter its style's point names.
	styleProcess := map[string]string{}
	for _, s := range plant.Styles {
		styleProcess[s.Name] = s.Process
	}
	want := map[string][2]string{}
	for _, rp := range plant.ReportingPoints {
		proc := styleProcess[rp.Style]
		if proc == "" {
			t.Fatalf("fixture: reporting point %s/%s has style %q, which names no process",
				rp.PLCName, rp.TagName, rp.Style)
		}
		want[proc] = [2]string{rp.PLCName, rp.TagName}
	}
	if len(want) == 0 {
		t.Fatal("fixture has no reporting points; this test would assert nothing")
	}

	rows, err := db.Query(`SELECT p.name, COALESCE(c.plc_name, ''), COALESCE(c.tag_name, ''), p.counter_enabled, COALESCE(c.point, 0),
		c.last_poll_at IS NOT NULL FROM processes p LEFT JOIN line_counters c ON c.process_id = p.id AND c.point IS NOT NULL`)
	testutil.MustNoErr(t, err, "query processes")
	defer rows.Close()
	seen, points := map[string]bool{}, map[int]string{}
	for rows.Next() {
		var name, plc, tag string
		var enabled, point int
		var read bool
		testutil.MustNoErr(t, rows.Scan(&name, &plc, &tag, &enabled, &point, &read), "scan")
		w, owns := want[name]
		if !owns {
			if plc != "" || tag != "" || enabled != 0 {
				t.Errorf("the spec gives process %s no reporting point, and it has a counter "+
					"(%q/%q enabled=%d) — the seeder must not invent one", name, plc, tag, enabled)
			}
			continue
		}
		seen[name] = true
		if plc != w[0] || tag != w[1] || enabled != 1 || read {
			t.Errorf("process %s: counter = %q/%q enabled=%d read=%t, want %q/%q enabled=1, unread: the poll reads this row, and seeds at its first read",
				name, plc, tag, enabled, read, w[0], w[1])
		}
		if other, taken := points[point]; taken || point == 0 {
			t.Errorf("process %s's counter is number %d, as %q's is: the station's log knows a counter by it", name, point, other)
		}
		points[point] = name
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	for proc := range want {
		if !seen[proc] {
			t.Errorf("the spec gives process %s a reporting point, and no row came back for it", proc)
		}
	}
}

// TestSeedEdge_TwoCountersOnOneProcess_FailsByName: one process, one counter.
// Two different ones is a plant the seeder cannot honour, and
// picking either silently would make the process declare a counter it does not
// have.
func TestSeedEdge_TwoCountersOnOneProcess_FailsByName(t *testing.T) {
	plant := loadFixture(t)
	// A second, DIFFERENT counter reaching PRESS-1 — here through the same style,
	// which is the same seeder path a second style of the same process takes.
	plant.ReportingPoints = append(plant.ReportingPoints, plantspec.ReportingPoint{
		PLCName: "PRESS-1-B", TagName: "PRESS-1B_COUNTER", Node: "PLN_001", Style: "PRESS-1-RUN",
	})

	err := seedEdgeInTx(t, freshEdgeDB(t), plant)
	if err == nil {
		t.Fatal("the seed accepted two different counters on PRESS-1 and picked one silently; " +
			"it must refuse and name the process")
	}
	if !strings.Contains(err.Error(), "PRESS-1") {
		t.Errorf("seed error = %q; it must name the process so the yaml line is findable", err)
	}
	for _, want := range []string{"PRESS-1_COUNTER", "PRESS-1B_COUNTER"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("seed error = %q; it must name both counters (%s missing)", err, want)
		}
	}
}
