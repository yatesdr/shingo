//go:build shots && docker

package www

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/engine"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// loader_carrier_shots_test.go — Core's Nodes page with a station's Settings
// open, its "What each window can take" list, and the Nodes page's pop-up of a
// window, before and after the loader page's list became the window's Allowed
// Bin Types (owner, sixth answers item 5, 2026-11-28: one list), taken by the
// same command on both trees.
//
//	core-loader-carriers-1360.png       the list as seeded: SYN-W2's Allowed
//	                                    Bin Types are SYN-CART-B (the Nodes
//	                                    page set them), SYN-W1 has none
//	core-loader-carriers-saved-1360.png the list after the loader page saved
//	                                    SYN-W1 as SYN-CART-A and SYN-CART-B
//	                                    (its own door)
//	core-node-w1-saved-1360.png         the Nodes page's pop-up of SYN-W1
//	                                    after that save
//	core-loader-carrier-refusal.txt     the save's answer for a node that is
//	                                    no window of the loader
//
// The tree is told by the folder (LOADER_SHOTS_OUT); LOADER_SHOTS_TAG names
// it in the log ("shot" when unset). THE PAGES AND
// EVERY ANSWER ARE THE REAL ONES: NewRouter over an engine on a database of the
// test's own (docker), as Core serves them, signed in through a cookie of the
// router's own session store. Only synthetic rows (SYN- names). Run:
//
//	cd shingo-core && LOADER_SHOTS_OUT=<dir> LOADER_SHOTS_TAG=after go test -tags shots,docker -count=1 \
//	    -run '^TestLoaderCarrierListShots$' -v ./www/
func TestLoaderCarrierListShots(t *testing.T) {
	out := os.Getenv("LOADER_SHOTS_OUT")
	if out == "" {
		t.Skip("LOADER_SHOTS_OUT not set")
	}
	tag := os.Getenv("LOADER_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "the output folder")
	db := testdb.Open(t)
	f := seedLoaderCarrierShots(t, db)
	srv, cookie := loaderCarrierShotsServer(t, db)

	shot := func(file, path string, drive string, height int) {
		t.Helper()
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		u := srv.URL + path
		if drive != "" {
			u += sep(path) + "__drive=" + url.QueryEscape(drive)
		}
		loaderShotsChrome(t, chrome, height, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := loaderShotsChrome(t, chrome, height, u, "--dump-dom")
		if os.Getenv("LOADER_SHOTS_DEBUG") != "" {
			_ = os.WriteFile(strings.TrimSuffix(target, ".png")+".dom.html", []byte(dom), 0o644)
		}
		t.Logf("%s: wrote %s (%s)", tag, target, loaderShotsWords(dom))
	}
	settings := "station:" + strconv.FormatInt(f.loader, 10)
	shot("core-loader-carriers-1360.png", "/nodes", settings, 1700)

	// The loader page's own save, as its picker sends it.
	if code, body := loaderShotsPost(t, srv.URL, cookie, "/api/loader/set-window-bin-types", map[string]any{
		"loader_id": f.loader, "position_node_id": f.w1.ID, "bin_type_ids": []int64{f.a.ID, f.b.ID},
	}); code != http.StatusOK {
		t.Fatalf("the loader page's save: %d %s", code, body)
	}
	shot("core-loader-carriers-saved-1360.png", "/nodes", settings, 1700)
	shot("core-node-w1-saved-1360.png", "/nodes", "node:"+f.w1.Name, 900)

	code, body := loaderShotsPost(t, srv.URL, cookie, "/api/loader/set-window-bin-types", map[string]any{
		"loader_id": f.loader, "position_node_id": f.stranger.ID, "bin_type_ids": []int64{f.a.ID},
	})
	refusal := fmt.Sprintf("POST /api/loader/set-window-bin-types for %s (no window of %s): HTTP %d\n%s\n",
		f.stranger.Name, "SYN-LOADER", code, strings.TrimSpace(body))
	testutil.MustNoErr(t, os.WriteFile(filepath.Join(out, "core-loader-carrier-refusal.txt"), []byte(refusal), 0o644), "the refusal")
	t.Log(refusal)
}

// TestNodesPageFreshCoreShots is the Nodes page on a fresh Core, no Edge
// enrolled: a node's pop-up, opened by a click on its tile
// (core-node-fresh-core-1360.png). The handler hands nodes-detail.js a null
// list of Edges there, and the script stopped at load on it, so no tile
// opened its pop-up (the owner's eighth answers). Run as
// TestLoaderCarrierListShots is.
func TestNodesPageFreshCoreShots(t *testing.T) {
	out := os.Getenv("LOADER_SHOTS_OUT")
	if out == "" {
		t.Skip("LOADER_SHOTS_OUT not set")
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "the output folder")
	db := testdb.Open(t)
	n := &nodes.Node{Name: "SYN-FRESH", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "SYN-FRESH")
	srv, _ := loaderCarrierShotsServer(t, db)
	target := filepath.Join(out, "core-node-fresh-core-1360.png")
	_ = os.Remove(target)
	u := srv.URL + "/nodes?__drive=" + url.QueryEscape("tile:SYN-FRESH")
	loaderShotsChrome(t, chrome, 900, u, "--screenshot="+target)
	if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
		t.Fatalf("%s missing or blank: %v", target, err)
	}
	t.Logf("wrote %s (%s)", target, loaderShotsWords(loaderShotsChrome(t, chrome, 900, u, "--dump-dom")))
}

type loaderCarrierShotsFixture struct {
	loader           int64
	w1, w2, stranger *nodes.Node
	a, b, c          *bins.BinType
}

// seedLoaderCarrierShots is the synthetic plant: three carrier types, a
// shared-window loader SYN-LOADER with SYN-W1 (a slot of the group
// SYN-WINDOWS) and SYN-W2 (in no group), and SYN-OTHER, a node of no loader.
// SYN-W2's Allowed Bin Types are SYN-CART-B, as the Nodes page writes them.
func seedLoaderCarrierShots(t *testing.T, db *store.DB) loaderCarrierShotsFixture {
	t.Helper()
	var f loaderCarrierShotsFixture
	for _, bt := range []**bins.BinType{&f.a, &f.b, &f.c} {
		*bt = &bins.BinType{}
	}
	f.a.Code, f.b.Code, f.c.Code = "SYN-CART-A", "SYN-CART-B", "SYN-CART-C"
	for _, bt := range []*bins.BinType{f.a, f.b, f.c} {
		bt.Description = "synthetic cart"
		testutil.MustNoErr(t, db.CreateBinType(bt), "carrier type "+bt.Code)
	}
	grp, err := db.CreateNodeGroup("SYN-WINDOWS")
	testutil.MustNoErr(t, err, "the group")
	testdb.MarkGroup(t, db, grp)
	f.w1 = &nodes.Node{Name: "SYN-W1", Enabled: true, ParentID: &grp}
	testutil.MustNoErr(t, db.CreateNode(f.w1), "SYN-W1")
	f.w2 = &nodes.Node{Name: "SYN-W2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(f.w2), "SYN-W2")
	f.stranger = &nodes.Node{Name: "SYN-OTHER", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(f.stranger), "SYN-OTHER")
	f.loader, err = db.CreateLoader(loaders.Loader{Name: "SYN-LOADER", Role: loaders.RoleProduce,
		Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "the loader")
	for i, w := range []*nodes.Node{f.w1, f.w2} {
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: f.loader, PositionNodeID: w.ID, SortOrder: i}), "window "+w.Name)
	}
	// One enrolled Edge, as a plant has. Before the owner's eighth answers a
	// Core with none could not open a tile's pop-up (nodes-detail.js stopped at
	// load on the null list; TestNodesPageFreshCoreShots shows it now opens).
	_, err = db.EnrollEdge("syn.shots-edge", "SYN Edge")
	testutil.MustNoErr(t, err, "an Edge")
	testutil.MustNoErr(t, db.SetNodeBinTypes(f.w2.ID, []int64{f.b.ID}), "SYN-W2's Allowed Bin Types")
	testutil.MustNoErr(t, db.SetNodeProperty(f.w2.ID, "bin_type_mode", "specific"), "Selected types only")
	return f
}

// loaderCarrierShotsServer is NewRouter over an engine on db, behind a door of
// the harness's: /__shots/login signs a browser in with a cookie of the
// router's session store, and a page asked with __drive gets the driver that
// opens what the shot shows. It returns the server and that cookie.
func loaderCarrierShotsServer(t *testing.T, db *store.DB) (*httptest.Server, *http.Cookie) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Messaging.StationID = "shots-core"
	cfg.Web.SessionSecret = "loader-carrier-shots-secret"
	var mu sync.Mutex
	ended := false
	t.Cleanup(func() { mu.Lock(); ended = true; mu.Unlock() })
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, Fleet: simulator.New(), LogFunc: func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !ended {
			t.Logf(format, args...)
		}
	}})
	eng.Start()
	t.Cleanup(func() { eng.Stop() })
	dbg, _ := debuglog.New(64, nil)
	router, stop, err := NewRouter(eng, NewDoors(eng), dbg)
	testutil.MustNoErr(t, err, "the router")
	t.Cleanup(stop)

	store := newSessionStore(cfg.Web.SessionSecret)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	sess, _ := store.Get(req, sessionName)
	sess.Values["authenticated"] = true
	sess.Values["username"] = "shots"
	testutil.MustNoErr(t, sess.Save(req, rec), "the session")
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("LOADER_SHOTS_DEBUG") != "" {
			t.Logf("DEBUG serve %s %s", r.Method, r.URL.String())
			defer t.Logf("DEBUG done %s", r.URL.Path)
		}
		if r.URL.Path == "/__shots/submit" {
			// The Nodes page's delete, as nodes-detail.js deleteNode sends it: a
			// form posted to /nodes/delete, the browser showing what it answers.
			id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			if err != nil {
				http.Error(w, "id: "+err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><form method="POST" action="/nodes/delete">`+
				`<input type="hidden" name="id" value="%d"></form><script>document.forms[0].submit();</script>`, id)
			return
		}
		if r.URL.Path == "/__shots/cookie" {
			http.SetCookie(w, &http.Cookie{Name: cookie.Name, Value: cookie.Value, Path: "/"})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><script>localStorage.setItem('theme', 'light'); location.replace(%s);</script>`,
				strconv.Quote(r.URL.Query().Get("to")))
			return
		}
		if r.Method != http.MethodGet || r.URL.Path == "/events" || strings.HasPrefix(r.URL.Path, "/static/") ||
			strings.HasPrefix(r.URL.Path, "/api/") {
			router.ServeHTTP(w, r)
			return
		}
		// A page: the stand-in event stream before its modules run (an open
		// EventSource keeps headless Chrome's virtual time from running out),
		// and the driver when the shot asks for one.
		// Asked uncompressed, so the harness can read the page it adds to.
		plain := r.Clone(r.Context())
		plain.Header.Del("Accept-Encoding")
		inner := httptest.NewRecorder()
		router.ServeHTTP(inner, plain)
		page := inner.Body.String()
		for k, v := range inner.Header() {
			if k != "Content-Length" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(inner.Code)
		if i := strings.Index(page, "<head>"); i >= 0 {
			page = page[:i+len("<head>")] + loaderShotsStream + page[i+len("<head>"):]
		}
		if drive := r.URL.Query().Get("__drive"); drive != "" {
			if i := strings.LastIndex(page, "</body>"); i >= 0 {
				page = page[:i] + loaderShotsDriver(drive) + page[i:]
			}
		}
		_, _ = w.Write([]byte(page))
	}))
	t.Cleanup(srv.Close)
	return srv, cookie
}

// loaderShotsStream is the stand-in EventSource: it says connected and
// nothing more.
const loaderShotsStream = `<script>(function () {
  function Stream(url) { this.l = {}; var s = this;
    setTimeout(function () { s.emit('connected', {}); }, 50); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  Stream.prototype.emit = function (t, d) {
    (this.l[t] || []).forEach(function (fn) { fn({ type: t, data: JSON.stringify(d), lastEventId: '' }); });
  };
  window.EventSource = Stream;
})();</script>`

// loaderShotsDriver opens what the shot shows once the page has drawn it:
// "station:<loader id>" that station's Settings (the shot is tall enough for
// its "What each window can take" list); "node:<name>" that node's pop-up, as
// a click on its tile opens it. Either waits for the station boxes, which the
// page's modules draw, so the click lands once its handlers are on. "tile:<name>"
// is "node:" on a Core with no station box to wait for (no Edge, no loader):
// it clicks once the tile is drawn and a second of the page's time has run.
func loaderShotsDriver(drive string) string {
	kind, arg, _ := strings.Cut(drive, ":")
	sel := `[data-action="toggleStationSettings"][data-loader-id="` + arg + `"]`
	ready := `document.querySelector('[data-action="toggleStationSettings"]')`
	after := ``
	switch kind {
	case "node":
		sel = `.node-tile[data-name="` + arg + `"]`
	case "tile":
		sel = `.node-tile[data-name="` + arg + `"]`
		ready = `tries >= 10`
	}
	return `<script>(function () {
  var tries = 0;
  (function open() {
    var el = document.querySelector('` + sel + `');
    var ready = ` + ready + `;
    if (!el || !ready) { if (++tries < 80) setTimeout(open, 100); return; }
    el.click();
    setTimeout(function () {
      ` + after + `
    }, 400);
  })();
})();</script>`
}

// loaderShotsChrome shoots u signed in: Chrome takes no cookie flag, so the
// first visit is the harness's /__shots/cookie, which sets the session cookie
// and the light theme and goes on to u.
func loaderShotsChrome(t *testing.T, chrome string, height int, u, flag string) string {
	t.Helper()
	parsed, err := url.Parse(u)
	testutil.MustNoErr(t, err, "the shot's URL")
	setter := fmt.Sprintf("%s://%s/__shots/cookie?to=%s", parsed.Scheme, parsed.Host, url.QueryEscape(parsed.RequestURI()))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--user-data-dir="+t.TempDir(), "--blink-settings=preferredColorScheme=1",
		"--hide-scrollbars", "--window-size=1360,"+strconv.Itoa(height), "--virtual-time-budget=8000", flag, setter)
	cmd.WaitDelay = 10 * time.Second
	if dir := os.Getenv("LOADER_SHOTS_CONSOLE"); dir != "" {
		cmd.Args = append(cmd.Args[:1], append([]string{"--enable-logging=stderr", "--v=0"}, cmd.Args[1:]...)...)
		f, ferr := os.CreateTemp(dir, "chrome-*.log")
		if ferr == nil {
			defer f.Close()
			cmd.Stderr = f
		}
	}
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("chrome %s %s: %v", flag, u, err)
	}
	return string(raw)
}

func sep(path string) string {
	if strings.Contains(path, "?") {
		return "&"
	}
	return "?"
}

// loaderShotsPost posts body as JSON to path with the session cookie.
func loaderShotsPost(t *testing.T, base string, cookie *http.Cookie, path string, body any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(t, err, "the body")
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(raw))
	testutil.MustNoErr(t, err, "the request")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	testutil.MustNoErr(t, err, "the post")
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// loaderShotsWords is what the shot's DOM says of the carrier lists, for the log.
func loaderShotsWords(dom string) string {
	var said []string
	for _, w := range []string{"What each window can take", "takes anything", "SYN-CART-A", "SYN-CART-B",
		"Selected types only", "its Allowed Bin Types"} {
		if strings.Contains(dom, w) {
			said = append(said, strconv.Quote(w))
		}
	}
	return strings.Join(said, ", ")
}

// TestLoaderGroupLeftOutShots is the Nodes page's station box of a dedicated
// loader made before v193, before and after its first save (owner, R289 and
// R290): SYN-DEDICATED's two homes stand in no group, its buffer SYN-B1 in
// SYN-SUPERMARKET, a group the plant made. The save goes through; after it the
// box names SYN-B1 and says what to do next, and the homes stand in the group
// the save made.
//
//	core-loader-left-out-before-save-1360.png  the box before the save
//	core-loader-left-out-after-save-1360.png   the box after it
//	core-loader-left-out-save.txt              the save's answer
//
// Run as TestLoaderCarrierListShots is, -run '^TestLoaderGroupLeftOutShots$'.
func TestLoaderGroupLeftOutShots(t *testing.T) {
	out := os.Getenv("LOADER_SHOTS_OUT")
	if out == "" {
		t.Skip("LOADER_SHOTS_OUT not set")
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "the output folder")
	db := testdb.Open(t)
	grp, err := db.CreateNodeGroup("SYN-SUPERMARKET")
	testutil.MustNoErr(t, err, "the plant's group")
	testdb.MarkGroup(t, db, grp)
	buf := &nodes.Node{Name: "SYN-B1", Enabled: true, ParentID: &grp}
	testutil.MustNoErr(t, db.CreateNode(buf), "SYN-B1")
	id, err := db.CreateLoader(loaders.Loader{Name: "SYN-DEDICATED", Role: loaders.RoleProduce,
		Layout: loaders.LayoutDedicatedPositions, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "the loader")
	for i, name := range []string{"SYN-H1", "SYN-H2"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), name)
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: n.ID, Kind: loaders.HomeKindHome, SortOrder: i}), name)
	}
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: buf.ID, Kind: loaders.HomeKindBuffer, SortOrder: 2}), "SYN-B1")
	_, err = db.EnrollEdge("syn.shots-edge", "SYN Edge")
	testutil.MustNoErr(t, err, "an Edge")
	srv, cookie := loaderCarrierShotsServer(t, db)

	shot := func(file string) {
		t.Helper()
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		loaderShotsChrome(t, chrome, 1100, srv.URL+"/nodes", "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := loaderShotsChrome(t, chrome, 1100, srv.URL+"/nodes", "--dump-dom")
		said := "no left-out note"
		if i := strings.Index(dom, "stands in SYN-SUPERMARKET"); i >= 0 {
			said = "the box says SYN-B1 stands in SYN-SUPERMARKET"
		}
		t.Logf("wrote %s (%s)", target, said)
	}
	shot("core-loader-left-out-before-save-1360.png")
	code, body := loaderShotsPost(t, srv.URL, cookie, "/api/loader/update", map[string]any{
		"id": id, "name": "SYN-DEDICATED", "layout": loaders.LayoutDedicatedPositions, "replenishment": loaders.ReplenishmentOperator,
	})
	saved := fmt.Sprintf("POST /api/loader/update for SYN-DEDICATED: HTTP %d\n%s\n", code, strings.TrimSpace(body))
	testutil.MustNoErr(t, os.WriteFile(filepath.Join(out, "core-loader-left-out-save.txt"), []byte(saved), 0o644), "the save")
	t.Log(saved)
	shot("core-loader-left-out-after-save-1360.png")
}

// TestNodeDeleteShots is what the Nodes page's delete answers (census F-80
// and the deploy rig's class of 2026-11-29), shot on the page the browser
// lands on after the delete's form: SYN-GRP-KIDS, a group with a slot, and
// SYN-GRP-HISTORY, a group with a slot that the bin ledger names (as SPR's SNF2
// Loader is).
//
//	core-node-delete-group-with-child-1360.png    the delete of SYN-GRP-KIDS
//	core-node-delete-group-with-history-1360.png  the delete of SYN-GRP-HISTORY
//	core-node-delete-answers.txt                  each delete's status and body
//
// Run as TestLoaderCarrierListShots is, -run '^TestNodeDeleteShots$'.
func TestNodeDeleteShots(t *testing.T) {
	out := os.Getenv("LOADER_SHOTS_OUT")
	if out == "" {
		t.Skip("LOADER_SHOTS_OUT not set")
	}
	chrome := coreChromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "the output folder")
	db := testdb.Open(t)
	group := func(name, slot string) int64 {
		id, err := db.CreateNodeGroup(name)
		testutil.MustNoErr(t, err, name)
		testdb.MarkGroup(t, db, id)
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: slot, Enabled: true, ParentID: &id}), slot)
		return id
	}
	kids := group("SYN-GRP-KIDS", "SYN-SLOT-A")
	history := group("SYN-GRP-HISTORY", "SYN-SLOT-B")
	_, err := db.Exec(`INSERT INTO cms_transactions (node_id, node_name, cat_id, source_type) VALUES ($1, 'SYN-GRP-HISTORY', 'SYN-CAT', 'correction')`, history)
	testutil.MustNoErr(t, err, "a ledger row naming SYN-GRP-HISTORY")
	_, err = db.EnrollEdge("syn.shots-edge", "SYN Edge")
	testutil.MustNoErr(t, err, "an Edge")
	srv, cookie := loaderCarrierShotsServer(t, db)

	var answers strings.Builder
	for _, c := range []struct {
		file string
		id   int64
	}{{"core-node-delete-group-with-history-1360.png", history}, {"core-node-delete-group-with-child-1360.png", kids}} {
		target := filepath.Join(out, c.file)
		_ = os.Remove(target)
		u := srv.URL + "/__shots/submit?id=" + strconv.FormatInt(c.id, 10)
		loaderShotsChrome(t, chrome, 900, u, "--screenshot="+target)
		if info, err := os.Stat(target); err != nil || info.Size() < 1_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		t.Logf("wrote %s", target)
	}
	// The same two deletes' answers, as text, posted by the harness on fresh
	// rows (the shots above have already deleted SYN-GRP-KIDS).
	again := group("SYN-GRP-KIDS-2", "SYN-SLOT-C")
	for _, id := range []int64{history, again} {
		form := url.Values{"id": {strconv.FormatInt(id, 10)}}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/nodes/delete", strings.NewReader(form.Encode()))
		testutil.MustNoErr(t, err, "the request")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		testutil.MustNoErr(t, err, "the delete")
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		fmt.Fprintf(&answers, "POST /nodes/delete id=%d: HTTP %d %s\n%s\n", id, resp.StatusCode, resp.Header.Get("Location"), strings.TrimSpace(buf.String()))
	}
	testutil.MustNoErr(t, os.WriteFile(filepath.Join(out, "core-node-delete-answers.txt"), []byte(answers.String()), 0o644), "the answers")
	t.Log(answers.String())
}
