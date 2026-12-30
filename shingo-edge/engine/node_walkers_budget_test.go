package engine

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// node_walkers_budget_test.go: what one pass of each per-node walker costs in
// statements. The edge store is pinned to one SQLite connection (store.Open
// sets SetMaxOpenConns(1)) on a Raspberry Pi, so every statement a walker
// issues is one the board's next poll waits behind, and a per-node cost grows
// with the plant where wall time on a loaded runner cannot see it. The tables
// are the measurement at 1, 4 and 12 nodes: a change that moves one moves it in
// the same commit, with the new formula beside it. The counting seam is
// store.OpenCounting (store/query_count.go), a database/sql driver wrapper; no
// production code is threaded.

// walkerBudget is one process size and the statements a pass over it costs.
type walkerBudget struct {
	nodes int
	want  int64
}

// checkBudget runs one size and reports the count against the pinned number.
func checkBudget(t *testing.T, size walkerBudget, got int64, formula string) {
	t.Helper()
	if got != size.want {
		t.Errorf("%d nodes: %d statements, pinned at %d (%s)", size.nodes, got, size.want, formula)
	}
}

// uniformConsumeNodes builds n identical consume cells, sitting comfortably
// above their reorder point so the sweep walks them and asks for nothing.
//
// ABOVE THE LEVEL ON PURPOSE. A pass that asks mints orders, and an ask is
// per-node work no batching can or should remove — the order is the point. The
// steady state is the one that runs every sixty seconds on a healthy plant, and
// it is the walk alone.
func uniformConsumeNodes(n int, bin *int64) []walkerNode {
	out := make([]walkerNode, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, walkerNode{
			Suffix: fmt.Sprintf("C%02d", i+1), Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "SYN-PART-A",
			Capacity: 40, ReorderPoint: 25, AutoReorder: true,
			Remaining: 40, BoundBin: bin, ActivePull: true,
		})
	}
	return out
}

// ── WALKER 1: sweepProcessLevels ──────────────────────────────────────────

// TestLevelSweep_StatementsPerPass pins what one process costs the level sweep
// per period.
//
// sweepCellLevels runs this for EVERY process, so the per-process figure is
// multiplied by the process count before it reaches the connection.
func TestLevelSweep_StatementsPerPass(t *testing.T) {
	t.Parallel()
	// Was 2N+1 — a claim lookup and a runtime read per node. Now 3 flat: the
	// node list, one claims-for-styles read, one runtimes-for-nodes read.
	for _, size := range []walkerBudget{
		{nodes: 1, want: 3},
		{nodes: 4, want: 3},
		{nodes: 12, want: 3},
	} {
		t.Run(fmt.Sprintf("%dnodes", size.nodes), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			f := seedWalkerProcess(t, db, "BUDGETL", uniformConsumeNodes(size.nodes, &bin))
			eng := testEngine(t, db)
			proc, err := db.GetProcess(f.ProcessID)
			testutil.MustNoErr(t, err, "get process")

			counter.Reset()
			eng.sweepProcessLevels(proc)
			checkBudget(t, size, counter.Count(),
				"node list + claims-for-styles + runtimes-for-nodes = 3, independent of node count")

			// The pass asked for nothing, so the count above is the walk and
			// nothing else. Asserted rather than assumed: a fixture that drifted
			// into asking would inflate the budget and hide the walk.
			if got := countOrders(t, db); got != 0 {
				t.Fatalf("the steady-state pass minted %d orders — the fixture is not above its level", got)
			}
		})
	}
}

// ── WALKER 2: strandedMonitor.tick ────────────────────────────────────────

// TestStrandedMonitor_StatementsPerPass pins the parked-ticks scan.
//
// It walks EVERY node on the Edge, not one process's, so this is the whole
// plant's node count and not a cell's.
func TestStrandedMonitor_StatementsPerPass(t *testing.T) {
	t.Parallel()
	// Was 3N+1 — a process read, a claim lookup and a runtime read per node.
	// Now 4 flat, and flat in the PROCESS count too: the per-node process read
	// became one process list.
	for _, size := range []walkerBudget{
		{nodes: 1, want: 4},
		{nodes: 4, want: 4},
		{nodes: 12, want: 4},
	} {
		t.Run(fmt.Sprintf("%dnodes", size.nodes), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			seedWalkerProcess(t, db, "BUDGETS", uniformConsumeNodes(size.nodes, &bin))
			eng := testEngine(t, db)
			sm := &strandedMonitor{eng: eng}

			counter.Reset()
			sm.sweep()
			checkBudget(t, size, counter.Count(),
				"node list + process list + claims-for-styles + runtimes-for-nodes = 4")
		})
	}
	// The produce arm (sweepProduceHold) asks its one question, a live order
	// placing a carrier at the node, only for an UNBOUND produce seat with a
	// hold: 4 + H for H such seats, here each with a carrier coming so nothing
	// is dropped. Bound produce seats and empty ones cost nothing, so a plant
	// with no standing pile stays at 4.
	for _, tc := range []struct {
		name          string
		bound, unheld int // produce seats bound with a hold / unbound with none
		holding       int // unbound produce seats with a hold and a carrier coming
		want          int64
	}{
		{"produce seats, none holding unbound", 4, 4, 0, 4},
		{"two unbound produce seats holding", 2, 2, 2, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			var specs []walkerNode
			add := func(n int, kind string, bound *int64, pending int) {
				for i := 0; i < n; i++ {
					specs = append(specs, walkerNode{
						Suffix: fmt.Sprintf("%s%02d", kind, i+1), Role: protocol.ClaimRoleProduce,
						SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "SYN-PART-P", Capacity: 40,
						BoundBin: bound, ActivePull: true, Pending: pending,
					})
				}
			}
			add(tc.bound, "B", &bin, 3)
			add(tc.unheld, "E", nil, 0)
			add(tc.holding, "H", nil, 3)
			f := seedWalkerProcess(t, db, "BUDGETP", specs)
			for i := 0; i < tc.holding; i++ {
				_, err := db.CreateOrder(fmt.Sprintf("budget-h%d", i), protocol.OrderTypeRetrieveEmpty, nil, true, 1,
					f.Names[fmt.Sprintf("H%02d", i+1)], "", "", protocol.Height{}, false, "SYN-PART-P", "", "")
				testutil.MustNoErr(t, err, "a carrier coming")
			}
			eng := testEngine(t, db)
			sm := &strandedMonitor{eng: eng}

			counter.Reset()
			sm.sweep()
			if got := counter.Count(); got != tc.want {
				t.Errorf("%d statements, pinned at %d (4 + one placing read per unbound holding produce seat)", got, tc.want)
			}
		})
	}
}

// ── WALKER 3: countDelta ──────────────────────────────────────────────────

// walkStrokes is the walk alone as one count, for the four budgets below: the
// reading's row, the counter's and the hour's are countRead's.
func walkStrokes(e *Engine, d CounterDeltaEvent) {
	_ = e.inCountTx(func() error {
		e.countDelta(d)
		return nil
	})
}

// TestCounterDelta_StatementsPerTickWalk pins the walk alone: a tick carrying a
// style no node on the process claims.
//
// EVERY NODE IS STILL VISITED AND STILL READ — the walk has to read the runtime
// row and resolve the claim before it can find out the style does not match —
// so this is the per-node read cost with no landing on top of it. The tick
// fires on every PLC count, which makes it the hottest of the three.
func TestCounterDelta_StatementsPerTickWalk(t *testing.T) {
	t.Parallel()
	// Was 3N+1 — a runtime read, a process read and a claim lookup per node.
	// Now 4 flat: the node list, one process read, one claims-for-styles read,
	// one runtimes-for-nodes read.
	for _, size := range []walkerBudget{
		{nodes: 1, want: 4},
		{nodes: 4, want: 4},
		{nodes: 12, want: 4},
	} {
		t.Run(fmt.Sprintf("%dnodes", size.nodes), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			f := seedWalkerProcess(t, db, "BUDGETW", uniformConsumeNodes(size.nodes, &bin))
			eng := testEngine(t, db)

			counter.Reset()
			walkStrokes(eng, CounterDeltaEvent{
				ProcessID: f.ProcessID, StyleID: f.StyleID + 9999, Delta: 3,
			})
			checkBudget(t, size, counter.Count(),
				"node list + process + claims-for-styles + runtimes-for-nodes = 4")
		})
	}
}

// TestCounterDelta_StatementsPerTickLanding pins the whole tick, walk plus
// landing, for a process where every node takes the count.
//
// The landing itself is irreducibly per-node — each cell's own counter has to
// move — so the interesting figure is the gap between this and the walk above.
func TestCounterDelta_StatementsPerTickLanding(t *testing.T) {
	t.Parallel()
	// A flat 4 walk + 3 per landing node (the draw's log row is the third).
	for _, size := range []walkerBudget{
		{nodes: 1, want: 7},
		{nodes: 4, want: 16},
		{nodes: 12, want: 40},
	} {
		t.Run(fmt.Sprintf("%dnodes", size.nodes), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			f := seedWalkerProcess(t, db, "BUDGETT", uniformConsumeNodes(size.nodes, &bin))
			eng := testEngine(t, db)

			counter.Reset()
			walkStrokes(eng, CounterDeltaEvent{
				ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: 3,
			})
			checkBudget(t, size, counter.Count(),
				"the flat 4-statement walk plus, per landing node: 1 bucket drain + 1 counter update + 1 draw row")

			// Every node took it: the landing count is N, not a subset.
			for suffix, id := range f.NodeIDs {
				rt, err := db.GetProcessNodeRuntime(id)
				testutil.MustNoErr(t, err, "read runtime")
				if rt.RemainingUOPCached != 37 {
					t.Fatalf("node %s = %d, want 37 — every node must take this tick or the "+
						"landing cost is being measured on a subset", suffix, rt.RemainingUOPCached)
				}
			}
		})
	}
}

// TestCounterDelta_StatementsPerTickLogged pins the whole tick for a process
// where no node has a cart: the flat 4-statement walk plus, per node, 1 bucket
// drain + 1 log upsert (the "no cart" row) + 1 draw row (the station log's).
func TestCounterDelta_StatementsPerTickLogged(t *testing.T) {
	t.Parallel()
	for _, size := range []walkerBudget{
		{nodes: 1, want: 7},
		{nodes: 4, want: 16},
		{nodes: 12, want: 40},
	} {
		t.Run(fmt.Sprintf("%dnodes", size.nodes), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			f := seedWalkerProcess(t, db, "BUDGETL", uniformConsumeNodes(size.nodes, nil))
			eng := testEngine(t, db)

			counter.Reset()
			walkStrokes(eng, CounterDeltaEvent{
				ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: 3,
			})
			checkBudget(t, size, counter.Count(),
				"the flat 4-statement walk plus, per node with no cart: 1 bucket drain + 1 log upsert + 1 draw row")
		})
	}
}

// TestCounterDelta_StatementsPerPart pins the other multiplier on this path: a
// multi-part claim drains one bucket per allowed payload, each its own
// statement. The node counter is a single integer (one UOP is one assembly), so
// only the primary part's drain changes the arithmetic; the secondaries drain
// so the board stays honest. The flat part is the walk's 4, the charge and the
// draw's log row.
func TestCounterDelta_StatementsPerPart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		parts int
		want  int64
	}{
		{parts: 1, want: 7},
		{parts: 3, want: 9},
		{parts: 6, want: 12},
	} {
		t.Run(fmt.Sprintf("%dparts", tc.parts), func(t *testing.T) {
			t.Parallel()
			db, counter := testEngineDBCounting(t)
			bin := int64(1)
			nodes := uniformConsumeNodes(1, &bin)
			f := seedWalkerProcess(t, db, "BUDGETP", nodes)
			seedAllowedPayloads(t, db, f.ClaimIDs["C01"], tc.parts)
			eng := testEngine(t, db)

			counter.Reset()
			walkStrokes(eng, CounterDeltaEvent{
				ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: 3,
			})
			if got := counter.Count(); got != tc.want {
				t.Errorf("%d parts: %d statements, pinned at %d (per part: 1 drain)",
					tc.parts, got, tc.want)
			}
		})
	}
}

// seedAllowedPayloads widens a claim to n allowed payload codes, the first of
// which is the claim's own primary. Written directly because allowed_payload_codes
// is a JSON column the upsert validator only accepts for some modes, and the
// shape being measured here is the read path's, not the editor's.
func seedAllowedPayloads(t *testing.T, db *store.DB, claimID int64, n int) {
	t.Helper()
	codes := `["SYN-PART-A"`
	for i := 1; i < n; i++ {
		codes += fmt.Sprintf(`,"SYN-PART-%02d"`, i)
	}
	codes += `]`
	_, err := db.DB.Exec(`UPDATE style_node_claims SET allowed_payload_codes=? WHERE id=?`, codes, claimID)
	testutil.MustNoErr(t, err, "widen allowed payloads")
}
