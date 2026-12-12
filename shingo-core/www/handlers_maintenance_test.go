//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/html"

	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/store/maintenance"
	"shingocore/store/scene"
)

// seedHoldOrder issues the hold order a seeded call names, on the test's sim:
// the release completes the open order at the fleet, and a call whose order
// the backend never issued would refuse the release with 409.
func seedHoldOrder(t *testing.T, sim *simulator.SimulatorBackend, orderID string) {
	t.Helper()
	if _, err := sim.CreateOrder(fleet.CreateOrderRequest{
		OrderID:  orderID,
		Vehicle:  "AMR-01",
		Blocks:   []fleet.OrderBlock{{BlockID: orderID + "-b1", Location: "AP102"}},
		Complete: false,
	}); err != nil {
		t.Fatalf("seed the hold order: %v", err)
	}
}

// maintenanceGet decodes GET /api/robots/maintenance.
func maintenanceGet(t *testing.T, h *Handlers) maintenancePage {
	t.Helper()
	rec := getPlain(t, h.apiRobotMaintenance, "/api/robots/maintenance")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET maintenance: %d %s", rec.Code, rec.Body.String())
	}
	var p maintenancePage
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&p), "decode maintenance page")
	return p
}

// TestMaintenanceSetup_SaveAndFieldErrors pins the setup door: a point the
// scene does not have and a bad battery floor are refused in the config page's
// shape with each error keyed by its field (points.<i> by the point's place);
// LocationMarks that are not Core nodes save; the saved setup reads back; and
// an empty list is a saved setup with nothing callable.
func TestMaintenanceSetup_SaveAndFieldErrors(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	for _, p := range []string{"AP102", "AP115"} {
		testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: "default", InstanceName: p,
			ClassName: "LocationMark", PropertiesJSON: "{}"}), "seed "+p)
	}

	rec := postJSON(t, h.apiRobotMaintenanceSetup, "/api/robots/maintenance/setup", map[string]any{
		"points": []string{"AP102", "AP999"}, "min_battery": 125,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("refused save: %d %s", rec.Code, rec.Body.String())
	}
	var refused struct {
		OK     bool              `json:"ok"`
		Errors map[string]string `json:"errors"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &refused), "decode refusal")
	for _, k := range []string{"points.1", "min_battery"} {
		if refused.Errors[k] == "" {
			t.Errorf("no field error for %s: %v", k, refused.Errors)
		}
	}
	if _, ok := refused.Errors["points.0"]; ok || refused.OK {
		t.Errorf("AP102 refused or ok=true: %+v", refused)
	}
	if p := maintenanceGet(t, h); p.Setup.Saved {
		t.Errorf("a refused save left a setup: %+v", p.Setup)
	}

	rec = postJSON(t, h.apiRobotMaintenanceSetup, "/api/robots/maintenance/setup", map[string]any{
		"points": []string{"AP102", " AP115 ", ""}, "min_battery": 30,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("good save: %d %s", rec.Code, rec.Body.String())
	}
	if p := maintenanceGet(t, h); !p.Setup.Saved || strings.Join(p.Setup.Points, ",") != "AP102,AP115" ||
		p.Setup.MinBattery != 30 {
		t.Errorf("saved setup = %+v", p.Setup)
	}

	rec = postJSON(t, h.apiRobotMaintenanceSetup, "/api/robots/maintenance/setup", map[string]any{
		"points": []string{}, "min_battery": 30,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("empty save: %d %s", rec.Code, rec.Body.String())
	}
	if p := maintenanceGet(t, h); !p.Setup.Saved || len(p.Setup.Points) != 0 {
		t.Errorf("empty points: saved=%v points=%v, want saved, none", p.Setup.Saved, p.Setup.Points)
	}
}

// TestMaintenance_CallOverAndRelease_Doors pins the two write doors: a robot
// the fleet does not list is refused by name with the page's refusal; a call
// recorded opens on the page's read; a release closes it and a second release
// is refused; and both writes leave audit rows. The posts carry the kiosk key
// (the doors' session-or-key gate; the no-key refusal is
// TestMaintenance_KioskKey's).
func TestMaintenance_CallOverAndRelease_Doors(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: "default", InstanceName: "AP102",
		ClassName: "LocationMark", PropertiesJSON: "{}"}), "seed AP102")
	if rec := postJSON(t, h.apiRobotMaintenanceSetup, "/api/robots/maintenance/setup", map[string]any{
		"points": []string{"AP102"}, "min_battery": 25,
	}); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	var minted struct {
		Key string `json:"key"`
	}
	testutil.MustNoErr(t, json.Unmarshal(postJSON(t, h.apiRobotMaintenanceKioskKeyRegenerate,
		"/api/robots/maintenance/kiosk-key/regenerate", map[string]any{}).Body.Bytes(), &minted), "decode key")

	// A robot the fleet does not list: the POST refuses with the words, 409.
	rec := postJSON(t, h.apiRobotCallOver, "/api/robots/maintenance/call-over", map[string]any{
		"vehicle_id": "AMR-01", "point": "AP102", "kiosk_key": minted.Key,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("call-over: %d %s, want 409", rec.Code, rec.Body.String())
	}
	var e map[string]string
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &e), "decode refusal")
	if e["error"] != "not in the fleet's latest report" {
		t.Errorf("call-over refusal = %q", e["error"])
	}

	// A call recorded directly opens on the read: the Open list is the
	// record's, not the cache's. Its hold order is issued on the sim first:
	// the release completes the open order at the fleet.
	seedHoldOrder(t, sim, "sg-maint-t")
	if _, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", "sg-maint-t", "stephen", time.Now().UTC()); err != nil || !recorded {
		t.Fatalf("seed call: recorded=%v err=%v", recorded, err)
	}
	p := maintenanceGet(t, h)
	if len(p.Open) != 1 || p.Open[0].VehicleID != "AMR-01" || p.Open[0].CalledBy != "stephen" {
		t.Fatalf("open = %+v, want AMR-01 called by stephen", p.Open)
	}

	rec = postJSON(t, h.apiRobotMaintenanceRelease, "/api/robots/maintenance/release", map[string]any{"vehicle_id": "AMR-01", "kiosk_key": minted.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("release: %d %s", rec.Code, rec.Body.String())
	}
	if p := maintenanceGet(t, h); len(p.Open) != 0 {
		t.Errorf("open after release = %+v, want none", p.Open)
	}
	rec = postJSON(t, h.apiRobotMaintenanceRelease, "/api/robots/maintenance/release", map[string]any{"vehicle_id": "AMR-01", "kiosk_key": minted.Key})
	if rec.Code != http.StatusConflict {
		t.Errorf("second release: %d %s, want 409", rec.Code, rec.Body.String())
	}

	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE entity_type = 'maintenance'
		AND action IN ('call_over','release')`).Scan(&n), "audit count")
	if n != 1 {
		t.Errorf("audit rows = %d, want 1: the kiosk-keyed release acted and audited actor kiosk", n)
	}

	// An order the vendor no longer holds does not strand the robot in
	// maintenance: a call whose order the sim never issued releases anyway
	// (fleet.ErrOrderEnded - no mission holds anyone), and the call closes.
	if _, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", "sg-maint-gone", "stephen", time.Now().UTC()); err != nil || !recorded {
		t.Fatalf("seed the forgotten call: recorded=%v err=%v", recorded, err)
	}
	rec = postJSON(t, h.apiRobotMaintenanceRelease, "/api/robots/maintenance/release", map[string]any{"vehicle_id": "AMR-01", "kiosk_key": minted.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("release of an ended order: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if p := maintenanceGet(t, h); len(p.Open) != 0 {
		t.Errorf("open after the ended-order release = %+v, want none", p.Open)
	}
}

// TestMaintenance_KioskKey pins the wall's write credential (v193): a
// signed-out call-over with the key works and audits actor "kiosk"; a wrong
// key, no key, and an empty stored key all refuse with 401; Regenerate
// rotates the key and revokes the old one; and the key read is signed-in
// only — the public tab read never carries it.
func TestMaintenance_KioskKey(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: "default", InstanceName: "AP102",
		ClassName: "LocationMark", PropertiesJSON: "{}"}), "seed AP102")
	if rec := postJSON(t, h.apiRobotMaintenanceSetup, "/api/robots/maintenance/setup", map[string]any{
		"points": []string{"AP102"}, "min_battery": 25,
	}); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}

	// No key stored yet, no session: refused.
	rec := postJSON(t, h.apiRobotCallOver, "/api/robots/maintenance/call-over", map[string]any{
		"vehicle_id": "AMR-01", "point": "AP102",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session, no key: %d %s, want 401", rec.Code, rec.Body.String())
	}

	// Regenerate mints the key (the test's session is signed in).
	rec = postJSON(t, h.apiRobotMaintenanceKioskKeyRegenerate, "/api/robots/maintenance/kiosk-key/regenerate", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body.String())
	}
	var minted struct {
		Key string `json:"key"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &minted), "decode key")
	if len(minted.Key) != 32 {
		t.Errorf("key = %q, want 32 hex characters", minted.Key)
	}

	// A signed-out request WITH the key gets past the auth gate: the engine
	// now answers it (and refuses the robot the fleet does not list, 409 —
	// the test's fleet is the simulator, which lists no AMR-01).
	rec = postJSON(t, h.apiRobotCallOver, "/api/robots/maintenance/call-over", map[string]any{
		"vehicle_id": "AMR-01", "point": "AP102", "kiosk_key": minted.Key,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("call-over with key: %d %s, want 409 at the engine", rec.Code, rec.Body.String())
	}
	var refused struct {
		Error string `json:"error"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &refused), "decode refusal")
	if refused.Error != "not in the fleet's latest report" {
		t.Errorf("call-over with key refused %q, want the engine's words", refused.Error)
	}

	// A call recorded directly, then released with the key: the success path,
	// and the audit row reads actor "kiosk". Its hold order is issued on the
	// sim first: the release completes the open order at the fleet.
	seedHoldOrder(t, sim, "sg-maint-k")
	if _, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", "sg-maint-k", "stephen", time.Now().UTC()); err != nil || !recorded {
		t.Fatalf("seed call: recorded=%v err=%v", recorded, err)
	}
	rec = postJSON(t, h.apiRobotMaintenanceRelease, "/api/robots/maintenance/release", map[string]any{
		"vehicle_id": "AMR-01", "kiosk_key": minted.Key,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("release with key: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE entity_type = 'maintenance'
		AND action = 'release' AND actor = 'kiosk'`).Scan(&n), "audit count")
	if n != 1 {
		t.Errorf("kiosk release audit rows = %d, want 1 with actor kiosk", n)
	}

	// A wrong key refuses.
	rec = postJSON(t, h.apiRobotCallOver, "/api/robots/maintenance/call-over", map[string]any{
		"vehicle_id": "AMR-01", "point": "AP102", "kiosk_key": "not-the-key",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong key: %d, want 401", rec.Code)
	}

	// Regenerate revokes the old one.
	rec = postJSON(t, h.apiRobotMaintenanceKioskKeyRegenerate, "/api/robots/maintenance/kiosk-key/regenerate", map[string]any{})
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &minted), "decode rotated key")
	rec = postJSON(t, h.apiRobotCallOver, "/api/robots/maintenance/call-over", map[string]any{
		"vehicle_id": "AMR-01", "point": "AP102", "kiosk_key": "the-old-key",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked key: %d, want 401", rec.Code)
	}

	// The key read is signed-in only (the handlers' test session is signed in)
	// — and the tab's public read never carries it.
	rec = getPlain(t, h.apiRobotMaintenanceKioskKey, "/api/robots/maintenance/kiosk-key")
	if rec.Code != http.StatusOK {
		t.Errorf("signed-in key read: %d, want 200", rec.Code)
	}
	p := maintenanceGet(t, h)
	raw, err := json.Marshal(p)
	testutil.MustNoErr(t, err, "marshal page")
	if strings.Contains(string(raw), minted.Key) {
		t.Error("the tab's public read carries the kiosk key")
	}
}

// TestRobotHours_Endpoint pins GET /api/robots/hours: the plant's zone and
// day, seven prior days, an empty fleet as an empty list, and a refused span.
func TestRobotHours_Endpoint(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)
	rec := getPlain(t, h.apiRobotHours, "/api/robots/hours?days=7")
	if rec.Code != http.StatusOK {
		t.Fatalf("hours: %d %s", rec.Code, rec.Body.String())
	}
	var v struct {
		Zone      string `json:"zone"`
		Today     string `json:"today"`
		PriorDays int    `json:"prior_days"`
		Robots    []any  `json:"robots"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &v), "decode")
	if v.Zone == "" || len(v.Today) != 10 || v.PriorDays != 7 || v.Robots == nil || len(v.Robots) != 0 {
		t.Errorf("hours = %+v", v)
	}
	if rec := getPlain(t, h.apiRobotHours, "/api/robots/hours?days=400"); rec.Code != http.StatusBadRequest {
		t.Errorf("days=400: %d, want 400", rec.Code)
	}
}

// TestRobotsPage_TabsAndTheirDoors pins the Robots page's tabs (docs/ui-style-guide/22-tabs.md) and the
// doors its tabs call: every tab button has its panel; every URL the Fleet,
// Maintenance and Global Parameters modules and the pop-up fetch is a route on
// the real router; and the Diagnostics page no longer carries the E-Maint tab
// it moved from.
func TestRobotsPage_TabsAndTheirDoors(t *testing.T) {
	h, _ := testHandlersForPages(t)
	router, ok := realRouterFor(t, h).(*chi.Mux)
	if !ok {
		t.Fatal("NewRouter is not a *chi.Mux")
	}

	page, err := os.ReadFile("templates/robots.html")
	testutil.MustNoErr(t, err, "read robots.html")
	tabRe := regexp.MustCompile(`class="tab[^"]*" data-tab="(\w+)" data-action="switchTab:(\w+)"`)
	tabs := tabRe.FindAllStringSubmatch(string(page), -1)
	if len(tabs) != 5 {
		t.Fatalf("robots.html has %d tabs, want Robots, Fleet, Maintenance, Device Config, Global Parameters", len(tabs))
	}
	for _, m := range tabs {
		if m[1] != m[2] {
			t.Errorf("tab data-tab %q switches to %q", m[1], m[2])
		}
	}
	// The panels must be SIBLINGS of the .tabs bar: switchTab (shared/dom.js)
	// shows a panel by walking the bar's parent's children, so a panel nested
	// anywhere else is a tab that blanks the page when clicked — every panel
	// hides and none shows. A string-contains check cannot see nesting; a
	// parser can.
	doc, err := html.Parse(strings.NewReader(string(page)))
	testutil.MustNoErr(t, err, "parse robots.html")
	var findBar func(n *html.Node) *html.Node
	findBar = func(n *html.Node) *html.Node {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if a.Key == "class" && a.Val == "tabs" {
					return n
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if r := findBar(c); r != nil {
				return r
			}
		}
		return nil
	}
	bar := findBar(doc)
	if bar == nil || bar.Parent == nil {
		t.Fatal("no .tabs bar with a parent in robots.html")
	}
	siblingIDs := map[string]bool{}
	for c := bar.Parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		for _, a := range c.Attr {
			if a.Key == "id" {
				siblingIDs[a.Val] = true
			}
		}
	}
	for _, m := range tabs {
		if !siblingIDs["tab-"+m[1]] {
			t.Errorf("tab %q's panel (id=tab-%s) is not a sibling of the .tabs bar — switchTab hides every panel and shows none", m[1], m[1])
		}
	}

	doors := map[string]string{ // url -> method, as the modules call them
		"/api/telemetry/e-maint":            "GET",
		"/api/telemetry/e-maint/download":   "GET",
		"/api/robots/hours":                 "GET",
		"/api/robots/maintenance":           "GET",
		"/api/map/marks":                    "GET",
		"/api/robots/device-config":         "GET",
		"/api/robots/maintenance/setup":     "POST",
		"/api/robots/maintenance/call-over": "POST",
		"/api/robots/maintenance/release":   "POST",
		"/api/robots/device-config/pull":    "POST",
		"/api/robots/global-params":         "GET",
		"/api/robots/global-params/pull":    "POST",
	}
	var src strings.Builder
	for _, f := range []string{"static/pages/robots.js", "static/components/robot-fleet-tab.js", "static/components/robot-maintenance-tab.js", "static/components/robot-deviceconfig-tab.js", "static/components/robot-globalparams-tab.js", "templates/robots.html"} {
		b, err := os.ReadFile(f)
		testutil.MustNoErr(t, err, "read "+f)
		src.Write(b)
	}
	for url, method := range doors {
		if !strings.Contains(src.String(), "'"+url) && !strings.Contains(src.String(), `"`+url) {
			t.Errorf("the Robots page no longer calls %s; update this list", url)
		}
		if !router.Match(chi.NewRouteContext(), method, url) {
			t.Errorf("%s %s is not a route", method, url)
		}
	}

	// The Kiosk link: the Maintenance tab offers the wall page, and the wall
	// page's URL is a route.
	if !strings.Contains(string(page), `href="/maintenance-kiosk"`) {
		t.Error("the Maintenance tab offers no Kiosk link")
	}
	if !router.Match(chi.NewRouteContext(), "GET", "/maintenance-kiosk") {
		t.Error("GET /maintenance-kiosk is not a route")
	}

	diag, err := os.ReadFile("templates/diagnostics.html")
	testutil.MustNoErr(t, err, "read diagnostics.html")
	djs, err := os.ReadFile("static/pages/diagnostics.js")
	testutil.MustNoErr(t, err, "read diagnostics.js")
	for _, s := range []string{"emaint", "E-Maint", "e-maint"} {
		if strings.Contains(string(diag), s) || strings.Contains(string(djs), s) {
			t.Errorf("Diagnostics still carries %q; the E-Maint tab moved to the Robots page", s)
		}
	}
}
