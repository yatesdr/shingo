//go:build shots

package www

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
)

// TestSettingsShots photographs the Processes Settings tab at 1440x900, each
// theme with the browser's color scheme matched and mismatched:
//
//	processes-settings-light.png         theme light, scheme light
//	processes-settings-dark.png          theme dark,  scheme dark
//	processes-settings-light-osdark.png  theme light, scheme dark
//	processes-settings-dark-oslight.png  theme dark,  scheme light
//
// header.html takes the theme from localStorage['theme'], else the scheme, so
// /__shots/theme stores the theme as the toggle does and replaces itself with
// the page. Scrollbars are shown: the sheet's native scrollbar should follow
// the theme's color-scheme, not the browser's. Run:
//
//	cd shingo-edge && SETTINGS_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestSettingsShots$' -v ./www/
func TestSettingsShots(t *testing.T) {
	out := os.Getenv("SETTINGS_SHOTS_OUT")
	if out == "" {
		t.Skip("SETTINGS_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")

	cfg := config.Defaults()
	cfg.StationUID = "shots.press400"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	// Core's catalog has arrived (empty): the press-index changeover's gate
	// opens on it.
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)

	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(t, err, "debuglog")
	_, router, stop := NewRouter(eng, dbg, nil)
	t.Cleanup(stop)

	mux := http.NewServeMux()
	// An open EventSource keeps virtual time from ever running out.
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/__shots/theme", func(w http.ResponseWriter, r *http.Request) {
		theme := r.URL.Query().Get("t")
		to := r.URL.Query().Get("to")
		if (theme != "light" && theme != "dark") || len(to) == 0 || to[0] != '/' {
			http.Error(w, "t=light|dark and a local to= are required", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><script>
localStorage.setItem('theme', %s); location.replace(%s);
</script>`, strconv.Quote(theme), strconv.Quote(to))
	})
	mux.Handle("/", router)

	// The admin session, as shotsServer carries it (headless Chrome cannot
	// log in).
	var adminCookie *http.Cookie
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adminCookie != nil && r.URL.Path != "/login" {
			r.AddCookie(adminCookie)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if resp, err := noFollow.PostForm(srv.URL+"/login", url.Values{
		"username": {"shots"}, "password": {"shots"},
	}); err == nil {
		for _, c := range resp.Cookies() {
			adminCookie = c
		}
		resp.Body.Close()
	}
	if adminCookie == nil {
		t.Fatal("no session cookie from /login")
	}

	d5 := fmt.Sprintf("/processes?process=%d#tab=settings", seeded.ProcessID)
	for _, s := range []struct {
		file   string
		theme  string
		scheme int // Blink preferredColorScheme: 0 dark, 1 light
	}{
		{"processes-settings-light.png", "light", 1},
		{"processes-settings-dark.png", "dark", 0},
		{"processes-settings-light-osdark.png", "light", 0},
		{"processes-settings-dark-oslight.png", "dark", 1},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		u := srv.URL + "/__shots/theme?t=" + s.theme + "&to=" + url.QueryEscape(d5)
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--user-data-dir="+t.TempDir(),
			"--blink-settings=preferredColorScheme="+strconv.Itoa(s.scheme),
			"--window-size=1440,900", "--virtual-time-budget=15000",
			"--screenshot="+target, u)
		cmd.Dir = out
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("chrome %s: %v\n%s", s.file, err, raw)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("%s was not written: %v", target, err)
		}
		if info.Size() < 10_000 {
			t.Fatalf("%s is %d bytes — a blank page, not a screen", target, info.Size())
		}
		t.Logf("wrote %s (%d bytes)", target, info.Size())

		// The DOM, to prove the theme took and the tab drew.
		dom := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+t.TempDir(),
			"--blink-settings=preferredColorScheme="+strconv.Itoa(s.scheme),
			"--window-size=1440,900", "--virtual-time-budget=15000", "--dump-dom", u)
		raw, err := dom.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", s.file, err)
		}
		if want := `data-theme="` + s.theme + `"`; !strings.Contains(string(raw), want) {
			t.Errorf("%s: page rendered without %s", s.file, want)
		}
		if !strings.Contains(string(raw), `pd-settings`) {
			t.Errorf("%s: page rendered without the settings sheet (.pd-settings)", s.file)
		}
	}
}

// TestRefusedClaimShots photographs the Processes page of a station whose
// claim Core refused, 1440 wide, dark: Core's node list names Line A as
// holding the first flow position of the first style (refused_holder, with
// claimed_by, as Core sends both). REFUSED_SHOTS_TAG names the files:
//
//	refused-flows-<tag>.png     the style's positions table
//	refused-settings-<tag>.png  Settings' Positions box
//
// Run once on the tree before the page reads refused_holder (tag before) and
// once after (tag after):
//
//	cd shingo-edge && REFUSED_SHOTS_OUT=<dir> REFUSED_SHOTS_TAG=after go test -tags shots -count=1 \
//	    -run '^TestRefusedClaimShots$' -v ./www/
func TestRefusedClaimShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("REFUSED_SHOTS_OUT")
	if out == "" {
		t.Skip("REFUSED_SHOTS_OUT not set")
	}
	tag := os.Getenv("REFUSED_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")

	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	var style int64
	var refused string
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT c.style_id, c.core_node_name FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id WHERE s.process_id = ? ORDER BY c.style_id, c.id LIMIT 1`,
		seeded.ProcessID).Scan(&style, &refused), "the first style's first flow position")

	cfg := config.Defaults()
	cfg.StationUID = "shots.refused"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	var nodes []protocol.NodeInfo
	for _, n := range fx.Nodes {
		name := n.Name
		if n.ParentName != nil && *n.ParentName != "" {
			name = *n.ParentName + "." + n.Name
		}
		info := protocol.NodeInfo{Name: name}
		if n.NodeTypeCode != nil {
			info.NodeType = *n.NodeTypeCode
		}
		if n.Name == refused {
			info.ClaimedBy, info.RefusedHolder = "Line A", "Line A"
		}
		nodes = append(nodes, info)
	}
	eng.SetCoreNodes(nodes, false)
	srv := shotsServer(t, shotsRouter(t, eng), nil)

	for _, s := range []struct{ file, path, want, size string }{
		{"refused-flows-" + tag + ".png", fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, style),
			"Core has not taken this flow: " + refused + " is claimed by Line A.", "1440,900"},
		{"refused-settings-" + tag + ".png", fmt.Sprintf("/processes?process=%d#tab=settings", seeded.ProcessID),
			"not taken by Core: claimed by Line A", "1440,2600"},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		args := func(flag string) []string {
			return []string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
				"--user-data-dir=" + t.TempDir(), "--hide-scrollbars", "--force-dark-mode",
				"--blink-settings=preferredColorScheme=0", "--window-size=" + s.size, "--virtual-time-budget=10000",
				flag, srv.URL + s.path}
		}
		if raw, err := exec.Command(chrome, args("--screenshot="+target)...).CombinedOutput(); err != nil {
			t.Fatalf("chrome %s: %v\n%s", s.file, err, raw)
		}
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom, err := exec.Command(chrome, args("--dump-dom")...).Output()
		testutil.MustNoErr(t, err, "chrome --dump-dom "+s.file)
		t.Logf("wrote %s; the page says %q: %v", target, s.want, strings.Contains(string(dom), s.want))
	}
}

// TestRefusedPositionShots photographs, at 1440x900, where a person looks for a
// position Core refused with no claim on either side (refused_holder alone):
// the style's positions table (no row: the position is in no flow) and
// Settings' Positions box at the row, light; the style's picture with "show
// them" clicked, at the card, light and dark. The test makes the position.
// REFUSED_SHOTS_TAG=before draws Core's list before the refusal, after the list
// now; each page's DOM (the picture's: its card) is written beside it. After
// and not before, Settings says the note and the card says it, drawn refused:
//
//	refused-position-flows-<tag>.png            the style's positions table
//	refused-position-settings-<tag>.png         Settings' Positions box, at the row
//	refused-position-picture-<tag>-<theme>.png  the picture, free positions shown
//
//	cd shingo-edge && REFUSED_SHOTS_OUT=<dir> REFUSED_SHOTS_TAG=after go test -tags shots -count=1 \
//	    -run '^TestRefusedPositionShots$' -v ./www/
func TestRefusedPositionShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("REFUSED_SHOTS_OUT")
	if out == "" {
		t.Skip("REFUSED_SHOTS_OUT not set")
	}
	tag := os.Getenv("REFUSED_SHOTS_TAG")
	if tag != "before" && tag != "after" {
		t.Fatalf("REFUSED_SHOTS_TAG is %q, want before or after", tag)
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	testutil.MustNoErr(t, os.MkdirAll(out, 0o755), "")

	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	styles, _, err := processes.ListStylesAndPositionsByProcess(db.DB, seeded.ProcessID)
	testutil.MustNoErr(t, err, "the process's styles")
	if len(styles) == 0 {
		t.Fatal("Press A1 has no live style")
	}
	// The position: a physical node (no group above or below it, not the
	// synthetic _TRANSIT; Core should refuse physical nodes only, refuseHeld
	// in store/plantclaims/node_claimants.go) no process, screen or flow of
	// this Edge names, made a position of Press A1 on no screen: Press A1's
	// own positions in no flow are all group members.
	grouped := map[string]bool{}
	for _, n := range fx.Nodes {
		if n.ParentName != nil && *n.ParentName != "" {
			grouped[n.Name], grouped[*n.ParentName] = true, true
		}
	}
	var refused string
	for _, n := range fx.Nodes {
		var uses int
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM process_nodes WHERE core_node_name = ?)
			+ (SELECT COUNT(*) FROM style_node_claims WHERE core_node_name = ? OR paired_core_node = ?)`,
			n.Name, n.Name, n.Name).Scan(&uses), "the uses of "+n.Name)
		if !grouped[n.Name] && !strings.HasPrefix(n.Name, "_") && uses == 0 {
			refused = n.Name
			break
		}
	}
	if refused == "" {
		t.Fatal("fixture A has no physical node this Edge leaves unnamed")
	}
	_, err = db.CreateProcessNode(processes.NodeInput{ProcessID: seeded.ProcessID, CoreNodeName: refused,
		Code: strings.ToLower(refused), Name: refused, Sequence: 99, Enabled: true})
	testutil.MustNoErr(t, err, "make "+refused+" a position of Press A1")

	cfg := config.Defaults()
	cfg.StationUID = "shots.refused"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	var nodes []protocol.NodeInfo
	for _, n := range fx.Nodes {
		name := n.Name
		if n.ParentName != nil && *n.ParentName != "" {
			name = *n.ParentName + "." + n.Name
		}
		info := protocol.NodeInfo{Name: name}
		if n.NodeTypeCode != nil {
			info.NodeType = *n.NodeTypeCode
		}
		if n.Name == refused && tag == "after" {
			info.RefusedHolder = "Line A"
		}
		nodes = append(nodes, info)
	}
	eng.SetCoreNodes(nodes, false)
	// /__shots/at sets the theme t (light unless dark) as the toggle does, opens
	// a page in a same-origin frame the size of the window, clicks click once it
	// is drawn, and, two seconds after sel is drawn (Core's node list may land
	// later and draw it again), scrolls to sel and copies its markup into #drawn,
	// which a --dump-dom of this page reads.
	srv := shotsServer(t, shotsRouter(t, eng), func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/at", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			theme := "light"
			if q.Get("t") == "dark" {
				theme = "dark"
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><style>html,body{margin:0;overflow:hidden}
iframe{border:0;display:block;width:1440px;height:900px}</style><iframe id="f"></iframe><pre id="drawn" hidden></pre><script>
localStorage.setItem('theme', %s);
const f = document.getElementById('f'), SEL = %s, CLICK = %s;
f.src = %s;
const find = q => f.contentDocument && f.contentDocument.querySelector(q);
const wait = async q => {
  for (let i = 0; i < 80; i++) {
    await new Promise(r => setTimeout(r, 100));
    const el = find(q);
    if (el) return el;
  }
  return null;
};
(async () => {
  if (CLICK) { const b = await wait(CLICK); if (b) b.click(); }
  if (!SEL || !(await wait(SEL))) return;
  await new Promise(r => setTimeout(r, 2000));
  const el = find(SEL);
  if (!el) return;
  el.scrollIntoView({ block: 'center' });
  document.getElementById('drawn').textContent = el.outerHTML;
})();
</script>`, strconv.Quote(theme), strconv.Quote(q.Get("sel")), strconv.Quote(q.Get("click")), strconv.Quote(q.Get("src")))
		})
	})

	note := "not taken by Core: claimed by Line A"
	settings := fmt.Sprintf("/processes?process=%d#tab=settings", seeded.ProcessID)
	for _, s := range []struct{ file, path, sel string }{
		{"refused-position-flows-" + tag + ".png", fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, styles[0].ID), ""},
		{"refused-position-settings-" + tag + ".png", settings, `.picker-row[data-value="` + refused + `"]`},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		at := srv.URL + s.path // light: the scheme, with no theme stored
		if s.sel != "" {
			at = srv.URL + "/__shots/at?" + url.Values{"src": {s.path}, "sel": {s.sel}}.Encode()
		}
		args := []string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir=" + t.TempDir(), "--hide-scrollbars", "--blink-settings=preferredColorScheme=1",
			"--window-size=1440,900", "--virtual-time-budget=10000", "--screenshot=" + target, at}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		raw, err := exec.CommandContext(ctx, chrome, args...).CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("chrome %s: %v\n%s", s.file, err, raw)
		}
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		t.Logf("wrote %s (position %s)", target, refused)
	}

	// What each place says, read from the pages themselves, each page's DOM
	// written beside its picture.
	dom := func(path, file string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		raw, err := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run",
			"--user-data-dir="+t.TempDir(), "--virtual-time-budget=10000", "--dump-dom", srv.URL+path).Output()
		testutil.MustNoErr(t, err, "chrome --dump-dom "+path)
		testutil.MustNoErr(t, os.WriteFile(filepath.Join(out, file), raw, 0o644), "write "+file)
		return string(raw)
	}
	// Each page must have drawn what is read: the position's row, the
	// positions table. A page that drew nothing says nothing either way.
	page := dom(settings, "refused-position-settings-"+tag+".html")
	if !strings.Contains(page, `data-value="`+refused+`"`) {
		t.Fatalf("%s: Settings drew no row for %s; nothing to read the note from", tag, refused)
	}
	if got := strings.Contains(page, note); got != (tag == "after") {
		t.Errorf("%s: Settings says %q: %v, want %v", tag, note, got, tag == "after")
	}
	flows := dom(fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, styles[0].ID), "refused-position-flows-"+tag+".html")
	if !strings.Contains(flows, `id="pd-postbl"`) {
		t.Fatalf("%s: the style drew no positions table; nothing to read", tag)
	}
	if strings.Contains(flows, "Core has not taken this") {
		t.Errorf("%s: the positions table says a flow was not taken; %s is in no flow", tag, refused)
	}

	// The picture, its free positions shown: the position's card, in each
	// theme. Chrome's color scheme matches the theme.
	style := fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, styles[0].ID)
	cardAt := func(theme string) string {
		return srv.URL + "/__shots/at?" + url.Values{"src": {style}, "t": {theme},
			"click": {`[data-act="free-toggle"]`}, "sel": {`#pd-svg [data-pos="` + refused + `"]`}}.Encode()
	}
	for _, s := range []struct{ theme, scheme string }{{"light", "1"}, {"dark", "0"}} {
		file := "refused-position-picture-" + tag + "-" + s.theme + ".png"
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		raw, err := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run",
			"--no-default-browser-check", "--user-data-dir="+t.TempDir(), "--hide-scrollbars",
			"--blink-settings=preferredColorScheme="+s.scheme, "--window-size=1440,900",
			"--virtual-time-budget=15000", "--screenshot="+target, cardAt(s.theme)).CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("chrome %s: %v\n%s", file, err, raw)
		}
		if info, err := os.Stat(target); err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		t.Logf("wrote %s (position %s)", target, refused)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	raw, err := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=15000", "--dump-dom", cardAt("light")).Output()
	testutil.MustNoErr(t, err, "chrome --dump-dom the picture")
	drawn := regexp.MustCompile(`(?s)<pre id="drawn"[^>]*>(.*?)</pre>`).FindStringSubmatch(string(raw))
	card := ""
	if drawn != nil {
		card = html.UnescapeString(drawn[1])
	}
	testutil.MustNoErr(t, os.WriteFile(filepath.Join(out, "refused-position-picture-"+tag+".html"), []byte(card), 0o644),
		"write the card's markup")
	if !strings.Contains(card, `data-pos="`+refused+`"`) {
		t.Fatalf("%s: the picture drew no card for %s with its free positions shown; nothing to read", tag, refused)
	}
	class := regexp.MustCompile(`^<g class="([^"]*)"`).FindStringSubmatch(card)
	asRefused := class != nil && strings.Contains(" "+class[1]+" ", " bad ") &&
		strings.Contains(card, ">not taken by Core:<") && strings.Contains(card, ">claimed by Line A<")
	if asRefused != (tag == "after") {
		t.Errorf("%s: the picture draws %s as refused, in Settings' words: %v, want %v; its card: %s",
			tag, refused, asRefused, tag == "after", card)
	}
	if tag == "before" && strings.Contains(card, "not taken by Core") {
		t.Errorf("before: the picture says %s was not taken by Core with no refusal: %s", refused, card)
	}
}
