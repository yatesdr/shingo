//go:build docker

package www

import (
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
)

// The Global Parameter tab's doors, exercised end-to-end through the REAL
// engine and a REAL Postgres (the house convention: no handrolled mocks
// where the interfaces already exist). The fleet is the simulator wrapped
// with the one capability under test, answering the sanitized live fixture
// — the #11400 shape measured at both plants 2026-12-10.

// fakeGlobalParamsFleet implements fleet.GlobalParamsReader over the
// simulator backend, recording relay starts and optionally blocking inside
// a read so the single-flight door can be observed.
type fakeGlobalParamsFleet struct {
	*simulator.SimulatorBackend

	mu    sync.Mutex
	raw   []byte
	err   error
	calls []time.Time
	block chan struct{}
}

var _ fleet.Backend = (*fakeGlobalParamsFleet)(nil)
var _ fleet.GlobalParamsReader = (*fakeGlobalParamsFleet)(nil)

func (f *fakeGlobalParamsFleet) ReadGlobalParams(string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, time.Now())
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	return f.raw, f.err
}

func globalParamsFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("../globalparams/testdata/amr02-sjvsw600-1400.json")
	testutil.MustNoErr(t, err, "read fixture")
	return raw
}

// testHandlersWithGlobalParamsFleet mirrors testHandlersWithDeviceConfigFleet.
func testHandlersWithGlobalParamsFleet(t *testing.T) (*Handlers, *store.DB, *fakeGlobalParamsFleet) {
	t.Helper()

	db := testdb.Open(t)
	sim := &fakeGlobalParamsFleet{SimulatorBackend: simulator.New()}

	cfg := config.Defaults()
	cfg.Messaging.StationID = "test-www"

	eng := engine.New(engine.Config{
		AppConfig: cfg,
		DB:        db,
		Fleet:     sim,
		MsgClient: nil,
		LogFunc:   t.Logf,
	})
	eng.Start()
	t.Cleanup(func() { eng.Stop() })

	hub := NewEventHub()
	hub.Start()
	t.Cleanup(func() { hub.Stop() })

	dbgLog, err := debuglog.New(64, nil)
	testutil.MustNoErr(t, err, "debuglog")

	h := &Handlers{
		engine:        eng,
		orchestration: eng,
		sessions:      newSessionStore("test-secret"),
		tmpls:         make(map[string]*template.Template),
		eventHub:      hub,
		debugLog:      dbgLog,
	}
	return h, db, sim
}

// TestGlobalParamsPull_EndToEnd: one POST through the real engine stores the
// FULL flattened set (option B — 552 rows, not 22), the response carries the
// rows with display names and the measured modified count, and the public
// GET shows the pulled robot as a column with can_pull true.
func TestGlobalParamsPull_EndToEnd(t *testing.T) {
	h, db, sim := testHandlersWithGlobalParamsFleet(t)
	sim.raw = globalParamsFixture(t)

	rec := postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{"vehicle": "AMR-01"})
	if rec.Code != http.StatusOK {
		t.Fatalf("pull: %d %s", rec.Code, rec.Body.String())
	}
	var pulled struct {
		Vehicle  string `json:"vehicle"`
		Params   int    `json:"params"`
		Modified int    `json:"modified"`
		Rows     []struct {
			Display string `json:"display"`
		} `json:"rows"`
	}
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&pulled), "decode pull response")
	if pulled.Params != 552 {
		t.Errorf("params = %d, want the measured 552 (the FULL set is stored)", pulled.Params)
	}
	if pulled.Modified != 22 {
		t.Errorf("modified = %d, want the measured 22", pulled.Modified)
	}
	if len(pulled.Rows) != 552 {
		t.Errorf("rows in response = %d, want 552 (incremental rendering needs the set)", len(pulled.Rows))
	}
	// The collision rule rides along on every row: ModbusIP/ModbusPort
	// qualified (measured 5), unique names bare.
	qualified := 0
	for _, r := range pulled.Rows {
		if strings.Contains(r.Display, " (") {
			qualified++
		}
	}
	if qualified != 5 {
		t.Errorf("qualified display names = %d, want the ModbusIP x2 + ModbusPort x3 = 5", qualified)
	}

	var stored string
	err := db.DB.QueryRow(`SELECT params::text FROM robot_globalparams_pulls`).Scan(&stored)
	testutil.MustNoErr(t, err, "read stored pull")
	if len(stored) < 1000 {
		t.Errorf("stored params suspiciously small (%d chars) — the full set must persist", len(stored))
	}

	// The public GET: the pulled robot is a column, the fleet lists pull
	// candidates, can_pull is true, and the rows carry (value, default) pairs.
	grec := getPlain(t, h.apiRobotGlobalParams, "/api/robots/global-params")
	if grec.Code != http.StatusOK {
		t.Fatalf("GET view: %d %s", grec.Code, grec.Body.String())
	}
	var view struct {
		CanPull  bool     `json:"can_pull"`
		Vehicles []string `json:"vehicles"`
		Fleet    []string `json:"fleet"`
		Rows     []struct {
			Display string `json:"display"`
			Cells   map[string]struct {
				V string `json:"v"`
				D string `json:"d"`
			} `json:"cells"`
		} `json:"rows"`
	}
	testutil.MustNoErr(t, json.NewDecoder(grec.Body).Decode(&view), "decode view")
	if !view.CanPull {
		t.Error("can_pull false on a fleet that implements GlobalParamsReader")
	}
	if len(view.Vehicles) != 1 || view.Vehicles[0] != "AMR-01" {
		t.Errorf("vehicles = %v, want [AMR-01] (pulled robots only)", view.Vehicles)
	}
	// Fleet is the cache's robots (the pull loop's walk list). The cache
	// fills from the engine's poll loop, which is asynchronous — this test
	// pins the CONTRACT, not a race: fleet is exactly the cached vehicles,
	// nothing invented, and the pulled column exists regardless (the page's
	// walk falls back to it when the cache is empty).
	cached := map[string]bool{}
	for _, rs := range h.engine.GetAllCachedRobots() {
		if rs.VehicleID != "" {
			cached[rs.VehicleID] = true
		}
	}
	if len(view.Fleet) != len(cached) {
		t.Errorf("fleet walk list = %v, want exactly the cached robots %v", view.Fleet, cached)
	}
	for _, x := range view.Fleet {
		if !cached[x] {
			t.Errorf("fleet lists %q, which the cache does not — the walk list must be the cache, nothing invented", x)
		}
	}
	if len(view.Rows) != 552 {
		t.Errorf("view rows = %d, want 552", len(view.Rows))
	}
	var maxSpeed *struct {
		Display string `json:"display"`
		Cells   map[string]struct {
			V string `json:"v"`
			D string `json:"d"`
		} `json:"cells"`
	}
	for i := range view.Rows {
		if view.Rows[i].Display == "MaxSpeed" {
			maxSpeed = &view.Rows[i]
		}
	}
	if maxSpeed == nil {
		t.Fatal("no MaxSpeed row in the view")
	}
	cell := maxSpeed.Cells["AMR-01"]
	if cell.V != "0.33" || cell.D != "1" {
		t.Errorf("MaxSpeed cell = %+v, want v=0.33 d=1 (the measured pair)", cell)
	}
}

// TestGlobalParamsPull_RequiresCapability: the plain simulator (no
// GlobalParamsReader) is a degraded tab, answered 501 — never an error body
// pretending to be data.
func TestGlobalParamsPull_RequiresCapability(t *testing.T) {
	h, _ := testHandlers(t) // simulator fleet: no GlobalParamsReader
	rec := postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{"vehicle": "AMR-01"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("pull without capability: %d %s, want 501", rec.Code, rec.Body.String())
	}
}

// TestGlobalParamsPull_SingleFlight: a second POST while one pull is inside
// the relay gets 409; the holder completes untouched.
func TestGlobalParamsPull_SingleFlight(t *testing.T) {
	h, _, sim := testHandlersWithGlobalParamsFleet(t)
	sim.raw = globalParamsFixture(t)
	sim.block = make(chan struct{})

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{"vehicle": "AMR-01"})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sim.mu.Lock()
		n := len(sim.calls)
		sim.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{"vehicle": "AMR-02"})
	if rec.Code != http.StatusConflict {
		close(sim.block)
		t.Fatalf("second pull while one runs: %d %s, want 409", rec.Code, rec.Body.String())
	}
	close(sim.block)
	out := <-done
	if out.Code != http.StatusOK {
		t.Fatalf("holder's pull failed: %d %s", out.Code, out.Body.String())
	}
}

// TestGlobalParamsView_SkipsACorruptRow: one robot's stored params fail to
// decode (out-of-band corruption — the app's own writes always marshal), and
// the GET still serves the tab with the good robot's column rather than
// 500ing for every user (round 1, indigo-kestrel #3).
func TestGlobalParamsView_SkipsACorruptRow(t *testing.T) {
	h, db, sim := testHandlersWithGlobalParamsFleet(t)
	sim.raw = globalParamsFixture(t)

	rec := postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{"vehicle": "AMR-01"})
	if rec.Code != http.StatusOK {
		t.Fatalf("pull: %d %s", rec.Code, rec.Body.String())
	}
	// Corrupt AMR-02's row directly: an insert the app would never make —
	// valid JSONB (an object, where the app writes an array of rows), so the
	// row passes the column's type and fails only at the decode the service
	// guards.
	_, err := db.DB.Exec(`INSERT INTO robot_globalparams_pulls (vehicle_id, pulled_at, raw_sha256, params)
		VALUES ('AMR-02', now(), 'sha', '{"not":"an array of rows"}')`)
	testutil.MustNoErr(t, err, "insert corrupt row")

	grec := getPlain(t, h.apiRobotGlobalParams, "/api/robots/global-params")
	if grec.Code != http.StatusOK {
		t.Fatalf("GET with a corrupt row: %d %s, want 200 with the good column", grec.Code, grec.Body.String())
	}
	var view struct {
		Vehicles []string `json:"vehicles"`
	}
	testutil.MustNoErr(t, json.NewDecoder(grec.Body).Decode(&view), "decode view")
	for _, v := range view.Vehicles {
		if v == "AMR-02" {
			t.Errorf("AMR-02 kept a column from a corrupt row; it should be skipped, not served")
		}
	}
	if len(view.Vehicles) != 1 || view.Vehicles[0] != "AMR-01" {
		t.Errorf("vehicles = %v, want [AMR-01] only", view.Vehicles)
	}
}

// TestGlobalParamsPull_BadBody: a body without a vehicle is a 400, not a
// pull of vehicle "".
func TestGlobalParamsPull_BadBody(t *testing.T) {
	h, _, sim := testHandlersWithGlobalParamsFleet(t)
	sim.raw = globalParamsFixture(t)
	rec := postJSON(t, h.apiRobotGlobalParamsPull, "/api/robots/global-params/pull", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty vehicle: %d %s, want 400", rec.Code, rec.Body.String())
	}
}
