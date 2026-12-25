package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/catalog"
)

// The budget fixture is a press at plant size: 40 styles of 6 positions, 3
// presets, 600 changeovers, 250 catalog rows, 12 routing rows and a scene in
// the geometry cache, since the station view's golden (no styles, no scene)
// would hold only the empty case. The budgets count queries and pre-gzip JSON
// bytes: gzip shrinks near-identical style blocks about 30 times and hides the
// growth the Pi pays to marshal.

const (
	budgetStyles    = 40
	budgetPositions = 6
	budgetCatalog   = 250
	budgetChangeovs = 600
	budgetPresets   = 3
	budgetRouting   = 12
)

type budgetFixture struct {
	db        *store.DB
	counter   *store.QueryCounter
	svc       *StationService
	processID int64
	stationID int64
}

// The budget fixture is seeded once into a template file and copied per test:
// about 1,100 inserts and a migration chain, identical every time, asked for
// by ten tests. It is internal/testdb's pattern (Open copies a migrated
// template) for the one seeded template. The ids are captured with the
// template: a copy is the same bytes, so its process and station are the
// seed's.
var (
	budgetTemplateOnce    sync.Once
	budgetTemplatePath    string
	budgetTemplateProcess int64
	budgetTemplateStation int64
	budgetTemplateErr     error
)

// seedBudgetFixture builds the budget press, on a counting store.
func seedBudgetFixture(t *testing.T) budgetFixture {
	t.Helper()
	fx := scenefixtures.A()
	// The sentinel is set before the build: a template that dies half-built
	// (t.Fatalf is runtime.Goexit) leaves the Once done, and the other tests
	// then name the one that carries the real message.
	budgetTemplateOnce.Do(func() {
		budgetTemplateErr = errors.New("the template build did not finish; the first failing test in this package has the reason")
		buildBudgetTemplate(t, fx)
		budgetTemplateErr = nil
	})
	testutil.MustNoErr(t, budgetTemplateErr, "budget fixture")
	path := filepath.Join(t.TempDir(), "budget.db")
	blob, err := os.ReadFile(budgetTemplatePath)
	testutil.MustNoErr(t, err, "read budget template")
	testutil.MustNoErr(t, os.WriteFile(path, blob, 0o600), "copy budget template")
	// OpenCounting opens the store as production does; over a migrated copy
	// the runner writes nothing and verifySchema still fails a bad template.
	db, counter, err := store.OpenCounting(path)
	testutil.MustNoErr(t, err, "OpenCounting")
	t.Cleanup(func() { _ = db.Close() })

	svc := NewStationService(db)
	geom := testdb.SceneGeometryOf(fx)
	svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return geom })
	groups := testdb.GroupsOf(fx)
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return groups })

	counter.Reset()
	return budgetFixture{
		db: db, counter: counter, svc: svc,
		processID: budgetTemplateProcess, stationID: budgetTemplateStation,
	}
}

// buildBudgetTemplate writes the seeded press to a file the copies are taken
// from. Called once, under budgetTemplateOnce.
func buildBudgetTemplate(t *testing.T, fx scenefixtures.Plant) {
	t.Helper()
	dir, err := os.MkdirTemp("", "shingo-edge-budget-tpl-*")
	testutil.MustNoErr(t, err, "budget template dir")
	path := filepath.Join(dir, "budget.db")
	// Open, not OpenMigrated: this is the one that RUNS the migration chain.
	// The copies below are already carrying its schema.
	db, err := store.Open(path)
	testutil.MustNoErr(t, err, "open budget template")
	defer func() {
		testutil.MustNoErr(t, db.Close(), "close budget template")
	}()

	seeded := testdb.SeedPlant(t, db, fx, "Press A1")

	// The catalog, up to 250 rows: a claim resolves its capacity from this on
	// every read, so its size is part of what the claim read costs. Seeded
	// from 0 so every BUDGET-PART code a claim below names has a row: a
	// missing one resolves to capacity 0 and logs, a different fixture.
	budgetParts := budgetCatalog - len(fx.PayloadCatalog)
	for i := 0; i < budgetParts; i++ {
		code := fmt.Sprintf("BUDGET-PART-%04d", i)
		// An explicit ID: the catalog is keyed by Core's id, so a run of
		// entries left at zero is one row overwritten 227 times.
		if err := db.UpsertPayloadCatalog(&catalog.CatalogEntry{
			ID: int64(100000 + i), Name: code, Code: code, UOPCapacity: 24,
		}); err != nil {
			t.Fatalf("catalog %s: %v", code, err)
		}
	}

	// Six positions per style, taken from the press's own positions.
	nodes, err := db.ListProcessNodesByProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "list nodes")
	var positions []string
	for _, n := range nodes {
		if len(positions) < budgetPositions {
			positions = append(positions, n.CoreNodeName)
		}
	}
	if len(positions) < budgetPositions {
		t.Fatalf("fixture has %d positions, need %d", len(positions), budgetPositions)
	}

	// A template claim off the fixture, so every seeded row is a shape a real
	// plant already runs and the validator already passes, not one invented here.
	existing, err := db.ListStylesByProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "list styles")
	tmplClaims, err := db.ListStyleNodeClaims(existing[0].ID)
	if err != nil || len(tmplClaims) == 0 {
		t.Fatalf("template claims: %v (%d)", err, len(tmplClaims))
	}
	tmpl := domain.InputFromClaim(tmplClaims[0])

	styleIDs := make([]int64, 0, budgetStyles)
	for _, s := range existing {
		styleIDs = append(styleIDs, s.ID)
	}
	for i := len(existing); i < budgetStyles; i++ {
		name := fmt.Sprintf("BUDGET STYLE %02d", i)
		id, err := db.CreateStyle(name, fmt.Sprintf("CAT%04d", i), seeded.ProcessID)
		if err != nil {
			t.Fatalf("create style %s: %v", name, err)
		}
		styleIDs = append(styleIDs, id)
	}
	// Every style gets the full six, the plant rows included, so the claim
	// count is 40x6 and not ten real ones plus thirty synthetic.
	for _, sid := range styleIDs {
		for p, node := range positions {
			in := tmpl
			in.StyleID = sid
			in.CoreNodeName = node
			in.PayloadCode = fmt.Sprintf("BUDGET-PART-%04d", (int(sid)*budgetPositions+p)%budgetParts)
			if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in); err != nil {
				t.Fatalf("claim %s on style %d: %v", node, sid, err)
			}
		}
	}

	// 600 changeovers. Written directly: the point is the read, and the
	// service Create would also mint node tasks and runtime rows the history
	// read never looks at.
	for i := 0; i < budgetChangeovs; i++ {
		to := styleIDs[i%len(styleIDs)]
		from := styleIDs[(i+1)%len(styleIDs)]
		started := fmt.Sprintf("2026-%02d-%02d %02d:%02d:00", 1+(i%9), 1+(i%28), i%24, i%60)
		if _, err := db.Exec(`INSERT INTO process_changeovers
			(process_id, from_style_id, to_style_id, state, started_at, completed_at)
			VALUES (?,?,?,'completed',?,?)`,
			seeded.ProcessID, from, to, started, started); err != nil {
			t.Fatalf("changeover %d: %v", i, err)
		}
	}

	// 12 routing rows, enabled — an adopted set, the state a press in
	// production is in.
	roles := []string{domain.RoutingRoleSource, domain.RoutingRoleStaging, domain.RoutingRoleDestination}
	for i := 0; i < budgetRouting; i++ {
		id, err := db.UpsertRoutingNode(domain.CoreNodeKinds{}, domain.RoutingNodeInput{
			ProcessID:    seeded.ProcessID,
			CoreNodeName: fmt.Sprintf("SMN_%02d", 10+i),
			Role:         roles[i%len(roles)],
			Sequence:     i,
			Enabled:      true,
			Origin:       domain.RoutingOriginEngineer,
			CalledBy:     "budget",
		})
		if err != nil {
			t.Fatalf("routing %d: %v", i, err)
		}
		if err := db.SetRoutingNodeEnabled(domain.CoreNodeKinds{}, seeded.ProcessID, id, true, "budget"); err != nil {
			t.Fatalf("enable routing %d: %v", i, err)
		}
	}

	// Three presets.
	for i := 0; i < budgetPresets; i++ {
		// Complete rows, as a recipe saves only rows its mode can run: a back
		// position each, the set's source (SMN_10, the first row) and its
		// destination (SMN_12, the third).
		cells := []domain.FlowCell{
			{CoreNodeName: positions[0], Role: tmpl.Role, SwapMode: tmpl.SwapMode,
				PairedCoreNode: positions[2], InboundSource: "SMN_10", OutboundDestination: "SMN_12"},
			{CoreNodeName: positions[1], Role: tmpl.Role, SwapMode: tmpl.SwapMode,
				PairedCoreNode: positions[3], InboundSource: "SMN_10", OutboundDestination: "SMN_12"},
		}
		shape, err := json.Marshal(map[string]any{"cells": cells})
		testutil.MustNoErr(t, err, "marshal preset")
		if _, err := db.CreateFlowPreset(domain.FlowPresetInput{
			ProcessID: seeded.ProcessID,
			Name:      fmt.Sprintf("Budget shape %d", i),
			FlowJSON:  string(shape),
			CreatedBy: "budget",
		}); err != nil {
			t.Fatalf("preset %d: %v", i, err)
		}
	}

	var stationID int64
	for _, id := range seeded.Stations {
		if stationID == 0 || id < stationID {
			stationID = id
		}
	}
	if stationID == 0 {
		t.Fatalf("fixture seeded no operator station")
	}

	budgetTemplatePath = path
	budgetTemplateProcess = seeded.ProcessID
	budgetTemplateStation = stationID
}

// mustJSON marshals or fails the test. A measurement taken from a failed
// marshal is a zero and would be reported as a very good number.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	return raw
}
