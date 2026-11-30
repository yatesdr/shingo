//go:build shots

package www

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/shared/scenefixtures"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/service"
	"shingoedge/store/processes"
)

// TestComposerShots photographs the station's flow picture and changeover
// modal at 1280x800 and the desktop Processes page (P0-, D0- to D6-) at
// 1440x900 in headless Chrome, over a dev Edge seeded from synthetic plant A
// (the real engine, router and templates), and checks each state through
// --dump-dom. Hand-run behind the `shots` tag: scripts/composer-shots.sh sets
// COMPOSER_SHOTS_OUT (created); COMPOSER_SHOTS_CHROME overrides chromeBinary.
// The modal is reached by its hash entry, which sets local UI state and writes
// nothing (composer-render.js openFromHash). The station shots:
//
//	u4-schematic.png                   the read-only picture, no scene cached
//	u4-press-index.png                 the index-pair style
//	u4-two-robot-swap.png              the two-robot swap style
//	01-saved.png                       the styles list
//	02-part-list.png                   the part list
//	03-count.png                       how the line runs one part
//	04-which-one.png                   two recipes fit a new pair
//	05-positions.png                   the Spots step
//	05b-confirm-saved.png              a saved style tapped: the confirm
//	05c-spots-deck-selected.png        the Spots step with an on-deck spot selected
//	06-go-mint.png                     Go for a pair no style runs
//	07-go-existing.png                 Go for parts a style runs: resolves to it
//	08-go-running.png                  the running style's parts: nothing to do
//	09-none.png                        no recipe takes the part
//	10-started.png                     the started screen (;hold=1)
//	14-route-strip.png                 one key route, under its card
//	15-two-route-strips.png            two, each under its own card
//	16-route-strip-schematic.png       the strip with no scene cached
//	17-route-strip-synthetic-band.png  under a staging band card (syntheticCellDriver)
//
// Scar: selecting a style drew the picture, then the preview redrew it 400 ms
// later in a frame the positions table had resized, so the drawing re-scaled
// on screen. The floor reported it twice ("zooms out and then refits") and the
// first fix shipped still broken: no screenshot shows motion. The pulse check
// counts the viewBox changes after the first paint.
func TestComposerShots(t *testing.T) {
	out := os.Getenv("COMPOSER_SHOTS_OUT")
	if out == "" {
		t.Skip("COMPOSER_SHOTS_OUT not set; run scripts/composer-shots.sh")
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
	stationID := seeded.Stations["screen-a4"]

	cfg := config.Defaults()
	cfg.StationUID = "shots.press400"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	// Core's catalog has arrived (empty): without it refusePressIndexWhenCoreUnavailable
	// refuses every press-index changeover and the preview bar shows that
	// refusal. Nothing here calls Core; the bin types are set below.
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)

	// What the node-list sync would have delivered: the group membership
	// (as "Group.Child"), the payload→bin-type catalog, and the scene.
	var nodes []protocol.NodeInfo
	for _, n := range fx.Nodes {
		name := n.Name
		if n.ParentName != nil && *n.ParentName != "" {
			name = *n.ParentName + "." + n.Name
		}
		typ := ""
		if n.NodeTypeCode != nil {
			typ = *n.NodeTypeCode
		}
		nodes = append(nodes, protocol.NodeInfo{Name: name, NodeType: typ})
	}
	eng.SetCoreNodes(nodes, false)
	var pbt []protocol.PayloadBinTypeInfo
	for code, types := range fx.PayloadBinTypeCodes() {
		for _, bt := range types {
			pbt = append(pbt, protocol.PayloadBinTypeInfo{PayloadCode: code, BinTypeCode: bt})
		}
	}
	eng.SetPayloadBinTypes(pbt)
	points, edges := wireScene(fx)

	srv := shotsServer(t, shotsRouter(t, eng), func(mux *http.ServeMux) {
		// THE DRIVERS: a screenshot does not click (the dead-buttons story is
		// TestClassicScriptsDoNotCollideOnAPageGlobal's Scar). Each is a page the
		// harness serves, not the product: the real page in a same-origin iframe,
		// real clicks on its real controls, and what happened written into the
		// driver's own DOM for --dump-dom. The product gains no door for them.
		mux.HandleFunc("/__shots/click-d5", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(clickD5Driver(r.URL.Query().Get("process"))))
		})
		// The Add-process sheet, driven end to end. See clickAddProcessDriver.
		mux.HandleFunc("/__shots/click-add", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(clickAddProcessDriver(
				r.URL.Query().Get("name"), r.URL.Query().Get("position"), r.URL.Query().Get("source"))))
		})
		// A cell the plant fixture cannot produce. See syntheticCellDriver.
		mux.HandleFunc("/__shots/synthetic-cell", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(syntheticCellDriver()))
		})
		// D1's style row menu and its add-a-position chooser. See clickMenuDriver.
		mux.HandleFunc("/__shots/menus", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(clickMenuDriver(r.URL.Query().Get("process"), r.URL.Query().Get("style"))))
		})
		// The process sheet, saved with one field changed. See clickEditDriver.
		mux.HandleFunc("/__shots/edit-process", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(clickEditDriver(r.URL.Query().Get("process"), r.URL.Query().Get("name"))))
		})
		// A screen's sheet, saved without touching the positions. See clickScreenDriver.
		mux.HandleFunc("/__shots/screen-note", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(clickScreenDriver(r.URL.Query().Get("process"), r.URL.Query().Get("station"))))
		})
		// The picture's re-fit on a style click, counted. See pulseDriver.
		mux.HandleFunc("/__shots/pulse", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(pulseDriver(r.URL.Query().Get("process"), r.URL.Query().Get("style"))))
		})
		// Settings' own scrolling, measured. See scrollDriver.
		mux.HandleFunc("/__shots/scroll", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(scrollDriver(r.URL.Query().Get("path"))))
		})
		// The apply modal's pickers, answered by clicking. See clickApplyDriver.
		mux.HandleFunc("/__shots/click-apply", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			preset, _ := strconv.ParseInt(r.URL.Query().Get("preset"), 10, 64)
			style, _ := strconv.ParseInt(r.URL.Query().Get("style"), 10, 64)
			_, _ = w.Write([]byte(clickApplyDriver(r.URL.Query().Get("process"), preset, style)))
		})
	})
	shotAt := func(file, hash string) {
		t.Helper()
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		profile := t.TempDir()
		args := []string{
			"--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir=" + profile, "--window-size=1280,800", "--virtual-time-budget=15000",
			// The browser process's log, not the page's (--headless=new keeps the
			// renderer's console off stderr): kept for a renderer crash. The
			// page's errors and geometry are read from the DOM (errRe, shotProbe).
			"--enable-logging=stderr", "--log-level=0",
			"--screenshot=" + target,
			fmt.Sprintf("%s/operator/station/%d%s", srv.URL, stationID, hash),
		}
		cmd := exec.Command(chrome, args...)
		cmd.Dir = out
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("chrome %s: %v\n%s", file, err, raw)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("%s was not written: %v\n%s", target, err, raw)
		}
		if info.Size() < 10_000 {
			t.Fatalf("%s is %d bytes — a blank page, not a picture", target, info.Size())
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if rendererFailure(line) {
				t.Errorf("%s: the renderer failed: %s", file, strings.TrimSpace(line))
			}
		}
		t.Logf("wrote %s (%d bytes)", target, info.Size())
	}
	// dumpDOM renders the same URL again with --dump-dom and returns the
	// serialised page. A screenshot cannot be interrogated; this can.
	dumpDOM := func(hash string) string {
		t.Helper()
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1280,800", "--virtual-time-budget=15000",
			"--dump-dom", fmt.Sprintf("%s/operator/station/%d%s", srv.URL, stationID, hash))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", hash, err)
		}
		return string(out)
	}

	// A page that throws renders the board underneath and photographs as a
	// plausible shot; composer-render.js writes the error to a data attribute
	// the DOM checks read.
	errRe := regexp.MustCompile(`data-composer-error="([^"]*)"`)

	shot := func(file, styleName string) {
		t.Helper()
		styleID, ok := seeded.Styles[styleName]
		if !ok {
			t.Fatalf("style %q not seeded", styleName)
		}
		if err := db.SetActiveStyle(seeded.ProcessID, &styleID); err != nil {
			t.Fatalf("set active style: %v", err)
		}
		shotAt(file, "#flow")
		// THE OVERLAP CHECK on the board's picture (shotProbe, through the frame
		// driver), written beside the PNG for the fixture shots' before/after
		// (TestFixtureShots reads <file>.measure.json) and logged. A finding is a
		// line, not a failure: the u4 shots photograph, they do not pin.
		res := chromeRun{t: t, chrome: chrome, out: out}.measure(srv.URL+frame{
			src: fmt.Sprintf("/operator/station/%d#flow", stationID), w: 1280, h: 800, svg: "#os-flow-svg"}.url(), 1280, 800)
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("%s: the measurement: %v", file, err)
		}
		if err := os.WriteFile(filepath.Join(out, file+".measure.json"), raw, 0o644); err != nil {
			t.Fatalf("%s: write the measurement: %v", file, err)
		}
		t.Logf("%s overlap check: %s", file, res.line())
	}
	// THE TWO STYLES EVERY SHOT NAMES: the index pair and the two-robot swap.
	const idx, swap = "PART SYN-A-S003", "PART SYN-A-S007"

	// THE KEY ROUTE, which no claim in plant A carries: the strip is drawn from
	// a claim's names, so these put one on for the strip's shots and take it
	// off (the u4- shots stay the plain drawing). Only two-robot claims with a
	// staging slot: the strip hangs under the card a trip arrives at, and a
	// claim with no arriving trip has no card.
	routeClaims := func(styleName string) []processes.NodeClaim {
		t.Helper()
		all, err := db.ListStyleNodeClaims(seeded.Styles[styleName])
		if err != nil {
			t.Fatalf("list claims for the key-route shots: %v", err)
		}
		var out []processes.NodeClaim
		for _, c := range all {
			if c.SwapMode == protocol.SwapModeTwoRobot && c.InboundStaging != "" {
				out = append(out, c)
			}
		}
		if len(out) < 2 {
			t.Fatalf("style %q has %d two-robot claims with a staging slot; the strip shots need two",
				styleName, len(out))
		}
		return out
	}
	// Any real waypoint names serve: the strip draws order and direction, not
	// geography (operator-flow.js oneStrip takes no coordinates for them).
	setRoute := func(c processes.NodeClaim, n int) {
		t.Helper()
		route := []string{}
		if n > 0 {
			lms := lmNamesNear(t, points, c.CoreNodeName, 40)
			if len(lms) < n {
				t.Fatalf("the plant fixture has %d LM points within 40 m of %s; this shot needs %d",
					len(lms), c.CoreNodeName, n)
			}
			route = lms[:n]
		}
		in := domain.InputFromClaim(c)
		in.KeyRoute = &route
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in); err != nil {
			t.Fatalf("write the key route on %s: %v", c.CoreNodeName, err)
		}
		t.Logf("key route %v on %s", route, c.CoreNodeName)
	}

	// The schematic first, while no scene is cached — the state a fresh Edge
	// is in — then the scene arrives and the two choreographies are drawn to
	// scale.
	shot("u4-schematic.png", "PART SYN-A-S003")
	// THE STRIP ON THE SCHEMATIC, taken here while the picture is one: the
	// cache is filled on the next line and not emptied after. The strip is drawn by a function that takes no scale parameter,
	// so this and 14- are the same drawing on two layouts.
	{
		cs := routeClaims(swap)
		setRoute(cs[0], 2)
		shot("16-route-strip-schematic.png", swap)
		setRoute(cs[0], 0)
	}
	eng.SetSceneGeometry("shots-a", points, edges)
	shot("u4-press-index.png", "PART SYN-A-S003")
	shot("u4-two-robot-swap.png", "PART SYN-A-S007")

	// HMI SETUP ON (flow_composer_enabled): the modal's part-first screens are
	// setup-on screens (composer-render.js setupOn). The routing set is written
	// first (SeedRoutingSet), or a flow has no source or destination to name.
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "shots")
	if err := db.SetFlowComposerEnabled(seeded.ProcessID, true); err != nil {
		t.Fatalf("open the gate: %v", err)
	}

	// BOTH OFFERED SHAPES ARE NAMED before the station shots, as recipes the
	// modal offers. Named from the candidates, which stamps every style running
	// that shape as a member (CreateFromCandidate; CreateFromStyle stamps
	// nobody). The second is archived after the station shots, which puts its
	// shape back on D6's offer.
	var presetIDs []int64
	var pressIndexID int64
	presetSvc := service.NewProcessService(db)
	{
		offer, err := presetSvc.PresetsFor(seeded.ProcessID)
		if err != nil {
			t.Fatalf("read the migration offer: %v", err)
		}
		if len(offer.Candidates) != 2 {
			t.Fatalf("the plant A seed offers %d shapes; these shots were written against its two", len(offer.Candidates))
		}
		for _, c := range offer.Candidates {
			id, err := presetSvc.CreateFromCandidate(seeded.ProcessID, c.SuggestedName, c.ShapeKey, "s.brown")
			if err != nil {
				t.Fatalf("name %q: %v", c.SuggestedName, err)
			}
			presetIDs = append(presetIDs, id)
			if c.Mode == string(protocol.SwapModeTwoRobotPressIndex) {
				pressIndexID = id
			}
			t.Logf("named %q (preset %d) over %d flows", c.SuggestedName, id, len(c.Members))
		}
	}

	// THE CHANGEOVER MODAL, each screen by its hash entry. The fixture: both
	// shapes named (above), the swap style running, and three parts in the
	// part set that no style runs. Go previews a style that does not exist yet
	// (flow/preview's mint), which writes nothing.
	if swapID, ok := seeded.Styles[swap]; ok {
		if err := db.SetActiveStyle(seeded.ProcessID, &swapID); err != nil {
			t.Fatalf("set active style: %v", err)
		}
	}
	if err := db.ReplaceProcessPayloads(seeded.ProcessID,
		[]string{"SHOT-PART-01", "SHOT-PART-02", "SHOT-PART-03"}); err != nil {
		t.Fatalf("seed the part set: %v", err)
	}
	if len(presetIDs) < 2 {
		t.Fatalf("named %d recipes; the which-one shot needs two", len(presetIDs))
	}
	partsOf := func(styleName string) string {
		claims, err := db.ListStyleNodeClaims(seeded.Styles[styleName])
		if err != nil {
			t.Fatalf("claims of %s: %v", styleName, err)
		}
		var codes []string
		for _, c := range claims {
			codes = append(codes, c.PayloadCode)
		}
		sort.Strings(codes)
		return strings.Join(codes, ",")
	}
	newPair := "SHOT-PART-01,SHOT-PART-02"
	modal := func(file, hash string, want ...string) {
		t.Helper()
		shotAt(file, hash)
		dom := dumpDOM(hash)
		if m := errRe.FindStringSubmatch(dom); m != nil {
			t.Errorf("%s: the page threw: %s", file, html.UnescapeString(m[1]))
		}
		for _, w := range want {
			if !strings.Contains(dom, w) {
				t.Errorf("%s: the modal does not show %q — the shot is of some other screen", file, w)
			}
		}
	}
	modal("01-saved.png", "#compose=saved", "styles", "data-act=\"saved\"")
	// Setup off, a style tapped: the confirm, not the card.
	modal("05b-confirm-saved.png", fmt.Sprintf("#compose=confirm;style=%d", seeded.Styles[idx]),
		"Change over to "+idx+"?", `data-act="start">Start<`)
	if err := db.SetFlowComposerEnabled(seeded.ProcessID, true); err != nil {
		t.Fatalf("turn HMI setup on: %v", err)
	}
	modal("02-part-list.png", "#compose=part", "styles", "SHOT-PART-01", "data-act=\"part\"")
	modal("03-count.png", "#compose=count;parts=SHOT-PART-01", "how does the line run it?")
	modal("04-which-one.png", "#compose=which;parts="+newPair, "Which recipe?")
	// An ungrouped recipe's Spots step carries the plain hint.
	modal("05-positions.png", fmt.Sprintf("#compose=positions;parts=%s;recipe=%d", newPair, presetIDs[0]), "Spots · ",
		"This is where the parts go. Tap one to change where it is")
	// THE SPOTS STEP WITH THE ON-DECK SPOT SELECTED. A second press-index recipe
	// runs PLN_01 from PLN_03, which gives the on-deck spot PLN_02 one place an
	// engineer set up for it: the shot is that card outlined and PLN_03 marked
	// "move here". The recipe is archived straight after.
	{
		if pressIndexID == 0 {
			t.Fatal("plant A named no press-index recipe; the deck shot has no deck")
		}
		// A press-index cell is refused without an outbound destination, so
		// the deck recipe borrows the named recipe's in and out: the shot is
		// about where PLN_02 may go, not where the bins do.
		named, err := db.GetFlowPreset(pressIndexID)
		if err != nil {
			t.Fatalf("read the press-index recipe: %v", err)
		}
		namedCells, _, err := domain.ParseRecipe(named.FlowJSON)
		if err != nil || len(namedCells) == 0 {
			t.Fatalf("the press-index recipe has no cell to borrow from: %v", err)
		}
		shape, err := domain.PresetShapeJSON([]domain.FlowCell{{CoreNodeName: "PLN_01", Role: protocol.ClaimRoleProduce,
			SwapMode: protocol.SwapModeTwoRobotPressIndex, PairedCoreNode: "PLN_03",
			InboundSource: namedCells[0].InboundSource, OutboundDestination: namedCells[0].OutboundDestination}})
		if err != nil {
			t.Fatalf("deck recipe shape: %v", err)
		}
		deckRecipe, err := db.CreateFlowPreset(processes.FlowPresetInput{ProcessID: seeded.ProcessID,
			Name: "Index from PLN_03", FlowJSON: shape, CreatedBy: "s.brown"})
		if err != nil {
			t.Fatalf("deck recipe: %v", err)
		}
		modal("05c-spots-deck-selected.png", fmt.Sprintf("#compose=positions;parts=%s;recipe=%d;sel=PLN_02", newPair, pressIndexID),
			"PLN_02 · on deck for PLN_01", "move here")
		if err := db.ArchiveFlowPreset(deckRecipe); err != nil {
			t.Fatalf("archive the deck recipe: %v", err)
		}
	}
	modal("06-go-mint.png", fmt.Sprintf("#compose=go;parts=%s;recipe=%d", newPair, presetIDs[0]),
		"Change over to", "Start changeover", "Brings ")
	modal("07-go-existing.png", "#compose=go;parts="+partsOf(idx), "Change over to "+idx, "Start changeover")
	modal("08-go-running.png", "#compose=go;parts="+partsOf(swap), "already running")
	modal("09-none.png", "#compose=none;parts=SHOT-PART-01", "An engineer adds the recipe on the desktop")
	modal("10-started.png", fmt.Sprintf("#compose=started;parts=%s;recipe=%d;hold=1", newPair, presetIDs[0]), "Changeover started")
	if err := db.SetFlowComposerEnabled(seeded.ProcessID, false); err != nil {
		t.Fatalf("turn HMI setup off: %v", err)
	}

	// THE ROUTE STRIP: the order the robot is sent through, hung under the card
	// the trip arrives at, so two positions' strips sit under two cards. The
	// routes go on the running style's claims, which the board draws, and stay:
	// D1-flows-running.png is the same cell in the desktop's shorter frame,
	// where the strip has the least room.
	{
		cs := routeClaims(swap)
		swapStyle := seeded.Styles[swap]
		if err := db.SetActiveStyle(seeded.ProcessID, &swapStyle); err != nil {
			t.Fatalf("set active style: %v", err)
		}
		setRoute(cs[0], 2)
		shotAt("14-route-strip.png", "#flow")
		setRoute(cs[1], 2)
		shotAt("15-two-route-strips.png", "#flow")
	}

	// ONE DESTINATION GOES BACK TO WAITING: a row with live styles behind it,
	// re-marked a switched-off backfill, so D3 and D6 are shot over a set with
	// a name not yet adopted. It happens after the station shots: the
	// composer leaves switched-off members out of its choices
	// (StationService.buildComposerData), a waiting destination with them.
	{
		// With counts: the plain read leaves StyleCount zero.
		rows, err := db.ListRoutingNodesWithCounts(seeded.ProcessID)
		if err != nil {
			t.Fatalf("list routing set: %v", err)
		}
		var target *domain.RoutingNode
		for i := range rows {
			if rows[i].Role == domain.RoutingRoleDestination && rows[i].StyleCount > 0 {
				target = &rows[i]
				break
			}
		}
		if target == nil {
			t.Fatal("no derived destination with live styles behind it — D3 cannot show a name awaiting a decision")
		}
		if _, err := db.UpsertRoutingNode(domain.CoreNodeKinds{}, domain.RoutingNodeInput{
			ProcessID: seeded.ProcessID, CoreNodeName: target.CoreNodeName, Role: target.Role,
			Label: target.Label, Sequence: target.Sequence,
			Origin: domain.RoutingOriginBackfill, Enabled: false,
		}); err != nil {
			t.Fatalf("put %s back to waiting: %v", target.CoreNodeName, err)
		}
	}

	// THE DESKTOP PAGE, its theme chosen per shot: header.html takes the theme
	// from localStorage, then prefers-color-scheme, and a fresh profile has no
	// localStorage. Blink's preferredColorScheme (0 dark, 1 light) is what
	// matchMedia answers from, so the page takes a real browser's path.
	// Scar: edge-www-shots-light-theme
	desktopShotAt := func(file, path string, scheme int, size string) {
		t.Helper()
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		profile := t.TempDir()
		// Reduced motion, because a shot is a still: a sheet that opens late in
		// the virtual-time budget is otherwise caught mid fade-in.
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run",
			"--no-default-browser-check", "--user-data-dir="+profile, "--force-prefers-reduced-motion",
			"--blink-settings=preferredColorScheme="+strconv.Itoa(scheme),
			"--window-size="+size, "--virtual-time-budget=15000",
			"--screenshot="+target, srv.URL+path)
		cmd.Dir = out
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("chrome %s: %v\n%s", file, err, raw)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("%s was not written: %v", target, err)
		}
		if info.Size() < 10_000 {
			t.Fatalf("%s is %d bytes — a blank page, not a screen", target, info.Size())
		}
		t.Logf("wrote %s (%d bytes)", target, info.Size())
	}
	desktopShotIn := func(file, path string, scheme int) { t.Helper(); desktopShotAt(file, path, scheme, "1440,900") }
	// The set's default is dark.
	desktopShot := func(file, path string) { t.Helper(); desktopShotIn(file, path, 0) }

	// A staging band, which plant A's fixture does not draw (syntheticCellDriver).
	desktopShotIn("17-route-strip-synthetic-band.png", "/__shots/synthetic-cell", 0)
	// A shot that cannot fail is no check: --screenshot writes whatever
	// rendered, the screen behind the one asked for included. So each desktop
	// state names a selector no other state has, and the DOM is asked.
	desktopDOM := func(label, path, want string) {
		t.Helper()
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=15000", "--dump-dom", srv.URL+path)
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", label, err)
		}
		// The page's own error first, or a throw reports as a missing
		// selector: the symptom, not the cause.
		if m := regexp.MustCompile(`data-pd-error="([^"]*)"`).FindStringSubmatch(string(raw)); m != nil {
			t.Errorf("%s: the page threw: %s", label, html.UnescapeString(m[1]))
		}
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s: the page rendered without %q — the shot is of some other screen", label, want)
		}
	}

	// desktopDump is desktopDOM without an assertion: the driver pages report
	// through their own attributes, so the caller reads them rather than
	// looking for a substring.
	desktopDump := func(label, path string) string {
		t.Helper()
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=15000", "--dump-dom", srv.URL+path)
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", label, err)
		}
		return string(raw)
	}

	// The other half of desktopDOM, for a state whose point is what is not
	// drawn.
	desktopRefuteDOM := func(label, path, unwanted string) {
		t.Helper()
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=15000", "--dump-dom", srv.URL+path)
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", label, err)
		}
		if strings.Contains(string(raw), unwanted) {
			t.Errorf("%s: the page still draws %q", label, unwanted)
		}
	}

	// D1 FITS THE SCREEN, MEASURED: a table whose last columns are off the
	// right edge and a bar below the fold both render plausibly. The page
	// publishes its rendered geometry as data-desktop-fit (reportDesktopFit)
	// and this reads it back.
	deskFitRe := regexp.MustCompile(`data-desktop-fit="([^"]*)"`)
	checkDesktopFits := func(label, path string) {
		t.Helper()
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=15000", "--dump-dom", srv.URL+path)
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom %s: %v", label, err)
		}
		m := deskFitRe.FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatalf("%s: the page published no data-desktop-fit — D1 did not finish drawing", label)
		}
		var fit struct {
			Viewport     []int `json:"viewport"`
			TableScrollW int   `json:"tableScrollW"`
			TableClientW int   `json:"tableClientW"`
			PageScrollW  int   `json:"pageScrollW"`
			BarBottom    int   `json:"barBottom"`
			BarTop       int   `json:"barTop"`
			PicBottom    int   `json:"picBottom"`
			TableTop     int   `json:"tableTop"`
			TableBottom  int   `json:"tableBottom"`
			// The positions box, the add row and the picture's frame.
			ScrollerBottom  int    `json:"scrollerBottom"`
			HasAdd          bool   `json:"hasAdd"`
			HasPairedLine   bool   `json:"hasPairedLine"`
			AddTop          int    `json:"addTop"`
			AddBottom       int    `json:"addBottom"`
			PairedInColumn  int    `json:"pairedInColumn"`
			ScrollerScrollH int    `json:"scrollerScrollH"`
			ScrollerClientH int    `json:"scrollerClientH"`
			ColScrollH      int    `json:"colScrollH"`
			ColClientH      int    `json:"colClientH"`
			PicW            int    `json:"picW"`
			PicH            int    `json:"picH"`
			PicFrameH       int    `json:"picFrameH"`
			ViewBox         string `json:"viewBox"`
			HeaderH         int    `json:"headerH"`
			RowH            int    `json:"rowH"`
			RowsVisible     int    `json:"rowsVisible"`
		}
		if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &fit); err != nil {
			t.Fatalf("%s: data-desktop-fit is not JSON: %v", label, err)
		}
		if len(fit.Viewport) != 2 {
			t.Fatalf("%s: no viewport in the fit report", label)
		}
		vw, vh := fit.Viewport[0], fit.Viewport[1]

		// The table fits exactly: one pixel of overflow is a column an engineer
		// cannot see.
		if fit.TableScrollW > fit.TableClientW {
			t.Errorf("%s: the positions table is %d px wide in a %d px box — it scrolls sideways, so its last columns are off the screen at %dx%d",
				label, fit.TableScrollW, fit.TableClientW, vw, vh)
		}
		if fit.PageScrollW > vw {
			t.Errorf("%s: the page itself is %d px wide in a %d px viewport", label, fit.PageScrollW, vw)
		}

		// The bar ends inside the viewport, and the table sits under the
		// picture.
		if fit.BarBottom > vh {
			t.Errorf("%s: the bottom bar ends at y=%d in a %d px viewport — it is below the fold, and it is where Save lives",
				label, fit.BarBottom, vh)
		}
		if fit.TableTop < fit.PicBottom-1 {
			t.Errorf("%s: the positions table starts at y=%d, above the picture's foot at y=%d", label, fit.TableTop, fit.PicBottom)
		}
		// One vertical scroll, the main column: the rows' box scrolls sideways,
		// not down (TestDesktopMainColumnIsTheOneVerticalScroller pins the CSS).
		if fit.ScrollerScrollH > fit.ScrollerClientH {
			t.Errorf("%s: the rows' box is %d px of content in %d px — it scrolls down, and only the column may",
				label, fit.ScrollerScrollH, fit.ScrollerClientH)
		}
		// The add control is the row closing the table, inside the positions
		// box (positionsTable's addRow).
		if !fit.HasAdd {
			t.Errorf("%s: the positions box has no add-a-position control", label)
		} else {
			if fit.AddTop < fit.TableTop-1 {
				t.Errorf("%s: the add control starts at y=%d, above the positions box at y=%d",
					label, fit.AddTop, fit.TableTop)
			}
		}
		// THE VIEWBOX IS THE FRAME. Not a constant: the drawing is laid out at
		// the frame's width and its own height rather than scaled into a box.
		if want := fmt.Sprintf("0 0 %d %d", fit.PicW, fit.PicH); fit.ViewBox != want {
			t.Errorf("%s: the picture's viewBox is %q for a %dx%d frame — want %q, or the browser is scaling the whole drawing, cards and type included",
				label, fit.ViewBox, fit.PicW, fit.PicH, want)
		}
		// The frame holds the whole picture (TestDesktopPictureIsNeverClipped
		// pins the CSS).
		if fit.PicFrameH < fit.PicH {
			t.Errorf("%s: the picture's frame is %d px tall for a %d px picture — it is clipped",
				label, fit.PicFrameH, fit.PicH)
		}
		// The paired-above line is the last row: reachable by scrolling the
		// column.
		if fit.HasPairedLine && fit.PairedInColumn > fit.ColScrollH+1 {
			t.Errorf("%s: the paired-above line ends %d px into a %d px column — it cannot be reached",
				label, fit.PairedInColumn, fit.ColScrollH)
		}
		// Rows on screen as the page opens are logged, not floored: the picture
		// takes its own height, so how many rows show above the fold is the
		// picture's to decide and the column scrolls to the rest. Counted from
		// the MEASURED row height — `.pd-postbl td` says 32 px and a rendered
		// row is taller, because the chips inside it carry their own padding.
		t.Logf("%s rows: %d whole on screen (header %d, row %d) · column %d in %d",
			label, fit.RowsVisible, fit.HeaderH, fit.RowH, fit.ColScrollH, fit.ColClientH)
		t.Logf("%s fits: viewport %dx%d · table %d in %d · picture %dx%d in %d (viewBox %q) foot %d · box %d..%d · add %d..%d · bar %d..%d",
			label, vw, vh, fit.TableScrollW, fit.TableClientW, fit.PicW, fit.PicH, fit.PicFrameH, fit.ViewBox, fit.PicBottom,
			fit.TableTop, fit.TableBottom, fit.AddTop, fit.AddBottom, fit.BarTop, fit.BarBottom)
	}

	desktopShot("P0-processes.png", "/processes")
	// D1 on a style that is not running (#style=), the changeover case; d1run
	// below is the running one. TestStaticAssets_EveryTagThePagesNameIsServedAndCompressed
	// checks the assets these pages name, without a browser.
	d1 := fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, seeded.Styles[idx])
	desktopShot("D1-flows-selected.png", d1)
	// The part chip's popover: the process's parts, Core's catalog under them.
	desktopShot("D1-part-popover.png", d1+";part=PLN_01")
	// A smaller laptop's frame.
	desktopShotAt("D1-flows-running-1366.png", fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, seeded.Styles[swap]), 0, "1366,768")
	desktopDOM("D1 part popover offers Core's catalog", d1+";part=PLN_01", "Add from Core’s catalog")
	// D1 in the light theme, the same state (Scar: edge-www-shots-light-theme).
	desktopShotIn("D1-flows-selected-light.png", d1, 1)
	d1run := fmt.Sprintf("/processes?process=%d#style=%d", seeded.ProcessID, seeded.Styles[swap])
	desktopShot("D1-flows-running.png", d1run)
	// A save to the running style takes effect on the next trip, not at the
	// next changeover: every runtime reader resolves its claim when it needs
	// one (engine refuseRunningPositionMove; docs/data-model.md, "Saving the
	// running style's flow"). The bar says so.
	for _, want := range []string{
		"running — saved changes take effect on the next trip",
		"an order already on its way finishes as planned",
	} {
		desktopDOM("D1 running bar", d1run, want)
	}
	desktopRefuteDOM("the running bar does not send them to a changeover", d1run,
		"apply at the next changeover")
	// Running is a state, not a sentence: the rail's tag says the state and the
	// bar says the sentence whole, so the header's narrow sub line does not
	// repeat it.
	desktopDOM("D1 running tag", d1run, `class="pd-tag run">running<`)
	desktopRefuteDOM("D1 header says it once", d1run, `· running — a saved change applies`)

	// D1's headings are the claim's own field names, read from flowspec.Label:
	// a pin with its own spelling of the word drifts from the label it pins.
	for _, f := range []flowspec.Field{
		flowspec.InboundSource, flowspec.OutboundDestination,
		flowspec.KeyRoute, flowspec.PairedCoreNode,
	} {
		desktopDOM("D1 field names", d1, "<th>"+flowspec.Label(f)+"</th>")
	}
	for _, gone := range []string{"New bins from", "Old bins to", "Robot drives via"} {
		desktopRefuteDOM("D1 invents no second name", d1, gone)
	}
	// What a position sets for the style opens from its row's Advanced.
	desktopDOM("D2 a row's Advanced", d1, `data-act="adv-open"`)
	// The list draws one table per group, each `pd-tbl pd-proctbl`.
	desktopDOM("P0 processes", "/processes", `class="pd-tbl pd-proctbl"`)

	// EDIT PROCESS CHANGES ONE FIELD AND NOTHING ELSE. The sheet saves a diff
	// of the process, its screen's positions and its routing set against what
	// it opened on, so it has to open on what is there: one that opens on
	// blanks deletes whatever it failed to read. The name changes; the store
	// says nothing else moved.
	{
		beforeProc, err := db.GetProcess(seeded.ProcessID)
		if err != nil {
			t.Fatalf("read the process: %v", err)
		}
		beforeNodes, err := db.ListProcessNodesByStation(stationID)
		if err != nil {
			t.Fatalf("read the screen's positions: %v", err)
		}
		beforeRouting, err := db.ListRoutingNodes(seeded.ProcessID)
		if err != nil {
			t.Fatalf("read the routing set: %v", err)
		}

		const want = "edited by the shots driver"
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/edit-process?process=%d&name=%s", srv.URL,
				seeded.ProcessID, url.QueryEscape(want)))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom edit-process: %v", err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("Edit process: %q (step %q)", got, attr("step"))
		} else {
			t.Logf("Edit process: sheet opened on name %q, %s positions, %s sources, %s destinations",
				attr("name"), attr("positions"), attr("sources"), attr("dests"))
			if attr("name") != beforeProc.Name {
				t.Errorf("the sheet opened on name %q, want %q — it must open on what is there",
					attr("name"), beforeProc.Name)
			}
			if attr("positions") == "0" {
				t.Error("the sheet opened with an empty positions picker; saving a diff from that " +
					"deletes every position the screen claims")
			}
			afterProc, err := db.GetProcess(seeded.ProcessID)
			if err != nil {
				t.Fatalf("read the process back: %v", err)
			}
			if afterProc.Name != want {
				t.Errorf("name = %q, want %q — the edit did not land", afterProc.Name, want)
			}
			sameStyle := func(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
			if afterProc.Description != beforeProc.Description ||
				!sameStyle(afterProc.ActiveStyleID, beforeProc.ActiveStyleID) ||
				!sameStyle(afterProc.TargetStyleID, beforeProc.TargetStyleID) ||
				afterProc.CounterPLCName != beforeProc.CounterPLCName ||
				afterProc.CounterTagName != beforeProc.CounterTagName ||
				afterProc.CounterEnabled != beforeProc.CounterEnabled {
				t.Errorf("editing the name moved another column: before %+v after %+v",
					beforeProc, afterProc)
			}
			// The shots after this one name the process as seeded.
			if _, err := db.Exec(`UPDATE processes SET name=? WHERE id=?`, beforeProc.Name, seeded.ProcessID); err != nil {
				t.Fatalf("restore the process's name: %v", err)
			}
			afterNodes, err := db.ListProcessNodesByStation(stationID)
			if err != nil {
				t.Fatalf("read the positions back: %v", err)
			}
			if len(afterNodes) != len(beforeNodes) {
				t.Errorf("editing the name changed the screen's positions: %d -> %d",
					len(beforeNodes), len(afterNodes))
			}
			afterRouting, err := db.ListRoutingNodes(seeded.ProcessID)
			if err != nil {
				t.Fatalf("read the routing set back: %v", err)
			}
			if len(afterRouting) != len(beforeRouting) {
				t.Errorf("editing the name changed the routing set: %d -> %d rows",
					len(beforeRouting), len(afterRouting))
			}
		}
	}
	desktopDOM("D1 flows", d1, `class="pd-postbl"`)
	// Staging and the partner are separate columns, and a column no row uses
	// is not drawn (positionsTable): no Index Swap row of d1 stages, so Staging
	// is looked for on d1run, whose 2-Robot Swap rows do.
	desktopDOM("D1 staging column", d1run, `<th>Staging</th>`)
	// The one "+ Add a position" is the row closing the table.
	desktopDOM("D1 add-position control", d1, `class="pd-addrowbtn" data-act="add-position"`)
	checkDesktopFits("D1 flows", d1)

	// THE MENUS STAY OPEN, AND ADDING A POSITION ADDS A ROW, in a real browser
	// (TestProcessesDesktopPopoverActs pins the menus under node, with their
	// story). A position added with no mode would turn its cell on and draw
	// nothing.
	{
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/menus?process=%d&style=%d", srv.URL, seeded.ProcessID, seeded.Styles[idx]))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom menus: %v", err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("D1 menus: %q (step %q, menu open %q with %q items, chooser %q)",
				got, attr("step"), attr("menuopen"), attr("menuitems"), attr("addopen"))
		} else {
			t.Logf("D1 menus: style ⋯ open=%s with %s items; add-position chooser=%s, rows added=%s",
				attr("menuopen"), attr("menuitems"), attr("addopen"), attr("rowsadded"))
			if attr("menuopen") != "yes" {
				t.Error("the style row's ⋯ menu is not open a frame after it was clicked — " +
					"every verb a style has (rename, CATID, clone, mark as running, delete) " +
					"lives in it and has no other door")
			}
			if attr("menuitems") == "0" {
				t.Error("the style menu opened empty")
			}
			if attr("rowsadded") != "" && attr("rowsadded") != "1" {
				t.Errorf("+ Add a position added %q rows; a cell turned on with no mode is drawn "+
					"nowhere, stays in the free list, and blocks Save from a finding about a "+
					"position that is not on screen", attr("rowsadded"))
			}
		}
	}

	// THE PICTURE DOES NOT RE-FIT AFTER THE FIRST PAINT: neither the viewBox
	// nor the drawing changes in the 1.5 s after a style click, the preview
	// landing included (pulseDriver; the story is this test's Scar).
	{
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/pulse?process=%d&style=%d", srv.URL, seeded.ProcessID, seeded.Styles[swap]))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom pulse: %v", err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("D1 style click: %q (step %q)", got, attr("step"))
		} else {
			t.Logf("D1 style click: viewBox %q at first paint, %q after 1.5s; %s redraws, %s viewBox changes",
				attr("first"), attr("last"), attr("swaps"), attr("boxes"))
			t.Logf("D1 style click heights bar/posbox/pic/head: %s -> %s",
				attr("sizesfirst"), attr("sizeslast"))
			if attr("first") != attr("last") {
				t.Errorf("the picture re-fitted after the engineer saw it: viewBox %q at first paint, "+
					"%q 1.5s later.\n  That is the \"zooms out and then refits\" report: the frame is "+
					"measured before redrawPositionsTable changes the table's height, and .pd-pic gives "+
					"way to the table.", attr("first"), attr("last"))
			}
			if attr("boxes") != "0" {
				t.Errorf("the viewBox was rewritten %s time(s) after the first paint — every one of "+
					"those re-scales the whole drawing", attr("boxes"))
			}
			// The preview lands in this window and must not redraw an
			// identical picture: that is the flicker half.
			if attr("swaps") != "0" {
				t.Errorf("the picture's contents were replaced %s time(s) after the first paint; the "+
					"preview only sets model.preview, so an unchanged drawing must not be written again",
					attr("swaps"))
			}
		}
	}

	// D1's staging picker is TestProcessSetupPagePins' (picker-options.txt) and
	// TestFixtureShots' picker shots: plant A's Index Swap row reads no staging,
	// so it draws no staging pick.
	d4 := fmt.Sprintf("/processes?process=%d#tab=screens", seeded.ProcessID)
	d5 := fmt.Sprintf("/processes?process=%d#tab=settings", seeded.ProcessID)
	desktopShot("D4-operator-screens.png", d4)
	desktopShot("D5-settings.png", d5)
	// #tab=screens lands on Settings' Screens and positions (hashTab), where a
	// screen's row carries the Rename the screen-note driver below clicks.
	desktopDOM("D4 operator screens", d4, `data-act="screen-edit"`)
	desktopShot("D0-add-process.png", "/processes#add=1")
	// The process sheet has no hash entry: clickEditDriver reaches it by its
	// click, above.

	// EDITING A SCREEN'S NOTE KEEPS ITS POSITIONS: claimed-nodes is a set-to,
	// so a sheet that sent an empty list would take every position off the
	// screen. Driven by a real click and read back from the store
	// (TestProcessSetupPagePins' requests-screen-sheet.txt pins the writes).
	{
		before, err := db.ListProcessNodesByStation(stationID)
		if err != nil {
			t.Fatalf("read the station's positions: %v", err)
		}
		if len(before) == 0 {
			t.Fatal("the fixture's screen claims no positions; this check cannot see the bug " +
				"it was written for")
		}
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/screen-note?process=%d&station=%d", srv.URL, seeded.ProcessID, stationID))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom screen-note: %v", err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("D4 screen note: %q (step %q)", got, attr("step"))
		} else {
			after, err := db.ListProcessNodesByStation(stationID)
			if err != nil {
				t.Fatalf("read the positions back: %v", err)
			}
			t.Logf("D4 screen note: %d positions before, %d after; D4 drew %s chips, the sheet drew a positions picker: %s",
				len(before), len(after), attr("chipsontab"), attr("sheetpicker"))
			if len(after) != len(before) {
				t.Errorf("editing the NOTE changed the screen's positions: %d before, %d after. "+
					"claimed-nodes is a set-to, so a sheet that opens on an empty picker deletes "+
					"every position the screen owns.", len(before), len(after))
			}
			if attr("sheetpicker") != "no" {
				t.Error("the screen sheet draws a positions picker again: it must open on what the " +
					"screen claims, or a note's save deletes every position (a set-to)")
			}
		}
	}
	desktopDOM("D5 settings", d5, `class="pd-seg"`)
	// D3, the routing set, is a section of Settings beside the gate it is the
	// precondition for (creating one is the Add-process sheet's), so its shot
	// is of D5.
	desktopShot("D3-routing-set.png", d5)
	// A role is one picker box and its chips are the set: putting a name in
	// is the intent to use it, so there is no per-row switch (the whole-set
	// switch is HMI setup).
	desktopDOM("D3 routing chips", d5, `class="picker-chip"`)
	desktopRefuteDOM("no per-row routing switches", d5, `data-act="rs-toggle"`)
	// The routing set draws no plant map.
	desktopRefuteDOM("D3 draws no map toggle", d5, `data-act="st-showmap"`)
	desktopRefuteDOM("D3 draws no map marks", d5, `class="mp-`)
	// EVERY TAB REACHES ITS OWN END. The page cannot grow (body.pd-body is
	// 100vh, overflow hidden), so a tab taller than the shell scrolls inside
	// it, or its foot is content an engineer cannot reach. Every tab is
	// measured. Scar: edge-www-desktop-tab-scroll.
	for _, tab := range []struct{ label, path string }{
		{"P0 list", "/processes"},
		{"D1 flows", d1},
		{"D4 screens", d4},
		{"D5 settings", d5},
		{"D6 presets", fmt.Sprintf("/processes?process=%d#tab=presets", seeded.ProcessID)},
	} {
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/scroll?path=%s", srv.URL, url.QueryEscape(tab.path)))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom scroll %s: %v", tab.label, err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("%s scroll: %q (step %q)", tab.label, got, attr("step"))
			continue
		}
		t.Logf("%s scroll: content %s in a %s box (overflows=%s), scrolled to %s; body %s in %s",
			tab.label, attr("scrollh"), attr("clienth"), attr("overflows"),
			attr("scrolledto"), attr("bodyscrollh"), attr("bodyclienth"))
		if attr("overflows") == "yes" && attr("scrolledto") == "0" {
			t.Errorf("%s has content below the fold and will not scroll to it — the tab's body is "+
				"being clipped by the shell instead of scrolling inside it", tab.label)
		}
		if attr("bodyscrollh") != "" && attr("bodyclienth") != "" &&
			attr("bodyscrollh") != attr("bodyclienth") {
			t.Errorf("%s grew the shell (body scrollHeight %s vs viewport %s) — the app shape is "+
				"that the page never scrolls and each tab scrolls inside it",
				tab.label, attr("bodyscrollh"), attr("bodyclienth"))
		}
	}
	// The three roles are three boxes of Settings' one set pick, read Inbound,
	// Staging and Outbound (ROUTING_GROUPS; the keys stay source, staging and
	// destination); shared/set-pick.js draws each box's button as a dot, the
	// word, then its count or mark.
	for _, role := range []string{"Inbound", "Staging", "Outbound"} {
		desktopDOM("D3 "+role, d5, `<i class="setpick-dot" aria-hidden="true"></i>`+role+"<")
	}
	// The boxes share one node picker.
	desktopDOM("D3 node picker", d5, `class="pd-npk"`)
	// No routing tab: one door onto the set.
	desktopRefuteDOM("no routing tab", d5, `data-tab="routing"`)

	// D5'S SAVE, CLICKED (clickD5Driver), and checked from both ends: the
	// driver says the app bar re-read the gate, and the store says the row
	// flipped, since a page that redrew from its own state would satisfy the
	// first alone.
	gateBefore, err := db.GetProcess(seeded.ProcessID)
	if err != nil {
		t.Fatalf("read the gate before the click: %v", err)
	}
	{
		profile := t.TempDir()
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom",
			fmt.Sprintf("%s/__shots/click-d5?process=%d", srv.URL, seeded.ProcessID))
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom click-d5: %v", err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("D5 save click: %q (step %q).\n"+
				"  This is the one check in this file that presses a button. Every other one renders, "+
				"and a page whose write bodies are undefined renders perfectly.", got, attr("step"))
		} else {
			t.Logf("D5 save click: gate %s -> %s, the app bar re-read it", attr("before"), attr("after"))
		}
	}
	gateAfter, err := db.GetProcess(seeded.ProcessID)
	if err != nil {
		t.Fatalf("read the gate after the click: %v", err)
	}
	if gateAfter.FlowComposerEnabled == gateBefore.FlowComposerEnabled {
		t.Errorf("the gate is still %v after the click — the page redrew but the write never landed",
			gateBefore.FlowComposerEnabled)
	}
	// Put it back, so no state after this one depends on the click.
	if err := db.SetFlowComposerEnabled(seeded.ProcessID, gateBefore.FlowComposerEnabled); err != nil {
		t.Fatalf("restore the gate after the click: %v", err)
	}

	// ADD PROCESS, CLICKED END TO END (clickAddProcessDriver), then read from
	// the store. Twice, with a routing set and without: the gate stays shut
	// both times, since writing the set is not the decision to open the cell
	// to the floor.
	for _, tc := range []struct {
		name     string
		process  string
		position string
		source   string
		wantGate bool
	}{
		{"with a routing set", "Press Made A", "SMN_011", "Supermarket Empty Totes", false},
		{"with none", "Press Made B", "SMN_012", "", false},
	} {
		profile := t.TempDir()
		u := fmt.Sprintf("%s/__shots/click-add?name=%s&position=%s&source=%s", srv.URL,
			url.QueryEscape(tc.process), url.QueryEscape(tc.position), url.QueryEscape(tc.source))
		cmd := exec.Command(chrome,
			"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
			"--user-data-dir="+profile, "--window-size=1440,900",
			"--virtual-time-budget=30000", "--dump-dom", u)
		cmd.Dir = out
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("chrome --dump-dom click-add (%s): %v", tc.name, err)
		}
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(string(raw))
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("Add process %s: %q (step %q).\n"+
				"  This is the check that presses the button. Every other one renders, and a page "+
				"whose write bodies are undefined renders the sheet and creates nothing.", tc.name, got, attr("step"))
			continue
		}
		t.Logf("Add process %s: created and opened %s", tc.name, attr("opened"))

		// ── the store's half ────────────────────────────────────────────
		rows, err := db.ListProcesses()
		if err != nil {
			t.Fatalf("list processes: %v", err)
		}
		madeID := int64(0)
		for _, r := range rows {
			if r.Name == tc.process {
				madeID = r.ID
			}
		}
		if madeID == 0 {
			t.Errorf("Add process %s: the page said OK and no process is named %q", tc.name, tc.process)
			continue
		}
		made, err := db.GetProcess(madeID)
		if err != nil {
			t.Fatalf("read the created process: %v", err)
		}
		if made.FlowComposerEnabled != tc.wantGate {
			t.Errorf("Add process %s: flow_composer_enabled = %v, want %v — the gate opens on a "+
				"an engineer turns it on in Settings (brief U0, 2026-10-18)",
				tc.name, made.FlowComposerEnabled, tc.wantGate)
		}
		stations, err := db.ListOperatorStationsByProcess(made.ID)
		if err != nil {
			t.Fatalf("list stations: %v", err)
		}
		if len(stations) != 1 || stations[0].Name != tc.process+" Screen" {
			t.Errorf("Add process %s: screens = %+v, want one named %q", tc.name, stations, tc.process+" Screen")
			continue
		}
		// The positions are minted by the claimed-nodes write (SetNodes).
		nodes, err := db.ListProcessNodesByStation(stations[0].ID)
		if err != nil {
			t.Fatalf("list process nodes: %v", err)
		}
		if len(nodes) != 1 || nodes[0].CoreNodeName != tc.position {
			names := make([]string, 0, len(nodes))
			for _, n := range nodes {
				names = append(names, n.CoreNodeName)
			}
			t.Errorf("Add process %s: positions = %v, want [%s]", tc.name, names, tc.position)
		}
		routing, err := db.ListRoutingNodes(made.ID)
		if err != nil {
			t.Fatalf("list routing nodes: %v", err)
		}
		if tc.source == "" {
			if len(routing) != 0 {
				t.Errorf("Add process %s: routing set = %+v, want none", tc.name, routing)
			}
			continue
		}
		if len(routing) != 1 {
			t.Errorf("Add process %s: routing set = %+v, want one row", tc.name, routing)
			continue
		}
		// One pick, one row, in the role its box names.
		r := routing[0]
		if r.CoreNodeName != tc.source || r.Role != domain.RoutingRoleSource || !r.Enabled {
			t.Errorf("Add process %s: routing row = %+v, want %s as an enabled source",
				tc.name, r, tc.source)
		}
		if r.Origin != domain.RoutingOriginEngineer {
			t.Errorf("Add process %s: origin = %q, want %q — the server stamps the author",
				tc.name, r.Origin, domain.RoutingOriginEngineer)
		}
	}

	// D6, RECIPES, made as an engineer makes them: one named shape with a
	// member edited away from it (drift is computed on each read; no flag is
	// written), the other shape back on offer, so one page shows both
	// sections. Shot over the destination left waiting above: the routing
	// switch filters what operators are offered, not what a flow may name.
	// PIN: TestFlowPreset_RefusesANodeOutsidePositionsAndRoutingSet
	{
		rows, err := db.ListRoutingNodes(seeded.ProcessID)
		if err != nil {
			t.Fatalf("list routing set before D6: %v", err)
		}
		parked := 0
		for _, r := range rows {
			if !r.Enabled {
				parked++
				t.Logf("D6 fixture: %s (%s) stays un-adopted, and D6 is shot over it (R4)", r.CoreNodeName, r.Role)
			}
		}
		if parked == 0 {
			t.Fatal("no un-adopted routing row left by D3's block — R4's pin has nothing to prove")
		}
	}

	// The second shape goes back on offer by archiving the preset that named
	// it: the offer reads the active presets, not the members' provenance,
	// which archiving keeps (TestPresets_ArchiveHidesItAndKeepsProvenance).
	presetID := presetIDs[0]
	presetName := ""
	if err := presetSvc.Archive(presetIDs[1]); err != nil {
		t.Fatalf("archive the second preset: %v", err)
	}

	// A drifted member, made by editing a member away from the shape.
	{
		view, err := presetSvc.PresetsFor(seeded.ProcessID)
		if err != nil {
			t.Fatalf("read the presets back: %v", err)
		}
		var row *service.PresetRow
		for i := range view.Presets {
			if view.Presets[i].ID == presetID {
				row = &view.Presets[i]
			}
		}
		if row == nil {
			t.Fatalf("the preset just named is not in the read")
		}
		presetName = row.Name
		if len(row.Members) < 2 {
			t.Fatalf("the preset has %d members; D6's shot needs one to drift and one to stay in step",
				len(row.Members))
		}
		victim := row.Members[0].StyleID
		claims, err := db.ListStyleNodeClaims(victim)
		if err != nil {
			t.Fatalf("read the victim's claims: %v", err)
		}
		if len(claims) == 0 {
			t.Fatal("the victim has no claim to edit")
		}
		in := domain.InputFromClaim(claims[0])
		// One field, the outbound destination, so the member reads drifted on
		// it in the claim's own label (flowspec.Label).
		in.OutboundDestination = "Supermarket Empty Totes"
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in); err != nil {
			t.Fatalf("drift the victim: %v", err)
		}
		after, err := presetSvc.PresetsFor(seeded.ProcessID)
		if err != nil {
			t.Fatalf("re-read after the drift: %v", err)
		}
		// The counts are TestPresets_DriftIsComputedFromTruth's; this logs the
		// state the shot is taken over.
		d := after.Presets[0].Drifted
		t.Logf("D6 fixture: %q keeps %d members, style %d (%s) drifted on %v; %q back on offer",
			presetName, len(after.Presets[0].Members), victim, d[0].Name, d[0].Fields,
			after.Candidates[0].SuggestedName)
	}

	// The style the apply modal's shot ticks: not the running one, and not one
	// already running the named shape (that row reads `already this shape`).
	// So a member of the shape still unnamed, the migration this modal makes.
	var tickStyle int64
	{
		view, err := eng.ProcessService().PresetsFor(seeded.ProcessID)
		if err != nil {
			t.Fatalf("read the offer for a tick target: %v", err)
		}
		running := int64(0)
		if p, err := db.GetProcess(seeded.ProcessID); err == nil && p.ActiveStyleID != nil {
			running = *p.ActiveStyleID
		}
		for _, c := range view.Candidates {
			for _, m := range c.Members {
				if m != running {
					tickStyle = m
					break
				}
			}
			if tickStyle != 0 {
				break
			}
		}
		if tickStyle == 0 {
			t.Fatal("no unnamed-shape style that the press is not running — the apply shot has nothing to change")
		}
		t.Logf("D6 fixture: the apply modal ticks style %d (running is %d)", tickStyle, running)
	}

	d6 := fmt.Sprintf("/processes?process=%d#tab=presets", seeded.ProcessID)
	d6open := fmt.Sprintf("/processes?process=%d#tab=presets;preset=%d", seeded.ProcessID, presetID)
	desktopShot("D6-presets.png", d6)
	desktopShot("D6-presets-member-expanded.png", d6open)
	desktopDOM("D6 presets", d6, `class="pd-tbl pd-presettbl"`)
	// The offer is a section of the same page: the found shapes are rows of
	// their own (candidateRow), not a table.
	desktopDOM("D6 found shapes", d6, `<div class="pd-cand" data-cand=`)
	// Drift is drawn as a warning, not the accent.
	desktopDOM("D6 drift", d6, `class="pd-warn"`)
	desktopDOM("D6 member list", d6open, `class="pd-mem"`)
	// The drifted line names the field by flowspec.Label, the word the column
	// heading uses.
	desktopDOM("D6 named field", d6open, flowspec.Label(flowspec.OutboundDestination))

	// THE APPLY MODAL, one part ticked (;tick=) and its previewed diff drawn:
	// a save is agreed from the preview on screen.
	d6apply := fmt.Sprintf("/processes?process=%d#tab=presets;apply=%d;tick=%d",
		seeded.ProcessID, presetID, tickStyle)
	desktopShot("D6-apply-modal.png", d6apply)
	desktopDOM("D6 apply modal", d6apply, `class="pd-modal pd-apply"`)
	desktopDOM("D6 apply diff", d6apply, `class="pd-diff"`)
	// Only the row the hash ticked carries a diff.
	desktopDOM("D6 apply tick", d6apply, `class="pd-tick on"`)
	// A preset carries no part, so a position the new shape drops releases
	// its part: the diff says which, and the part is a finding on the flow.
	desktopDOM("D6 apply unplaced", d6apply, `will need a position`)
	// The preview's own findings are on the row too (on this fixture, two
	// cells with no part), so an engineer does not meet them as a 422 after
	// Save.
	desktopDOM("D6 apply row findings", d6apply, `class="pd-warn"`)
	// The title names the shape's positions: the preset's name is whatever the
	// engineer typed.
	desktopDOM("D6 apply title names the positions", d6apply, `PLN_01 / PLN_04`)
	// Each recipe row has its menu (Rename among its verbs).
	desktopDOM("D6 rename in the menu", d6, `data-act="preset-menu"`)

	// THE MODAL OFFERS NO SAVE SHINGO WOULD REFUSE. The applied shape brings
	// two positions the part does not run, with nobody to put on them: the
	// modal asks which part, inline, and the row is out of the count until it
	// is answered.
	desktopDOM("D6 apply asks", d6apply, `data-act="papply-pick"`)
	desktopDOM("D6 apply asks by position", d6apply, `PLN_01 · which part? ▾`)
	desktopDOM("D6 apply counts none", d6apply, `>Save to 0 parts<`)
	// No order count over a row that cannot be saved: findings replace it.
	desktopRefuteDOM("D6 apply hides the order count", d6apply, `orders after the change`)

	// The same row, answered by clicking (clickApplyDriver). The assertions
	// come back through the driver's attributes: --dump-dom serialises the top
	// document and the page is in an iframe.
	d6picked := fmt.Sprintf("/__shots/click-apply?process=%d&preset=%d&style=%d",
		seeded.ProcessID, presetID, tickStyle)
	desktopShot("D6-apply-modal-answered.png", d6picked)
	{
		dom := desktopDump("D6 apply answered", d6picked)
		attr := func(name string) string {
			m := regexp.MustCompile(`data-` + name + `="([^"]*)"`).FindStringSubmatch(dom)
			if m == nil {
				return ""
			}
			return html.UnescapeString(m[1])
		}
		if got := attr("result"); got != "OK" {
			t.Errorf("D6 apply answered: %q (step %q). saw: save=%q pickers=%q warn=%q row=%q",
				got, attr("step"), attr("saw-label"), attr("saw-pickers"), attr("saw-warn"), attr("saw-row"))
		}
		// A click proves the chips are wired (the modal draws on #pd-scrim,
		// outside #pd-root): the questions fall. Not `Save to 1 part`: on this
		// fixture the second position's offer lacks the part the row still
		// needs, an open product question this harness does not paper over.
		// Scar: edge-www-apply-modal-scrim-clicks
		before, left := attr("pickers-before"), attr("pickers-left")
		if before == "" || before == "0" {
			t.Errorf("D6 apply answered: the row began with %q questions — nothing to click", before)
		}
		if left >= before {
			t.Errorf("D6 apply answered: %s question(s) before the clicks and %s after — the chip is "+
				"not wired to a handler", before, left)
		}
	}

	// D1's Save as recipe, disabled while the draft is dirty.
	desktopDOM("D1 save as preset", d1, `data-act="save-preset"`)

	time.Sleep(200 * time.Millisecond) // let the last SSE client drop before the server closes
}

// wireScene is the pull as a full node-list response would have carried it.
func wireScene(fx scenefixtures.Plant) ([]protocol.ScenePointInfo, []protocol.SceneEdgeInfo) {
	var pts []protocol.ScenePointInfo
	for _, p := range fx.ScenePoints {
		x, y, d := p.PosX, p.PosY, p.Dir
		pts = append(pts, protocol.ScenePointInfo{InstanceName: p.InstanceName, ClassName: p.ClassName, PosX: &x, PosY: &y, Dir: &d})
	}
	var eds []protocol.SceneEdgeInfo
	for _, e := range fx.SceneEdges {
		fx0, fy0, tx0, ty0 := e.FromX, e.FromY, e.ToX, e.ToY
		info := protocol.SceneEdgeInfo{From: e.FromName, To: e.ToName, FromX: &fx0, FromY: &fy0, ToX: &tx0, ToY: &ty0,
			Ctrl1X: e.Ctrl1X, Ctrl1Y: e.Ctrl1Y, Ctrl2X: e.Ctrl2X, Ctrl2Y: e.Ctrl2Y}
		eds = append(eds, info)
	}
	return pts, eds
}

// syntheticCellDriver draws a cell the plant fixture cannot produce: a staging
// band, the lanes a choreography stages in that are not positions of the cell,
// with a route strip hanging under a band card. No style in plant A stages
// outside its cell's positions, so no plant state draws one. Every other shot
// is the product's page over seeded state; this is the real renderer,
// stylesheet and model over a cell written here, the cell operator-flow.test.js
// asserts over ("staging slots and the route strip under a slot"), rather than
// plant rows invented until a band appears.
func syntheticCellDriver() string {
	// data-theme=dark: shared/tokens.css hangs the palette off it, so without
	// it every card title and dock heading renders black on the dark ground.
	return `<!doctype html><html lang="en" data-theme="dark"><meta charset="utf-8"><title>synthetic cell</title>
<link rel="stylesheet" href="/static/shared/tokens.css">
<link rel="stylesheet" href="/static/operator-station/operator.css">
<link rel="stylesheet" href="/static/operator-station/flow-picture.css">
<style>
  html,body { margin:0; background:var(--surface-1,#0f1217); }
  .wrap { width:1280px; }
  .cap { font: 500 13px/1.6 Inter,system-ui,sans-serif; color:var(--text-muted,#8b95a5); padding:14px 24px 0; }
</style>
<body>
<div class="wrap">
  <div class="cap">SYNTHETIC CELL &middot; a staging band, and a route strip hanging under a band card</div>
  <svg id="pic" class="os-flow-picture" viewBox="0 0 1280 560" style="width:1280px;height:560px"></svg>
</div>
<script src="/static/operator-station/composer-model.js"></script>
<script type="module">
import { renderFlowPicture } from '/static/operator-station/operator-flow.js';
// THE SAME CELL operator-flow.test.js asserts over. SLN_07 and SLN_09 are
// staging LANES and not positions, so they are drawn in the band; PLN_01 stages
// at SLN_07, so the strip hangs under that band card.
const cell = {
    geometry: true,
    positions: [
        { core_node_name: 'PLN_01', sequence: 1, kind: 'front', x: 0, y: 0,
          claim: { swap_mode: 'single_robot', payload_code: 'SYN-A-P010',
                   inbound_staging: 'SLN_07', outbound_staging: 'SLN_09',
                   inbound_source: 'SMN_IN', outbound_destination: 'SMN_OUT',
                   key_route: ['LM_A', 'LM_B', 'LM_C'] } },
        { core_node_name: 'PLN_04', sequence: 2, kind: 'front', x: 2, y: 0 },
    ],
    staging: [
        { core_node_name: 'SLN_07', partner_of: 'PLN_01', partner_kind: 'staging', field: 'inbound_staging', x: 0.5, y: -1 },
        { core_node_name: 'SLN_09', partner_of: 'PLN_01', partner_kind: 'staging', field: 'outbound_staging', x: 1.5, y: -1 },
        { core_node_name: 'SLN_OFFERED' },
    ],
};
document.getElementById('pic').innerHTML =
    renderFlowPicture({ cell: cell, station: { name: 'SCREEN A4' } }, {});
document.body.dataset.drawn = '1';
</script>
</body></html>`
}

// clickD5Driver is the harness page for D5's Settings save: it toggles HMI
// setup, which saves through processGate's PATCH (desktop-bodies.js), clicks
// the real Save, and waits for the app bar to re-read the gate. Every step is
// polled within its own budget, not slept on, and a failure names the step it
// stopped at: "no result" and "the click did nothing" are different findings.
func clickD5Driver(processID string) string {
	return `<!doctype html><meta charset="utf-8"><title>click-d5</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0"
        src="/processes?process=` + template.HTMLEscapeString(processID) + `#tab=settings"></iframe>
<script>
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 8000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    const d = await until('the settings tab draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('.pd-settings') ? doc : null;
    });
    if (d.body.dataset.pdError) return fail('load', 'the page threw: ' + d.body.dataset.pdError);

    const toggle = d.querySelector('[data-act="st-toggle"][data-st="flow_composer_enabled"]');
    if (!toggle) return fail('find the gate toggle', 'no [data-st=flow_composer_enabled] on the settings sheet');
    const before = toggle.classList.contains('on');
    out.dataset.before = before ? 'on' : 'off';

    // A THROW IS CHECKED INSIDE EVERY WAIT, not after it. The dead-buttons
    // failure this whole check exists for shows up as the page doing nothing,
    // and "nothing happened within 8s" names the symptom while the reporter
    // already has the cause sitting in an attribute.
    const threw = () => {
        if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError);
        const refusal = d.querySelector('.pd-refusal');
        if (refusal) throw new Error('the server refused: ' + refusal.textContent);
    };

    toggle.click();
    const save = await until('Save settings becomes enabled',
        () => { threw(); const b = d.querySelector('[data-set="save"]'); return b && !b.disabled ? b : null; });

    save.click();

    // THE PAGE RE-READ IT: the app bar's gate sentence is drawn from the
    // process the page holds, and saveSettings reloads that from the server
    // before redrawing. So the sentence flipping is the round trip, not the
    // click.
    await until('the app bar re-reads the gate', () => {
        threw();
        const gate = d.querySelector('.pd-gate');
        if (!gate) return false;
        return (gate.textContent === 'HMI setup on: operators set up styles') !== before;
    });

    out.dataset.after = before ? 'off' : 'on';
    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail('driver', String(e));
  }
})();
</script>`
}

// clickAddProcessDriver drives the Add-process sheet as an engineer does:
// press Add process, type a name and a screen name, pick the position (and
// `source`, when given, in the routing set's Inbound box) through the set pick,
// then press Create. Create is a chain of writes in dependency order (process,
// screen, claimed nodes, routing set), each body from desktop-bodies.js
// against the id the write before it returned. A pick types into the box's
// filter with an input event and clicks the row whose data-value is the name;
// a name not offered is reported by name. The Go side reads the rows back.
func clickAddProcessDriver(name, position, source string) string {
	q := func(v string) string { return template.JSEscapeString(v) }
	return `<!doctype html><meta charset="utf-8"><title>click-add</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0" src="/processes"></iframe>
<script>
const NAME = "` + q(name) + `", POSITION = "` + q(position) + `", SOURCE = "` + q(source) + `";
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 8000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    const d = await until('the process list draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('.pd-list') ? doc : null;
    });
    const threw = () => {
        if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError);
    };
    threw();

    const add = d.querySelector('[data-act="add-process"]');
    if (!add) return fail('find Add process', 'no [data-act=add-process] on the list');
    out.dataset.step = 'sheet';
    add.click();

    const sheet = await until('the Add-process sheet opens',
        () => { threw(); return d.querySelector('.pd-modal [data-f="name"]') ? d.querySelector('.pd-modal') : null; });

    const type = (sel, value) => {
        const el = sheet.querySelector(sel);
        if (!el) throw new Error('no ' + sel + ' on the sheet');
        el.value = value;
        // The page listens for input events, not for an assignment — the same
        // reason a real engineer typing is the only thing that drives it.
        el.dispatchEvent(new d.defaultView.Event('input', { bubbles: true }));
        return el;
    };
    type('[data-f="name"]', NAME);
    type('[data-f="screen"]', NAME + ' Screen');

    // THE POSITIONS AND THE ROUTING SET ARE ONE SET PICK IN FOUR BOXES
    // (shared/set-pick.js, mountSetPick). So each pick is: open the box,
    // filter its list, wait for the row, click it.
    const pick = async (bucket, node) => {
        out.dataset.step = 'pick ' + node;
        const tab = sheet.querySelector('.setpick-box[data-box="' + bucket + '"] .setpick-t');
        if (!tab) throw new Error('the set pick has no ' + bucket + ' box');
        tab.click();
        // The list's filter sits in the pane's head (the picker's top option), so
        // the pane, .setpick-list, is what holds the filter and the rows.
        const box = await until('the ' + bucket + ' list opens', () => { threw(); return sheet.querySelector('.setpick-list .picker-q') ? sheet.querySelector('.setpick-list') : null; });
        type('.setpick-list .picker-q', node);
        const row = await until('the picker offers ' + node, () => {
            threw();
            const hit = [...box.querySelectorAll('.picker-row')].find(r => r.dataset.value === node);
            // A name Core does not have is a fixture problem, and saying so
            // beats eight seconds of silence; so is one the field greys.
            if (hit && hit.classList.contains('is-off')) throw new Error(node + ' is excluded: ' + hit.textContent.trim());
            if (hit) return hit;
            // .picker-none.is-loading is the list still being read, which is
            // a reason to keep polling; .picker-none on its own is Core
            // answering that it has no such name, which is a finding.
            const none = box.querySelector('.picker-none:not(.is-loading)');
            if (none) throw new Error(node + ' is not in Core\u2019s list: ' + none.textContent.trim());
            return null;
        });
        row.click();
        await until(node + ' becomes a chip', () => {
            threw();
            return !!sheet.querySelector('.setpick-box[data-box="' + bucket + '"] [data-drop="' + node + '"]');
        });
    };
    await pick('positions', POSITION);
    // NO SOURCE IS A CASE, not a missing argument: a process created with an
    // empty routing set must come out with the flow-composer gate SHUT, and
    // that is only checkable by making one.
    if (SOURCE) await pick('source', SOURCE);

    out.dataset.step = 'create';
    const ok = sheet.querySelector('[data-layer-ok]');
    if (!ok) return fail('find Create', 'no [data-layer-ok] on the sheet');
    ok.click();

    // THE PAGE LANDS ON THE NEW PROCESS, which is the whole chain having
    // landed: openProcess only runs after the last write returned. A refusal
    // stops in the sheet with its sentence in the status line, and that is the
    // report worth having.
    await until('the page opens the new process', () => {
        const st = sheet.querySelector('[data-layer-status]');
        if (st && st.classList.contains('is-bad')) throw new Error('the sheet refused: ' + st.textContent);
        threw();
        const crumb = d.querySelector('.pd-crumb b');
        return !!crumb && crumb.textContent.indexOf(NAME) === 0;
    }, 15000);

    // WHAT THE PAGE IS SHOWING, not its URL: openProcess swaps the page's
    // contents without navigating, so location never moves and reporting it
    // reported an empty string.
    out.dataset.opened = d.querySelector('.pd-crumb b').textContent;
    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// clickMenuDriver opens the style row's ⋯ menu and the add-a-position chooser
// with real clicks and reports whether each is still open a frame later, and
// whether adding a position added a row. An act that opens #pd-pop has to stop
// its click before the document's closer sees it (POPOVER_ACTS;
// TestProcessesDesktopPopoverActs holds the rule and its story): the style
// menu holds every verb a style has.
func clickMenuDriver(processID, styleID string) string {
	return `<!doctype html><meta charset="utf-8"><title>menus</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0"
        src="/processes?process=` + template.HTMLEscapeString(processID) +
		`#style=` + template.HTMLEscapeString(styleID) + `"></iframe>
<script>
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 10000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
const settle = () => new Promise(r => {
    let done = false;
    const fin = () => { if (!done) { done = true; r(); } };
    requestAnimationFrame(() => requestAnimationFrame(fin));
    setTimeout(fin, 500);
});
(async () => {
  try {
    const d = await until('the flows tab draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('.pd-rail .pd-row') ? doc : null;
    });
    const threw = () => { if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError); };
    threw();

    // ── the style row's menu ──
    out.dataset.step = 'open the style menu';
    const more = d.querySelector('.pd-rail .pd-row .more[data-act="style-menu"]');
    if (!more) return fail('find the style menu button', 'no .more in the rail');
    more.click();
    await settle();
    threw();
    const pop = d.querySelector('#pd-pop');
    out.dataset.menuopen = pop && !pop.hidden ? 'yes' : 'no';
    out.dataset.menuitems = pop ? String(pop.querySelectorAll('button[data-act]').length) : '0';

    // ── the add-a-position chooser ──
    // Close the menu the way an engineer would, then open the other popover.
    d.body.click();
    await settle();
    out.dataset.step = 'open the add-position chooser';
    const foot = d.querySelector('#pd-posadd [data-act="add-position"]');
    out.dataset.freecount = String(d.querySelectorAll('#pd-posadd span').length);
    if (!foot) {
        // Every position is already in the flow — nothing to choose. Say so
        // rather than reporting a failure about a control that is correctly
        // not drawn.
        out.dataset.addopen = 'n/a';
    } else {
        const rowsBefore = d.querySelectorAll('.pd-postbl tbody tr[data-row]').length;
        foot.click();
        await settle();
        threw();
        const pop2 = d.querySelector('#pd-pop');
        const choosing = pop2 && !pop2.hidden && pop2.querySelector('[data-freepos]');
        out.dataset.addopen = choosing ? 'yes' : 'no';
        if (choosing) {
            pop2.querySelector('[data-freepos]').click();
        }
        // Either path (one free position, or a pick from the chooser) must end
        // with a ROW for it: a cell turned on with no mode is drawn nowhere,
        // still listed as free, and turns the bar red naming a position that
        // is not on screen.
        await until('the position becomes a row', () => {
            threw();
            return d.querySelectorAll('.pd-postbl tbody tr[data-row]').length > rowsBefore;
        }, 4000);
        out.dataset.rowsadded = String(
            d.querySelectorAll('.pd-postbl tbody tr[data-row]').length - rowsBefore);
    }

    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// clickEditDriver opens the process sheet from Setup's Change… (setup-edit),
// reports what it opened on, changes the name, and saves. The sheet saves a
// diff against what it opened on, and claimed-nodes is a set-to, so one field
// changed is the case worth driving: the Go side reads the row, the screen's
// positions and the routing set back and wants nothing else moved.
func clickEditDriver(processID, want string) string {
	return `<!doctype html><meta charset="utf-8"><title>edit-process</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0" src="/processes?process=` + template.HTMLEscapeString(processID) + `#tab=setup"></iframe>
<script>
const PID = "` + template.JSEscapeString(processID) + `", WANT = "` + template.JSEscapeString(want) + `";
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 10000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    // SETUP'S Change… IS THE PROCESS SHEET'S DOOR now (the list's Edit link
    // and the sheet's Description went: a process's description is
    // Settings').
    const d = await until('Setup draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('[data-act="setup-edit"]') ? doc : null;
    });
    const threw = () => { if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError); };
    threw();

    out.dataset.step = 'open the sheet';
    d.querySelector('[data-act="setup-edit"]').click();

    const sheet = await until('the sheet opens', () => {
        threw();
        return d.querySelector('.pd-modal [data-f="name"]') ? d.querySelector('.pd-modal') : null;
    });
    // It has to OPEN ON WHAT IS THERE. A sheet that opens on blanks and then
    // saves a diff is a sheet that deletes whatever it failed to read — the
    // exact shape the screen sheet shipped with this morning.
    const chips = key => sheet.querySelectorAll('.setpick-box[data-box="' + key + '"] .setpick-chip').length;
    await until('the set pick fills', () => { threw(); return chips('positions') > 0; });
    out.dataset.name = (sheet.querySelector('[data-f="name"]') || {}).value || '';
    out.dataset.positions = String(chips('positions'));
    out.dataset.sources = String(chips('source'));
    out.dataset.dests = String(chips('destination'));

    // ONE FIELD, THE NAME: the sheet's one free field.
    const name = sheet.querySelector('[data-f="name"]');
    name.value = WANT;
    name.dispatchEvent(new d.defaultView.Event('input', { bubbles: true }));

    out.dataset.step = 'save';
    // THE SHEET IS THE LAYER'S (shared/layer.js openSheet): its OK is
    // [data-layer-ok], its status [data-layer-status], .is-bad on a refusal.
    sheet.querySelector('[data-layer-ok]').click();
    await until('the sheet closes', () => {
        const st = sheet.querySelector('[data-layer-status]');
        if (st && st.classList.contains('is-bad')) throw new Error('refused: ' + st.textContent);
        threw();
        return !d.querySelector('.pd-modal');
    }, 12000);

    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// clickScreenDriver edits an operator screen's note and saves, and reports
// whether the sheet drew a positions picker. A note's save keeps the screen's
// positions: claimed-nodes is a set-to, so an empty list sent with it would
// take every position off (TestProcessSetupPagePins' requests-screen-sheet.txt
// pins the writes). The Go side reads the rows back.
func clickScreenDriver(processID, stationID string) string {
	return `<!doctype html><meta charset="utf-8"><title>screen-note</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0"
        src="/processes?process=` + template.HTMLEscapeString(processID) + `#tab=screens"></iframe>
<script>
const STATION = "` + template.JSEscapeString(stationID) + `";
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 10000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    const d = await until('the screens tab draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('[data-act="screen-edit"]') ? doc : null;
    });
    const threw = () => { if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError); };
    threw();

    // D4 must already be showing the claims — it read them for one process
    // only, so every screen on every other process said "nothing claimed".
    const row = d.querySelector('[data-act="screen-edit"][data-station="' + STATION + '"]');
    if (!row) return fail('find the screen row', 'no Edit for station ' + STATION);
    out.dataset.chipsontab = String(d.querySelectorAll('.pd-tbl .pd-nchip').length);

    out.dataset.step = 'open the screen sheet';
    row.click();
    const sheet = await until('the sheet opens', () => {
        threw();
        return d.querySelector('.pd-modal [data-f="note"]') ? d.querySelector('.pd-modal') : null;
    });
    // The sheet draws no positions picker any more (a screen's positions are
    // its row on Settings), so it cannot open one on nothing; say so if one
    // comes back.
    out.dataset.sheetpicker = sheet.querySelector('#npk-positions') ? 'yes' : 'no';

    // Change ONLY the note, exactly as an engineer fixing a typo would.
    const note = sheet.querySelector('[data-f="note"]');
    note.value = 'edited by the shots driver';
    note.dispatchEvent(new d.defaultView.Event('input', { bubbles: true }));

    out.dataset.step = 'save';
    // THE SHEET IS THE LAYER'S (shared/layer.js openSheet): its OK is
    // [data-layer-ok], its status [data-layer-status], .is-bad on a refusal.
    sheet.querySelector('[data-layer-ok]').click();
    await until('the sheet closes', () => {
        const st = sheet.querySelector('[data-layer-status]');
        if (st && st.classList.contains('is-bad')) throw new Error('refused: ' + st.textContent);
        threw();
        return !d.querySelector('.pd-modal');
    }, 12000);

    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// pulseDriver clicks a style in the rail and counts what the picture does for
// 1.5 s after its first paint: child-list replacements (the flicker, an
// identical drawing written again) and viewBox changes (the re-fit, the
// drawing laid out at a second size). The window is past the 400 ms preview
// debounce (processes-desktop.js previewTimer), where the second layout lands.
// The story is TestComposerShots' Scar.
func pulseDriver(processID, styleID string) string {
	return `<!doctype html><meta charset="utf-8"><title>pulse</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0"
        src="/processes?process=` + template.HTMLEscapeString(processID) + `#tab=flows"></iframe>
<script>
const STYLE = "` + template.JSEscapeString(styleID) + `";
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 10000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    const d = await until('the flows tab draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('#pd-svg > *') ? doc : null;
    });
    if (d.body.dataset.pdError) return fail('load', 'the page threw: ' + d.body.dataset.pdError);

    const row = d.querySelector('.pd-rail [data-style="' + STYLE + '"]');
    if (!row) return fail('find the style row', 'no rail row for style ' + STYLE);

    out.dataset.step = 'click the style';
    row.click();

    // THE FIRST PAINT. Two frames: one for the click's synchronous work to
    // finish, one for the browser to have laid out and painted it. What the
    // engineer sees first is what the viewBox says here.
    //
    // WITH A FLOOR UNDER IT. A --dump-dom run can go idle before a second
    // frame is ever served, and a wait with no timeout leaves the driver
    // neither finished nor failed — which reports an empty result and says
    // nothing at all about the page. 500 ms is well past a frame.
    await new Promise(r => {
        let done = false;
        const fin = () => { if (!done) { done = true; r(); } };
        requestAnimationFrame(() => requestAnimationFrame(fin));
        setTimeout(fin, 500);
    });
    if (d.body.dataset.pdError) return fail('first paint', 'the page threw: ' + d.body.dataset.pdError);
    const svg = d.querySelector('#pd-svg');
    if (!svg) return fail('first paint', 'the picture is gone after the click');
    const first = svg.getAttribute('viewBox');
    out.dataset.first = first || '';
    // WHAT GROWS is the question, not just that something did: .pd-pic gives
    // way to whatever else in the main column needs room, so the culprit is
    // whichever of these is a different height 1.5s later.
    const hOf = sel => { const e = d.querySelector(sel); return e ? Math.round(e.getBoundingClientRect().height) : -1; };
    const sizes = () => ['#pd-bar', '#pd-posbox', '.pd-pic', '.pd-head'].map(hOf).join('/');
    out.dataset.sizesfirst = sizes();

    // Count what happens from here on: child-list swaps and viewBox writes.
    let swaps = 0, boxes = 0, last = first;
    const obs = new d.defaultView.MutationObserver(records => {
        for (const rec of records) {
            if (rec.type === 'childList' && rec.addedNodes.length) swaps++;
            if (rec.type === 'attributes' && rec.attributeName === 'viewBox') {
                const now = svg.getAttribute('viewBox');
                if (now !== last) { boxes++; last = now; }
            }
        }
    });
    obs.observe(svg, { childList: true, attributes: true, attributeFilter: ['viewBox'] });

    // Well past the 400 ms preview debounce, which is where the second layout
    // used to land.
    await new Promise(r => setTimeout(r, 1500));
    obs.disconnect();

    out.dataset.sizeslast = sizes();
    out.dataset.swaps = String(swaps);
    out.dataset.boxes = String(boxes);
    out.dataset.last = svg.getAttribute('viewBox') || '';
    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// scrollDriver reports whether a tab's body can be scrolled to its end: the
// page cannot grow (body.pd-body is 100vh, overflow hidden), so each tab
// scrolls inside it. It measures the property, not a number: the scroller's
// content is taller than its box, and setting scrollTop to the end moves it.
// Scar: edge-www-desktop-tab-scroll
func scrollDriver(path string) string {
	return `<!doctype html><meta charset="utf-8"><title>scroll</title>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0" src="` + template.HTMLEscapeString(path) + `"></iframe>
<script>
const out = document.body;
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 10000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  try {
    const d = await until('the tab draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector('.pd-sheet, .pd-list, #pd-postbl') ? doc : null;
    });
    if (d.body.dataset.pdError) return fail('load', 'the page threw: ' + d.body.dataset.pdError);
    // Flows is the one tab whose BODY is not the scroller: .pd-page holds a
    // rail and a main column that each scroll inside themselves, which is
    // the app shape the tab was built to. Measuring .pd-page would report
    // "does not scroll" about a thing that is not supposed to.
    //
    // RE-QUERIED AFTER THE WAIT, NOT BEFORE IT. Settings renders twice — the
    // tab draws, then loadRouting returns and drawSettings replaces the whole
    // sheet — so a reference taken first is a DETACHED node by the time it is
    // measured, and a detached node reports 0 in a 0 box. Which is exactly
    // what this reported for D5: a clean pass over a measurement of nothing.
    // Same trap the preset driver hit on the strip.
    const find = () => d.querySelector('.pd-sheet') || d.querySelector('.pd-list') ||
        d.querySelector('#pd-postbl');
    // Let the map and the fonts land before measuring; a height read mid-load
    // is a height nobody sees.
    await new Promise(r => setTimeout(r, 1500));
    const box = find();
    if (!box || !box.isConnected) return fail('measure', 'the scroller is not in the document');
    if (!box.clientHeight) return fail('measure', 'the scroller measured 0 tall — nothing was measured');
    const sh = box.scrollHeight, ch = box.clientHeight;
    out.dataset.scrollh = String(sh);
    out.dataset.clienth = String(ch);
    out.dataset.overflows = sh > ch + 1 ? 'yes' : 'no';
    box.scrollTop = sh;
    await new Promise(r => setTimeout(r, 120));
    out.dataset.scrolledto = String(Math.round(box.scrollTop));
    // The shell must not have grown instead: the whole point of the app shape
    // is that the body is the viewport and the tab scrolls inside it.
    out.dataset.bodyscrollh = String(d.body.scrollHeight);
    out.dataset.bodyclienth = String(d.documentElement.clientHeight);
    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    fail(out.dataset.step || 'driver', String(e));
  }
})();
</script>`
}

// clickApplyDriver answers the pickers the apply modal raises on the ticked
// row by clicking, as a person does: the `which part?` chip, then a part not
// yet tried, one at a time and polled between, since a pick re-previews over
// the network and the next chip is drawn from what came back. The product
// carries no hash door for this state: a door the harness alone walks through
// is a second implementation of an engineer's clicks shipped to the plant.
// The iframe is the viewport (no body margin), so the PNG is the page itself.
func clickApplyDriver(processID string, presetID, styleID int64) string {
	src := fmt.Sprintf("/processes?process=%s#tab=presets;apply=%d;tick=%d",
		template.HTMLEscapeString(processID), presetID, styleID)
	return `<!doctype html><meta charset="utf-8"><title>click-apply</title>
<style>html,body{margin:0;padding:0;overflow:hidden}</style>
<body data-step="starting" data-result="">
<iframe id="f" style="width:1440px;height:900px;border:0;display:block" src="` + src + `"></iframe>
<script>
const out = document.body;
// THE TICKED ROW'S OWN PICKERS. The modal lists every style on the press and
// draws a picker on any row the shape leaves a position empty on, ticked or
// not — so "the first picker in the modal" is usually a row nobody asked
// about, whose offer is the style's parts rather than the ones this apply
// just unplaced (tickApplyRow captures those, and only for the row it ticks).
// Answering those churned for twelve rounds and never made the ticked row
// saveable.
const STYLE = ` + fmt.Sprint(styleID) + `;
const pickSel = '[data-act="papply-pick"][data-style="' + STYLE + '"]';
const partSel = '[data-act="papply-part"][data-style="' + STYLE + '"]';
const fail = (step, why) => { out.dataset.step = step; out.dataset.result = 'FAILED: ' + why; };
const until = (step, fn, ms = 8000) => new Promise((resolve, reject) => {
    const t0 = Date.now();
    (function poll() {
        let v = null;
        try { v = fn(); } catch (e) { return reject(step + ': threw ' + e.message); }
        if (v) return resolve(v);
        if (Date.now() - t0 > ms) return reject(step + ': never happened within ' + ms + 'ms');
        setTimeout(poll, 50);
    })();
});
(async () => {
  let d = null;
  try {
    d = await until('the apply modal draws', () => {
        const doc = document.getElementById('f').contentDocument;
        return doc && doc.querySelector(pickSel) ? doc : null;
    });
    const threw = () => {
        if (d.body.dataset.pdError) throw new Error('the page threw: ' + d.body.dataset.pdError);
        const refusal = d.querySelector('.pd-refusal');
        if (refusal) throw new Error('the server refused: ' + refusal.textContent);
    };
    const label = () => {
        const b = d.querySelector('[data-act="sheet-ok"]');
        return b ? b.textContent.trim() : '';
    };
    // ANSWER EACH QUESTION WITH A PART NOT ALREADY USED.
    //
    // ONE POSITION PER PART: the reducer's setPart MOVES a part rather than
    // copying it, so answering a second picker with a part already placed
    // empties the position it came from and raises a fresh question in its
    // place. A person does not offer the same part twice; nor does this. The
    // offer list leads with the parts the shape just unplaced (F1's ordering),
    // so "the first one not used yet" is the answer the modal is fishing for.
    const used = new Set();
    const pickersAtStart = d.querySelectorAll(pickSel).length;
    let answered = 0;
    for (let round = 0; round < 12; round++) {
        threw();
        const chip = d.querySelector(pickSel);
        if (!chip) break;
        chip.click();
        const opts = await until('the picker opens', () => {
            threw();
            const o = d.querySelectorAll(partSel);
            return o.length ? o : null;
        });
        // TRY AN OPTION, AND CHECK IT HELPED.
        //
        // The offer includes parts this row ALREADY has somewhere, and setPart
        // MOVES rather than copies — so answering with one of those empties the
        // position it came from and the question count does not fall. The door
        // this replaced filtered the offer by the model's placed set, which the
        // DOM does not publish. What the DOM does publish is the result: if the
        // number of questions on this row did not drop, that option moved a part
        // instead of placing one, so it is burned and the next is tried.
        const before = d.querySelectorAll(pickSel).length;
        let part = null;
        for (const o of opts) {
            if (!used.has(o.dataset.part)) { part = o; break; }
        }
        if (!part) return fail('answer the pickers',
            'every part this picker offers has been tried: ' +
            Array.from(opts).map(o => o.dataset.part).join(', '));
        used.add(part.dataset.part);
        part.click();
        answered++;
        await until('the row redraws after a pick',
            () => { threw(); return !d.querySelector(partSel); });
        if (d.querySelectorAll(pickSel).length >= before) {
            // It moved a part rather than placing one. The used set already
            // holds it, so the next round takes the next option.
            continue;
        }
    }
    if (!answered) return fail('answer the pickers', 'the modal raised no picker to answer');

    // WHAT THE ANSWERED MODAL SAYS, copied out of the real page for --dump-dom
    // to read. Chrome serialises the top document only, so an assertion about
    // the iframe's markup has to come through the driver — the same shape
    // click-d5 uses for the gate pill.
    out.dataset.answered = String(answered);
    out.dataset.saveLabel = label();
    out.dataset.pickersBefore = String(pickersAtStart);
    out.dataset.pickersLeft = String(d.querySelectorAll(pickSel).length);
    out.dataset.orders = /orders after the change/.test(d.body.innerHTML) ? 'yes' : 'no';
    out.dataset.unplaced = /will need a position/.test(d.body.innerHTML) ? 'yes' : 'no';
    out.dataset.step = 'done';
    out.dataset.result = 'OK';
  } catch (e) {
    // WHAT IT SAW, not just that it gave up. A timeout with no state is three
    // runs of this harness to learn which half was wrong.
    try {
        if (d) {
            const b = d.querySelector('[data-act="sheet-ok"]');
            out.dataset.sawLabel = b ? b.textContent.trim() : '(no save button)';
            out.dataset.sawPickers = String(d.querySelectorAll('[data-act="papply-pick"]').length);
            out.dataset.sawWarn = ((d.querySelector('.pd-warn') || {}).textContent || '').slice(0, 200);
            out.dataset.sawRow = (d.querySelector('.pd-alist') || {}).textContent
                ? (d.querySelector('.pd-alist').textContent || '').replace(/\s+/g, ' ').slice(0, 300) : '';
        }
    } catch (_) { /* the iframe is gone; the message below is what there is */ }
    fail('driver', String(e));
  }
})();
</script>`
}

// lmNamesNear returns the names of the fixture's LM points within `within` m
// of the named position, sorted: real waypoint names from the cell's own
// region for the key-route shots. The strip draws the names in order, not at
// their coordinates, so which LMs they are does not change the drawing.
func lmNamesNear(t *testing.T, points []protocol.ScenePointInfo, at string, within float64) []string {
	t.Helper()
	var ax, ay float64
	var found bool
	for _, p := range points {
		if p.InstanceName == at && p.PosX != nil && p.PosY != nil {
			ax, ay, found = *p.PosX, *p.PosY, true
		}
	}
	if !found {
		t.Fatalf("the fixture does not place %s, so the key-route shot has nothing to measure from", at)
	}
	var out []string
	for _, p := range points {
		if !strings.HasPrefix(p.InstanceName, "LM") || p.PosX == nil || p.PosY == nil {
			continue
		}
		if math.Hypot(*p.PosX-ax, *p.PosY-ay) <= within {
			out = append(out, p.InstanceName)
		}
	}
	sort.Strings(out)
	return out
}
