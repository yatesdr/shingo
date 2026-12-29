package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// The tests in this file hold the station poll's and the composer reads'
// budgets as statement counts and pre-gzip bytes, not durations: the Edge runs
// one SQLite connection and a board fetches the view as often as every 500 ms
// while events flow (eventCapMs in operator.js), so what an operator feels is
// the statements queued and the JSON marshalled, which a loaded CI runner can
// count and cannot time. The fixture is seedBudgetFixture (composer_budget_test.go).

// composerBlockQueryBudget is what the composer may add to a poll: the live
// claims and the changeover history (two; the styles list is handed in), plus
// one, since a fourth would be a per-style read coming back.
const composerBlockQueryBudget = 3

// composerBlockByteBudget is the serialised size of the block the poll
// carries, PRE-GZIP. Gzip takes 40 near-identical style blocks down about
// 30x, so the compressed size hides exactly the growth that costs the Pi its
// CPU; what the box pays is the marshalling.
const composerBlockByteBudget = 22 * 1024

// composerReadByteBudget is the desktop composer read's serialised size,
// pre-gzip, with the plant Map in it. It is tight enough that putting back a
// duplication the read shed fails (ComposerStyle.Nodes and .Parts beside
// Claims add about 16 kB, a map edge's `len` about 15 kB), and loose enough
// for what grows with a plant (the palette, the map), so it is not the
// measurement: the test prints the headroom on every run. The fixture's 240
// distinct payloads on one process make its palette pessimistic.
const composerReadByteBudget = 176 * 1024

// TestComposerRead_DesktopByteBudget holds composerReadByteBudget and prints
// the headroom, so a shrinking margin is seen before it fails.
func TestComposerRead_DesktopByteBudget(t *testing.T) {
	t.Parallel()
	fx := seedBudgetFixture(t)

	data, err := fx.svc.ComposerForProcess(fx.processID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	n := len(mustJSON(t, data))
	if n > composerReadByteBudget {
		t.Errorf("the desktop composer read is %d bytes at %d styles, budget %d (%d over).\n"+
			"  Pre-gzip, because what the Pi pays is the marshalling and what the browser "+
			"pays is the parse; gzip hides exactly the growth that costs them.",
			n, budgetStyles, composerReadByteBudget, n-composerReadByteBudget)
	}
	t.Logf("desktop composer read: %d bytes at %d styles, budget %d, headroom %d (%.1f%%)",
		n, budgetStyles, composerReadByteBudget, composerReadByteBudget-n,
		100*float64(composerReadByteBudget-n)/float64(composerReadByteBudget))

	// The station's read carries no Map: its robot panel reads the plant map
	// from its own door (GET /api/operator-stations/{id}/scene), so it is on
	// no byte budget of its own.
	station, err := fx.svc.ComposerForStation(fx.processID)
	testutil.MustNoErr(t, err, "ComposerForStation")
	if station.Map != nil {
		t.Error("the station's composer read carries the plant map; the robot panel takes it from /scene, never a composer read")
	}
}

// TestStationView_QueryCountAndBytes pins what the composer costs a station
// poll: three queries and 22 kB on top of what the board already read.
func TestStationView_QueryCountAndBytes(t *testing.T) {
	fx := seedBudgetFixture(t)

	styles, err := fx.db.ListStylesByProcess(fx.processID)
	testutil.MustNoErr(t, err, "list styles")
	fx.counter.Reset()
	block := fx.svc.buildComposerData(fx.processID, styles, fx.svc.liveClaimsByStyle(fx.processID), composerPicker, nil)
	queries := fx.counter.Count()
	if queries > composerBlockQueryBudget {
		t.Errorf("the composer block costs the poll %d queries, budget %d — a per-style read has come back",
			queries, composerBlockQueryBudget)
	}

	raw, err := json.Marshal(block)
	testutil.MustNoErr(t, err, "marshal")
	if len(raw) > composerBlockByteBudget {
		t.Errorf("the composer block serialises to %d bytes, budget %d — at 500 ms per board that is "+
			"what the Pi marshals and the HMI parses", len(raw), composerBlockByteBudget)
	}

	// The block is the picker's: the composer's payload is its own fetch, and
	// a nil check keeps each part of it off the poll.
	if block.Routing != nil || block.Presets != nil || block.PartRows != nil || block.Map != nil {
		t.Errorf("the poll carries routing=%v presets=%v part_rows=%v map=%v; all four belong to the "+
			"composer's own read", block.Routing != nil, block.Presets != nil, block.PartRows != nil, block.Map != nil)
	}
	for _, s := range block.Styles {
		if len(s.Claims) != 0 || s.Advanced != nil {
			t.Fatalf("style %q rides the poll with %d cells and advanced=%v", s.Name, len(s.Claims), s.Advanced != nil)
		}
	}
}

// TestComposerRead_QueryCount pins both composer reads as constant in the
// style count: no read per style.
func TestComposerRead_QueryCount(t *testing.T) {
	const budget = 12
	fx := seedBudgetFixture(t)

	fx.counter.Reset()
	if _, err := fx.svc.ComposerForStation(fx.processID); err != nil {
		t.Fatalf("ComposerForStation: %v", err)
	}
	if n := fx.counter.Count(); n > budget {
		t.Errorf("the station's composer read issues %d queries, budget %d", n, budget)
	}

	fx.counter.Reset()
	if _, err := fx.svc.ComposerForProcess(fx.processID); err != nil {
		t.Fatalf("ComposerForProcess: %v", err)
	}
	if n := fx.counter.Count(); n > budget {
		t.Errorf("the desktop's composer read issues %d queries, budget %d", n, budget)
	}
}

// TestPresetsFor_QueryCount pins the Presets tab as constant in the style
// count.
func TestPresetsFor_QueryCount(t *testing.T) {
	const budget = 6
	fx := seedBudgetFixture(t)
	svc := NewProcessService(fx.db)

	fx.counter.Reset()
	if _, err := svc.PresetsFor(fx.processID); err != nil {
		t.Fatalf("PresetsFor: %v", err)
	}
	// It prints the number, so a passing run shows the cost.
	n := fx.counter.Count()
	if n > budget {
		t.Errorf("PresetsFor issues %d queries at %d styles, budget %d — it is reading claims per style again",
			n, budgetStyles, budget)
	} else {
		t.Logf("PresetsFor: %d queries at %d styles, budget %d", n, budgetStyles, budget)
	}
}

// TestComposerBlock_PresetMemberCountsShortCircuit: a process with no presets
// issues no member-count work and no node-list read, only the preset list.
func TestComposerBlock_PresetMemberCountsShortCircuit(t *testing.T) {
	fx := seedBudgetFixture(t)
	presets, err := fx.db.ListFlowPresets(fx.processID, true)
	testutil.MustNoErr(t, err, "list presets")
	for _, p := range presets {
		if err := fx.db.ArchiveFlowPreset(p.ID); err != nil {
			t.Fatalf("archive %d: %v", p.ID, err)
		}
	}

	claims := fx.svc.liveClaimsByStyle(fx.processID)

	// The lazy node list is passed in as the service passes it, inside the
	// count: a read of it here would show.
	fx.counter.Reset()
	withPresets := fx.svc.composerPresets(fx.processID, claims,
		func() []processes.Node { return fx.svc.processNodes(fx.processID) }, nil, composerStation)
	if n := fx.counter.Count(); n > 1 {
		t.Errorf("a process with no presets issues %d queries building its (empty) strip, want 1 — "+
			"the list read itself and nothing else. A node list read for the card ORDER, on a "+
			"process with no cards, is the one this pin exists to catch", n)
	}
	if withPresets != nil {
		t.Errorf("a process with no live presets offered %d cards", len(withPresets))
	}
}

// TestStationView_BuildsInOnePass is the whole-view number, so a regression
// anywhere on the poll path shows up even if the composer block itself is
// still inside its budget.
func TestStationView_BuildsInOnePass(t *testing.T) {
	const budget = stationPollQueryBudget
	fx := seedBudgetFixture(t)

	fx.counter.Reset()
	if _, err := fx.svc.BuildView(context.Background(), fx.stationID); err != nil {
		t.Fatalf("BuildView: %v", err)
	}
	if n := fx.counter.Count(); n > budget {
		t.Errorf("a station poll issues %d queries, budget %d", n, budget)
	} else {
		t.Logf("station poll: %d queries, budget %d", n, budget)
	}

	// The next poll does not read the curtained nodes again: the set is held
	// until process_nodes is written.
	fx.counter.Reset()
	if _, err := fx.svc.BuildView(context.Background(), fx.stationID); err != nil {
		t.Fatalf("BuildView: %v", err)
	}
	if n := fx.counter.Count(); n != stationSteadyPollQueryBudget {
		t.Errorf("a second station poll issues %d queries, want exactly %d - the curtained-node "+
			"read is back on every poll", n, stationSteadyPollQueryBudget)
	}
}

// stationPollQueryBudget is the ceiling on a board's first poll at the budget
// fixture's plant: the board's own reads plus the picker block's three,
// and no cell picture (its own endpoint reads it when its version moves). The
// fixture's claims do not require the curtain, so the curtained-nodes read,
// which a plant that flags its styles pays on the first poll, is not in it.
// The first poll makes the fixture's seats, each with its seat-created row.
const stationPollQueryBudget = 33

// stationSteadyPollQueryBudget is every poll after the first at the same
// fixture, held exactly: the first also materialises runtime rows and reads
// the curtained nodes, and neither repeats.
const stationSteadyPollQueryBudget = 17

// stationViewByteBudget is the whole view's serialised size, pre-gzip, at the
// budget fixture's plant: a ceiling with the headroom printed, not a golden,
// so what it catches is a field arriving on the poll anywhere in the view.
const stationViewByteBudget = 40 * 1024

// TestStationView_ByteBudget holds stationViewByteBudget;
// TestStationView_CarriesAVersionAndNoPicture holds the picture off the poll.
func TestStationView_ByteBudget(t *testing.T) {
	fx := seedBudgetFixture(t)

	view, err := fx.svc.BuildView(context.Background(), fx.stationID)
	testutil.MustNoErr(t, err, "BuildView")
	n := len(mustJSON(t, view))
	if n > stationViewByteBudget {
		t.Errorf("the station view serialises to %d bytes, budget %d (%d over).\n"+
			"  Pre-gzip, and per board every 500 ms while events flow: what the Pi pays is "+
			"the marshalling and what the HMI pays is the parse.", n, stationViewByteBudget, n-stationViewByteBudget)
	}
	t.Logf("station view: %d bytes, budget %d, headroom %d (%.1f%%)",
		n, stationViewByteBudget, stationViewByteBudget-n,
		100*float64(stationViewByteBudget-n)/float64(stationViewByteBudget))
}

// TestStationView_CarriesAVersionAndNoPicture: an idle poll carries the
// picture's version and no picture, and runs neither of the picture's two
// queries; a byte budget alone would pass a picture that only got smaller.
func TestStationView_CarriesAVersionAndNoPicture(t *testing.T) {
	fx := seedBudgetFixture(t)

	fx.counter.Reset()
	view, err := fx.svc.BuildView(context.Background(), fx.stationID)
	testutil.MustNoErr(t, err, "BuildView")
	if view.CellVersion == "" {
		t.Error("the poll carries no cell-picture version; the page has nothing to compare and " +
			"would either never fetch the picture or fetch it on every poll")
	}
	raw := string(mustJSON(t, view))
	if strings.Contains(raw, `"cell":`) {
		t.Error(`the view carries a "cell" object again — the picture is back on the poll`)
	}
	// Neither query, held as an exact count: the counter does not name
	// statements (store/query_count.go), so equality is what catches one
	// coming back beside another's removal.
	if n := fx.counter.Count(); n != stationPollQueryBudget {
		t.Errorf("a station poll issues %d queries, want exactly %d.\n"+
			"  Two left this path with the cell picture: the process's node list, and the "+
			"partner-slot scan over every live claim (ListBackPositionNames).\n"+
			"  If you REMOVED one, lower stationPollQueryBudget and say so. If you added "+
			"one, it is on every poll of every board at 500 ms.", n, stationPollQueryBudget)
	}
}
