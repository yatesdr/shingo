//go:build shots

package www

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/domain"
	"shingocore/service"
	"shingocore/store/stationlog"
)

// TestTestOrdersToastShots — Core's Test Orders page with an order that failed: the
// failure arrives on the event stream and stays up, with its ×, until closed.
//
//	core-test-orders-failed-1360.png        light theme
//	core-test-orders-failed-dark-1360.png   dark theme
//
// The real page (template, static files, modules) on the config shots' stub
// engine (configShotsEngine), with no database; its lists answer empty. The
// event stream (testOrdersShotStream) says connected, then sends one
// order-update for a failed order; it stays open, as an open EventSource keeps
// headless Chrome's virtual time running. Run:
//
//	cd shingo-core && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestTestOrdersToastShots$' -v ./www/
func TestTestOrdersToastShots(t *testing.T) {
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")
	srv := testOrdersShotsServer(t)
	for _, s := range []struct {
		file, theme string
		scheme      int // Blink preferredColorScheme: 0 dark, 1 light
	}{
		{"core-test-orders-failed-1360.png", "light", 1},
		{"core-test-orders-failed-dark-1360.png", "dark", 0},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		u := srv.URL + "/__shots/theme?t=" + s.theme + "&to=%2Ftest-orders"
		testOrdersChrome(t, chrome, s.scheme, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := testOrdersChrome(t, chrome, s.scheme, u, "--dump-dom")
		want := `<div class="notice-toast notice-toast--error is-sticky" role="alert"`
		if !strings.Contains(dom, want) || !strings.Contains(dom, "Order #4182 failed: ") {
			t.Errorf("%s: the failed order is not a sticky error toast on the notice", s.file)
		}
		if strings.Contains(dom, "to-toast") {
			t.Errorf("%s: the page's own toast copy drew", s.file)
		}
		t.Logf("wrote %s", target)
	}
}

// testOrdersChrome runs headless Chrome on u, a profile of its own each run
// (two runs on one profile hand the second URL to the first browser), and
// returns its stdout: the DOM, for --dump-dom. WaitDelay stops a helper
// process that keeps the pipe open from holding the test.
func testOrdersChrome(t *testing.T, chrome string, scheme int, u, flag string) string {
	t.Helper()
	cmd := exec.Command(chrome, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--user-data-dir="+t.TempDir(), "--blink-settings=preferredColorScheme="+strconv.Itoa(scheme),
		"--hide-scrollbars", "--window-size=1360,900", "--virtual-time-budget=6000", flag, u)
	cmd.WaitDelay = 10 * time.Second
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("chrome %s: %v", flag, err)
	}
	return string(raw)
}

// testOrdersShotStream is the stand-in EventSource, put in the page before
// its modules run.
const testOrdersShotStream = `<script>(function () {
  function Stream(url) { this.l = {}; var s = this;
    setTimeout(function () { s.emit('connected', {}); }, 50);
    setTimeout(function () { s.emit('order-update', { type: 'failed', order_id: 4182,
      detail: 'no bin of SYN-PART07A in storage' }); }, 1500); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  Stream.prototype.emit = function (t, d) {
    (this.l[t] || []).forEach(function (fn) { fn({ type: t, data: JSON.stringify(d), lastEventId: '' }); });
  };
  window.EventSource = Stream;
})();</script>`

// TestOrderControlsShots — Core's order pop-up (/orders?open=N) at 1360x900,
// its Controls: an order the fleet is carrying (the cancel), and one Core
// cancelled that the fleet still runs (the re-send, and the Note saying so).
//
//	core-order-controls-<tag>-1360.png  the live order's pop-up
//	core-order-prompt-<tag>-1360.png    its cancel pressed: the dialog
//	core-order-resend-<tag>-1360.png    the cancelled order's pop-up
//
// <tag> is ORDER_SHOTS_TAG ("shot" when unset). The real page on the config
// shots' stub engine (configShotsEngine); /api/orders/enriched is the harness's,
// built as the handler builds it (domain.RouteStops, canCancelStatus,
// orderNotes), with the re-send gate set. Run:
//
//	cd shingo-core && ORDER_SHOTS_OUT=<dir> ORDER_SHOTS_TAG=after go test -tags shots -count=1 \
//	    -run '^TestOrderControlsShots$' -v ./www/
func TestOrderControlsShots(t *testing.T) {
	out := os.Getenv("ORDER_SHOTS_OUT")
	if out == "" {
		t.Skip("ORDER_SHOTS_OUT not set")
	}
	tag := os.Getenv("ORDER_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")
	at := time.Date(2026, 11, 25, 9, 40, 0, 0, time.UTC)
	live := &domain.Order{ID: 5101, EdgeUUID: "5a1f0c2e-0000-4000-8000-000000005101", StationUID: "syn.line-1",
		OrderType: protocol.OrderTypeRetrieve, Status: protocol.StatusInTransit, Quantity: 1,
		SourceNode: "SYN-MARKET-1", DeliveryNode: "SYN-LINE-01", VendorOrderID: "syn-5101", RobotID: "SYN-AMR-1",
		PayloadCode: "SYN-PART-A", CreatedAt: at, UpdatedAt: at.Add(2 * time.Minute), Version: 4}
	ended := &domain.Order{ID: 5102, EdgeUUID: "9b7d3e61-0000-4000-8000-000000005102", StationUID: "syn.line-2",
		OrderType: protocol.OrderTypeRetrieve, Status: protocol.StatusCancelled, Quantity: 1,
		SourceNode: "SYN-MARKET-1", DeliveryNode: "SYN-LINE-02", VendorOrderID: "syn-5102", RobotID: "SYN-AMR-2",
		PayloadCode: "SYN-PART-A", ErrorDetail: "cancelled by shots", CreatedAt: at, UpdatedAt: at.Add(3 * time.Minute),
		Version: 5}
	popUp := map[int64]map[string]any{}
	for _, o := range []*domain.Order{live, ended} {
		route := domain.RouteStops(o)
		popUp[o.ID] = map[string]any{
			"order": o, "can_cancel": canCancelStatus(o.Status), "can_hard_release": false,
			"can_reissue_terminate": o == ended, "requester_name": service.RequesterName(o.RecoversOrderID, o.Requester(), func(uid string) string { return uid }), "route": route, "route_view": domain.RouteViewOf(route, o.Status),
		}
	}
	popUp[ended.ID]["notes"] = orderNotes([]*domain.AuditEntry{{EntityType: "order", EntityID: ended.ID,
		Action: "recovery.reissue_terminate", NewValue: "shots", Actor: "shots", CreatedAt: at.Add(4 * time.Minute)}})

	srv := testOrdersShotsServer(t, func(h *Handlers, r chi.Router) {
		base := template.Must(template.New("").Funcs(templateFuncs(nil)).ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
		h.tmpls["orders.html"] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, "templates/orders.html"))
		r.Get("/orders", func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			h.render(rec, r, "orders.html", map[string]any{"Page": "orders", "Orders": []*domain.Order{live, ended},
				"OrderProcess": map[int64]string{}, "FilterStatus": "", "Search": "", "PickedIDs": 0,
				"QueueCodeCounts": map[string]int{}, "QueueCodeLabels": queueCodeLabels(), "FaultedNoticeCount": 0,
				"WaitSince": map[int64]string{}})
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the Orders page has no </body> to put the driver before:\n%.400s", page)
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.Replace(page, "</body>", orderControlsShotDriver+"</body>", 1)))
		})
		r.Get("/api/orders/enriched", func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			if err != nil || popUp[id] == nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(popUp[id]); err != nil {
				t.Errorf("encode order %d's pop-up: %v", id, err)
			}
		})
	})

	for _, s := range []struct {
		file string
		id   int64
		shot string
	}{
		{"core-order-controls-" + tag + "-1360.png", live.ID, "controls"},
		{"core-order-prompt-" + tag + "-1360.png", live.ID, "prompt"},
		{"core-order-resend-" + tag + "-1360.png", ended.ID, "controls"},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		to := fmt.Sprintf("/orders?open=%d&shot=%s", s.id, s.shot)
		u := srv.URL + "/__shots/theme?t=dark&to=" + url.QueryEscape(to)
		testOrdersChrome(t, chrome, 0, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := testOrdersChrome(t, chrome, 0, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.file)
		}
		t.Logf("wrote %s; controls: %s", target, controlWords(dom))
	}
}

// TestTestOrdersFormShots — Core's Test Orders page, its two tabs' complex order
// forms (Kafka and Direct-to-RDS) set to each swap type, at 1360x1000, dark:
//
//	core-test-orders-<tab>-<mode>-1360.png   the tab with Cycle Mode set to <mode>
//
// <tab> is kafka or direct; <mode> is sequential, sequential-b (Order B picked),
// two_robot, single_robot and two_robot_press_index; a mode the select lacks
// leaves it as it was. The real page, as TestTestOrdersToastShots serves it,
// with a driver that sets both forms' selects through a change event. Run:
//
//	cd shingo-core && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestTestOrdersFormShots$' -v ./www/
func TestTestOrdersFormShots(t *testing.T) {
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")
	srv := testOrdersShotsServer(t, func(h *Handlers, r chi.Router) {
		r.Get("/test-orders-forms", func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			h.render(rec, r, "test-orders.html", map[string]any{"Page": "test-orders", "NodesJSON": "[]", "PayloadsJSON": "[]"})
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the page has no </body> to put the driver before")
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.Replace(page, "</body>", testOrdersFormDriver+"</body>", 1)))
		})
	})
	for _, tab := range []string{"kafka", "direct"} {
		for _, s := range []struct{ name, mode, leg string }{
			{"sequential", "sequential", ""},
			{"sequential-b", "sequential", "backfill"},
			{"two_robot", "two_robot", ""},
			{"single_robot", "single_robot", ""},
			{"two_robot_press_index", "two_robot_press_index", ""},
		} {
			testOrdersFormShot(t, chrome, filepath.Join(out, "core-test-orders-"+tab+"-"+s.name+"-1360.png"),
				srv.URL, "/test-orders-forms?tab="+tab+"&mode="+s.mode+"&leg="+s.leg)
		}
	}
}

// testOrdersFormShot is one PNG of the forms page at to, dark theme.
func testOrdersFormShot(t *testing.T, chrome, target, base, to string) {
	t.Helper()
	_ = os.Remove(target)
	u := base + "/__shots/theme?t=dark&to=" + url.QueryEscape(to)
	args := []string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--user-data-dir=" + t.TempDir(), "--blink-settings=preferredColorScheme=0", "--hide-scrollbars",
		"--window-size=1360,1000", "--virtual-time-budget=6000"}
	cmd := exec.Command(chrome, append(args, "--screenshot="+target, u)...)
	cmd.WaitDelay = 10 * time.Second
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chrome: %v\n%s", err, raw)
	}
	if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
		t.Fatalf("%s missing or blank: %v", target, err)
	}
	t.Logf("wrote %s", target)
}

// testOrdersFormDriver is a stand-in stream that says connected and nothing
// more, then the shot: once the page's modules have run, it opens the URL's
// tab, sets both complex forms' Cycle Mode (and Order, when the URL names a
// leg) through a change event as a pick makes, and marks the page done.
const testOrdersFormDriver = `<script>(function () {
  function Stream(url) { this.l = {}; var s = this;
    setTimeout(function () { s.emit('connected', {}); }, 50); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  Stream.prototype.emit = function (t, d) {
    (this.l[t] || []).forEach(function (fn) { fn({ type: t, data: JSON.stringify(d), lastEventId: '' }); });
  };
  window.EventSource = Stream;
  var q = new URLSearchParams(location.search);
  setTimeout(function () {
    var tab = document.querySelector('[data-action="switchTab:' + q.get('tab') + '"]');
    if (tab) tab.click();
    ['kc', 'cx'].forEach(function (p) {
      var sel = document.getElementById(p + '-cycle-mode');
      if (sel && Array.prototype.some.call(sel.options, function (o) { return o.value === q.get('mode'); })) {
        sel.value = q.get('mode');
        sel.dispatchEvent(new Event('change', { bubbles: true }));
      }
      var leg = document.getElementById(p + '-leg');
      if (leg && q.get('leg')) { leg.value = q.get('leg'); leg.dispatchEvent(new Event('change', { bubbles: true })); }
    });
    document.body.setAttribute('data-shot-done', q.get('mode'));
  }, 1500);
})();</script>`

// controlWords is the words on the pop-up's Controls buttons and on its open
// dialog, in a dumped DOM.
func controlWords(dom string) string {
	var out []string
	if i := strings.Index(dom, `class="manifest-controls"`); i >= 0 {
		part := dom[i:]
		if j := strings.Index(part, `order-priority-label`); j >= 0 {
			part = part[:j]
		}
		for _, b := range strings.Split(part, "<button ")[1:] {
			if k, l := strings.Index(b, ">"), strings.Index(b, "</button>"); k >= 0 && l > k {
				out = append(out, b[k+1:l])
			}
		}
	}
	if i := strings.Index(dom, `class="layer-msg">`); i >= 0 {
		msg := dom[i+len(`class="layer-msg">`):]
		if j := strings.Index(msg, "<"); j >= 0 {
			out = append(out, "dialog: "+msg[:j])
		}
	}
	return "[" + strings.Join(out, " | ") + "]"
}

// orderControlsShotDriver is the stand-in stream (connected, then nothing), put
// in the page before its modules run, and the shot: once the pop-up has drawn
// (1.5 s of virtual time), the prompt shot presses its cancel and leaves the
// dialog open; every shot then marks the page done.
const orderControlsShotDriver = `<script>(function () {
  function Stream(url) { this.l = {}; var s = this;
    setTimeout(function () { s.emit('connected', {}); }, 50); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  Stream.prototype.emit = function (t, d) {
    (this.l[t] || []).forEach(function (fn) { fn({ type: t, data: JSON.stringify(d), lastEventId: '' }); });
  };
  window.EventSource = Stream;
  var shot = new URLSearchParams(location.search).get('shot');
  setTimeout(function () {
    if (shot === 'prompt') {
      var btn = document.querySelector('.manifest-controls [data-action^="cancelOrder:"]');
      if (btn) btn.click();
    }
    setTimeout(function () { document.body.setAttribute('data-shot-done', shot); }, 300);
  }, 1500);
})();</script>`

// testOrdersShotsServer serves the Test Orders page as above, and whatever a
// caller's mount adds beside it on the same handlers and router (a page of its
// own, its answers), before the server starts.
func testOrdersShotsServer(t *testing.T, mount ...func(h *Handlers, r chi.Router)) *httptest.Server {
	cfg := config.Defaults()
	path := filepath.Join(t.TempDir(), "config.yaml")
	testutil.MustNoErr(t, os.WriteFile(path, []byte("{}"), 0o644), "")
	eng := configShotsEngine{&configPinEngine{cfg: cfg, path: path}}
	h := &Handlers{
		engine: eng, orchestration: eng,
		sessions: newSessionStore("shots-secret"),
		tmpls:    map[string]*template.Template{},
		boot:     takeBootSnapshot(cfg),
	}
	base := template.Must(template.New("").Funcs(templateFuncs(nil)).ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
	h.tmpls["test-orders.html"] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, "templates/test-orders.html"))

	r := chi.NewRouter()
	// The real static handler: the layout names every asset by its hashed URL
	// (assetURL), which only it serves.
	h.registerStatic(r)
	empty := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}
	for _, p := range []string{"/api/test-orders", "/api/test-orders/direct", "/api/test-commands",
		"/api/test-orders/robots", "/api/test-orders/scene-points"} {
		r.Get(p, empty)
	}
	r.Get("/test-orders", func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		h.render(rec, r, "test-orders.html", map[string]any{"Page": "test-orders", "NodesJSON": "[]", "PayloadsJSON": "[]"})
		page := rec.Body.String()
		if !strings.Contains(page, "</body>") {
			t.Errorf("the page has no </body> to put the stream before")
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.Replace(page, "</body>", testOrdersShotStream+"</body>", 1)))
	})
	r.Get("/__shots/theme", func(w http.ResponseWriter, r *http.Request) {
		sess, _ := h.sessions.Get(r, sessionName)
		sess.Values["authenticated"] = true
		sess.Values["username"] = "shots"
		_ = sess.Save(r, w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><script>localStorage.setItem('theme', %s); location.replace(%s);</script>`,
			strconv.Quote(r.URL.Query().Get("t")), strconv.Quote(r.URL.Query().Get("to")))
	})
	for _, m := range mount {
		m(h, r)
	}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

// TestEdgesRefusalShots — Core's Edges page (/edges) at 1360x900 with two
// stations, Line A and Line B, after Line B's Edge saved a claim on the node
// Line A claims. EDGES_SHOTS_TAG says which Core answered it:
//
//	before: Core mirrored both claims and flagged the node on both rows
//	        (nodeFlags' line, the words this Core still gives a double claim
//	        made before the rule)
//	after:  Core refused Line B's claim and flags the node on Line B's row,
//	        naming Line A (refusalFlags' line,
//	        TestEdgeFeedFlags_ANodeTwoStationsName)
//
//	core-edges-refusal-<tag>-1360.png       light theme
//	core-edges-refusal-<tag>-dark-1360.png  dark theme
//
// The real page and template on the config shots' stub engine; /edges is the
// harness's, rendered with the data handleEdgesAdmin builds. Run:
//
//	cd shingo-core && EDGES_SHOTS_OUT=<dir> EDGES_SHOTS_TAG=after go test -tags shots -count=1 \
//	    -run '^TestEdgesRefusalShots$' -v ./www/
func TestEdgesRefusalShots(t *testing.T) {
	out := os.Getenv("EDGES_SHOTS_OUT")
	if out == "" {
		t.Skip("EDGES_SHOTS_OUT not set")
	}
	tag := os.Getenv("EDGES_SHOTS_TAG")
	flags := map[string]map[string][]string{
		"before": {
			"syn.line-a": {"node SYN-LINE-01 claimed by Line A and Line B"},
			"syn.line-b": {"node SYN-LINE-01 claimed by Line A and Line B"},
		},
		"after": {"syn.line-b": {"node SYN-LINE-01 refused: held by Line A; a node is one station's"}},
	}[tag]
	if flags == nil {
		t.Fatalf("EDGES_SHOTS_TAG=%q: want before or after", tag)
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")
	seen := time.Date(2026, 12, 10, 9, 40, 0, 0, time.UTC)
	edges := []domain.RegistryEdge{
		{StationUID: "syn.line-a", DisplayName: "Line A", Status: "active", Hostname: "edge-a.test", LastHeartbeat: &seen,
			ClaimedAt: &seen},
		{StationUID: "syn.line-b", DisplayName: "Line B", Status: "active", Hostname: "edge-b.test", LastHeartbeat: &seen,
			ClaimedAt: &seen},
	}
	srv := testOrdersShotsServer(t, func(h *Handlers, r chi.Router) {
		base := template.Must(template.New("").Funcs(templateFuncs(nil)).ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
		h.tmpls["edges.html"] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, "templates/edges.html"))
		r.Get("/edges", func(w http.ResponseWriter, r *http.Request) {
			versions, logs := map[string]edgeVersion{}, map[string]edgeLog{}
			for _, e := range edges {
				versions[e.StationUID] = edgeVersionFor(e.Version)
				logs[e.StationUID] = edgeLogFor(e, true, nil)
			}
			rec := httptest.NewRecorder()
			h.render(rec, r, "edges.html", map[string]any{"Page": "edges", "CoreSchemaVersion": 202, "Edges": edges,
				"FeedFlags": flags, "Clocks": map[string]*edgeClock{}, "Versions": versions, "Logs": logs,
				"NotHearingCore": map[string]*time.Time{}, "SetAside": map[string]stationlog.SetAsideRows{},
				"Closes": map[string][]stationlog.EraClose{}, "SilentPresses": map[string]int{},
				"EdgeFloor": protocol.FloorEdge, "FlushWindow": protocol.InventoryDeltaFlushWindow.String()})
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), "</body>", edgesShotStream+"</body>", 1)))
		})
	})
	for _, s := range []struct {
		file, theme string
		scheme      int // Blink preferredColorScheme: 0 dark, 1 light
	}{
		{"core-edges-refusal-" + tag + "-1360.png", "light", 1},
		{"core-edges-refusal-" + tag + "-dark-1360.png", "dark", 0},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		u := srv.URL + "/__shots/theme?t=" + s.theme + "&to=%2Fedges"
		testOrdersChrome(t, chrome, s.scheme, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := testOrdersChrome(t, chrome, s.scheme, u, "--dump-dom")
		for _, lines := range flags {
			for _, line := range lines {
				if !strings.Contains(dom, line) {
					t.Errorf("%s: the page does not show %q", s.file, line)
				}
			}
		}
		t.Logf("wrote %s", target)
	}
}

// edgesShotStream is a stand-in EventSource that says connected and nothing
// else, put in the page before its modules run.
const edgesShotStream = `<script>(function () {
  function Stream() { var s = this; this.l = {};
    setTimeout(function () { (s.l.connected || []).forEach(function (fn) { fn({ type: 'connected', data: '{}' }); }); }, 50); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  window.EventSource = Stream;
})();</script>`

// TestEdgesLogShots — Core's Edges page (/edges) at 1360x900, four stations'
// log line: Line A in era 1, 3 behind; Line B in era 2 under a Core restored
// to era 1, which holds era 1 open at row 40; Line C, a log Edge whose last
// heartbeat named no log, as one does while it starts; Line D, an older Edge
// on the old stream. EDGES_SHOTS_TAG names the tree that drew them:
//
//	core-edges-log-<tag>-1360.png       light theme
//	core-edges-log-<tag>-dark-1360.png  dark theme
//
// The real page and template on the config shots' stub engine; /edges is the
// harness's, rendered with the data handleEdgesAdmin builds. Run:
//
//	cd shingo-core && EDGES_SHOTS_OUT=<dir> EDGES_SHOTS_TAG=after go test -tags shots -count=1 \
//	    -run '^TestEdgesLogShots$' -v ./www/
func TestEdgesLogShots(t *testing.T) {
	out := os.Getenv("EDGES_SHOTS_OUT")
	if out == "" {
		t.Skip("EDGES_SHOTS_OUT not set")
	}
	tag := os.Getenv("EDGES_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")
	seen := time.Date(2026, 12, 10, 9, 40, 0, 0, time.UTC)
	n := func(v int64) *int64 { return &v }
	schema, oldSchema := 71, 65
	station := func(uid, name, version string, schema *int) domain.RegistryEdge {
		return domain.RegistryEdge{StationUID: uid, DisplayName: name, Status: "active", Hostname: uid[4:] + ".test",
			Version: version, LastHeartbeat: &seen, ClaimedAt: &seen, SchemaVersion: schema,
			Timezone: "America/Chicago", ClockOffsetMS: n(120)}
	}
	a, b := station("syn.line-a", "Line A", "v0.22.0", &schema), station("syn.line-b", "Line B", "v0.22.0", &schema)
	a.LogEra, a.LogHead, a.LogCoreEra, a.LogApplied = n(1), n(12), n(1), n(9)
	b.LogEra, b.LogHead, b.LogCoreEra, b.LogApplied = n(2), n(7), n(2), n(7)
	edges := []domain.RegistryEdge{a, b, station("syn.line-c", "Line C", "v0.22.0", &schema),
		station("syn.line-d", "Line D", "v0.21.1", &oldSchema)}
	held := map[string][]protocol.LogEraApplied{"syn.line-a": nil, "syn.line-b": {{Era: 1, Applied: 40}}, "syn.line-c": nil}
	words := map[string]string{"syn.line-b": "+ era 1</div>", "syn.line-c": ">not in last heartbeat</span>",
		"syn.line-d": ">old stream</span>"}
	srv := testOrdersShotsServer(t, func(h *Handlers, r chi.Router) {
		base := template.Must(template.New("").Funcs(templateFuncs(nil)).ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
		h.tmpls["edges.html"] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, "templates/edges.html"))
		r.Get("/edges", func(w http.ResponseWriter, r *http.Request) {
			versions, logs, clocks := map[string]edgeVersion{}, map[string]edgeLog{}, map[string]*edgeClock{}
			for _, e := range edges {
				versions[e.StationUID] = edgeVersionFor(e.Version)
				open, live := held[e.StationUID]
				logs[e.StationUID] = edgeLogFor(e, !live, open)
				if c, ok := edgeClockFor(e); ok {
					clocks[e.StationUID] = &c
				}
			}
			rec := httptest.NewRecorder()
			h.render(rec, r, "edges.html", map[string]any{"Page": "edges", "CoreSchemaVersion": 202, "Edges": edges,
				"FeedFlags": map[string][]string{}, "Clocks": clocks, "Versions": versions, "Logs": logs,
				"Verdicts": map[string]stationlog.VerdictCounts{}, "EdgeFloor": protocol.FloorEdge,
				"FlushWindow": protocol.InventoryDeltaFlushWindow.String()})
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), "</body>", edgesShotStream+"</body>", 1)))
		})
	})
	for _, s := range []struct {
		file, theme string
		scheme      int // Blink preferredColorScheme: 0 dark, 1 light
	}{
		{"core-edges-log-" + tag + "-1360.png", "light", 1},
		{"core-edges-log-" + tag + "-dark-1360.png", "dark", 0},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		u := srv.URL + "/__shots/theme?t=" + s.theme + "&to=%2Fedges"
		testOrdersChrome(t, chrome, s.scheme, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := testOrdersChrome(t, chrome, s.scheme, u, "--dump-dom")
		for uid, w := range words {
			start := strings.Index(dom, `data-uid="`+uid+`"`)
			end := strings.Index(dom[max(start, 0):], "</tr>")
			if start < 0 || end < 0 || !strings.Contains(dom[start:start+end], w) {
				t.Errorf("%s: %s's row does not show %q", s.file, uid, w)
			}
		}
		t.Logf("wrote %s", target)
	}
}
