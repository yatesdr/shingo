//go:build docker

package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/demands"
	"shingocore/store/plantclaims"
)

// What one pass of each sourceability recompute path costs in statements.
// recomputeAll runs off a two-minute timer and recomputeKeys off a 300 ms
// debounce fired by bin movement, so its cadence is plant traffic; both call
// BuildInputs, so a query added for the full pass lands on the debounced path
// too, unseen by any behaviour test. The numbers are the measurement: a change
// that moves one moves it in the same commit, with the formula beside it. The
// counting seam is store.OpenCounting (pgx's QueryTracer); nothing is threaded
// through production code.

// recomputeBudget is one path and the statements a pass over it costs.
type recomputeBudget struct {
	path string
	want int64
	// formula says what the number is made of, so a future reader can tell a
	// legitimate move from a regression without re-deriving it.
	formula string
}

// The costs, measured on this fixture. It has no active style, so no cell
// sample is taken; RecordTTESamples is reached because the loader samples are
// non-empty, so the write's statements are in the full pass. recomputeKeys is
// the one that matters: it fires on bin movement, at whatever rate the plant
// moves bins, and every statement on it is on the path that tells an Edge what
// it can source.
var (
	budgetRecomputeAll = recomputeBudget{
		path: "recomputeAll", want: 16,
		formula: "BuildInputs 6 + ActiveStyles 1 (read here now, not in BuildInputs) " +
			"+ ProcessStations 1 (Stage A2: where each process's verdicts are sent) " +
			"+ ListDemandThresholds 1 + SystemUOPForPayload 2 (bins sum, buckets sum — two " +
			"whatever the payload count) + samples INSERT 1 + prunes 2 (samples, drain ledger) " +
			"+ 1 verdict-history write, this being the first observation of the style " +
			"+ 1 forecaster read of the unsettled demand records (D2.1; this fixture has no " +
			"place to forecast, so no stale check, pick or write: 15 -> 16)",
	}
	budgetRecomputeAllRunning = recomputeBudget{
		path: "recomputeAll (running style)", want: 16,
		formula: "IDENTICAL to the pass with no running style: the cell samples join the " +
			"loader samples in the SAME multi-row INSERT, so they are more rows and not one " +
			"more statement. At base this shape cost 11 (the 8 plus the INSERT and two prunes " +
			"that a no-running-style pass never reached), so B8's production cost is +3: " +
			"ListDemandThresholds 1 + SystemUOPForPayload 2, and no extra write. Stage A2 adds " +
			"ProcessStations 1 to both shapes (14 -> 15). D2.1 adds the forecaster's read of the " +
			"unsettled demand records to both (15 -> 16)",
	}
	budgetRecomputeKeys = recomputeBudget{
		path: "recomputeKeys", want: 6,
		formula: "BuildInputs 6 — styles, claims, pool, on-line, line-UOP, rates — and nothing " +
			"else. It was 7 before B8: ActiveStyles rode along for a map this path discards",
	}
)

// seedBudgetFixture builds the smallest plant both paths walk: one style with
// one claim, one bin that satisfies it, and one monitored binding at a loader
// node so the loader-sample reads have something to do. running says whether
// the style is the process's running one, which decides whether a cell sample
// is taken and so whether the sample write is on the pass: false isolates read
// cost from write cost, true is what a plant looks like. The fixture is seeded
// through the plain handle and counted through the counting one, which keeps
// fixture writes out of the number.
func seedBudgetFixture(t *testing.T, running bool) (*store.DB, *store.QueryCounter, []plantclaims.ProcessKey) {
	t.Helper()

	db, cfg := testdb.OpenWithConfig(t)
	storageNode, _, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "BIN-BUD", storageNode.ID, "src")

	testutil.MustNoErr(t, plantclaims.ReplaceProcess(db.DB, "SNFB",
		[]plantclaims.StyleRow{{ProcessID: "SNFB", StyleID: "A", IsActive: running}},
		[]plantclaims.ClaimRow{{ProcessID: "SNFB", StyleID: "A",
			CoreNodeName: storageNode.Name, PayloadCode: "BIN-BUD"}},
		0), "seed mirror")

	// A monitored binding. Its node is deliberately NOT the claim's: that is the
	// shape Q3 measured at Springfield, where no binding sits at a node any style
	// claim names, and it is the shape the loader samples exist to cover.
	_, err := db.SyncDemandRegistry("ST-BUD", []demands.RegistryEntry{{
		StationUID: "ST-BUD", CoreNodeName: "LOADER-BUD", Role: protocol.ClaimRoleConsume,
		PayloadCode: "BIN-BUD", ReplenishUOPThreshold: 5,
	}})
	testutil.MustNoErr(t, err, "seed monitored binding")

	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { cdb.Close() })

	return cdb, counter, []plantclaims.ProcessKey{{ProcessID: "SNFB", StyleID: "A"}}
}

// TestBudget_RecomputeAll pins the full pass's statement count on a process
// with no running style — read cost, isolated from the sample write.
func TestBudget_RecomputeAll(t *testing.T) {
	t.Parallel()
	cdb, counter, _ := seedBudgetFixture(t, false)

	eng := newUnstartedEngine(t, cdb, simulator.New())
	m := eng.SourceabilityMonitor()
	m.publishFn = nil

	counter.Reset()
	m.recomputeAll()
	got := counter.Count()

	if got != budgetRecomputeAll.want {
		t.Errorf("%s: %d statements, pinned at %d (%s)",
			budgetRecomputeAll.path, got, budgetRecomputeAll.want, budgetRecomputeAll.formula)
	}
}

// TestBudget_RecomputeAllRunningStyle pins the PRODUCTION shape: a process that
// is running one of its styles, so cell samples are taken and the sample write
// is on the pass — which it is on every plant, every pass, and was before B8.
//
// THIS IS THE NUMBER B8's COST SHOULD BE READ FROM. Against the no-running-style
// fixture B8 looks like +6, but three of those are the sample INSERT and the two
// prunes, which that fixture simply never reached at base because it had no cell
// sample to write. A plant always has one. Measured here so the difference is a
// pinned fact rather than an argument.
func TestBudget_RecomputeAllRunningStyle(t *testing.T) {
	t.Parallel()
	cdb, counter, _ := seedBudgetFixture(t, true)

	eng := newUnstartedEngine(t, cdb, simulator.New())
	m := eng.SourceabilityMonitor()
	m.publishFn = nil

	counter.Reset()
	m.recomputeAll()
	got := counter.Count()

	if got != budgetRecomputeAllRunning.want {
		t.Errorf("%s: %d statements, pinned at %d (%s)",
			budgetRecomputeAllRunning.path, got, budgetRecomputeAllRunning.want, budgetRecomputeAllRunning.formula)
	}
}

// TestBudget_RecomputeKeys pins the debounced path's statement count.
//
// THIS IS THE ONE THAT MATTERS. It fires on bin movement, so its cost is paid
// at whatever rate the plant moves bins, and everything it reads is on the path
// that tells an Edge what it can source. A read added here that the verdict
// does not need is both a cost and a new way for the verdict to fail.
func TestBudget_RecomputeKeys(t *testing.T) {
	t.Parallel()
	cdb, counter, keys := seedBudgetFixture(t, false)

	eng := newUnstartedEngine(t, cdb, simulator.New())
	m := eng.SourceabilityMonitor()
	m.publishFn = nil

	// One pass first: the first recompute is the one that finds every verdict
	// "changed" (there was no prior state) and therefore writes history. The
	// steady state is the pass after, and the steady state is what runs on a
	// plant.
	m.recomputeKeys(keys)

	counter.Reset()
	m.recomputeKeys(keys)
	got := counter.Count()

	if got != budgetRecomputeKeys.want {
		t.Errorf("%s: %d statements, pinned at %d (%s)",
			budgetRecomputeKeys.path, got, budgetRecomputeKeys.want, budgetRecomputeKeys.formula)
	}
}
