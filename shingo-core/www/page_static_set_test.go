package www

import (
	"html/template"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/assets/assetcheck"
)

// page_static_set_test.go checks every page's static set, loaded as a browser
// loads it, from every page template: every module a page can reach (static
// imports and import()) is in its import map, so a browser with maps fetches
// each by its hashed URL; a browser without (Chromium before 89) loads the
// same modules by plain URL, revalidated by ETag; neither loads one module
// under two URLs; no *.test.js is reached; and the cold boot stays inside the
// page's budget. assetcheck.Skeleton renders the page as router.go builds it
// with no data and every branch taken, so no database is needed.

// corePageBudgets is a ceiling per page, not a golden: the boot measured when
// the row was set (requests, then body bytes as sent, gzip where held) with two
// requests and about a tenth in bytes of room, so a JS change elsewhere does
// not fail here and a page that gains a module or a library does. Raise a row
// in the commit that grows the page, and say why there.
var corePageBudgets = map[string]struct {
	requests int
	bytes    int64
}{
	// each row's trailing comment is its boot as measured (requests, bytes); the
	// skeleton counts sim-speed-strip.js, which only a sim build loads
	"bins.html":                  {28, 125 << 10}, // 26, 115627: bins-live.js, the feed that keeps the rows current, and the shared picker and its adapters
	"config.html":                {20, 83 << 10},  // 18, 76960
	"count-history.html":         {20, 83 << 10},  // 18, 76713
	"cycle-time.html":            {18, 72 << 10},  // 16, 66151
	"dashboard-display.html":     {11, 27 << 10},  // 9, 24489
	"dashboard-frame.html":       {18, 72 << 10},  // 16, 66151
	"dashboard-map.html":         {18, 87 << 10},  // 16, 79801: the scene machinery in four shared modules, scene-rows.js, scene-view.css and robot-motion.js
	"dashboard-node-report.html": {10, 42 << 10},  // 8, 38352
	"dashboard.html":             {19, 81 << 10},  // 17, 75297
	"demand-episode.html":        {18, 72 << 10},  // 16, 66151
	"demand-episodes.html":       {18, 72 << 10},  // 16, 66151
	"diagnostics.html":           {19, 78 << 10},  // 17, 71688
	"edges.html":                 {19, 73 << 10},  // 17, 67746
	"heartbeat.html":             {13, 59 << 10},  // 11, 54874
	"inventory.html":             {20, 83 << 10},  // 18, 77081
	"kiosk-maintenance.html":     {12, 57 << 10},  // 12, 57511: the Maintenance tab as a wall page
	"login.html":                 {18, 72 << 10},  // 16, 66151
	"material-flags.html":        {18, 72 << 10},  // 16, 66151
	"mission-detail.html":        {21, 84 << 10},  // 19, 77762
	"missions.html":              {24, 174 << 10}, // 22, 161320
	"nodes.html":                 {26, 151 << 10}, // 24, 140189: the shared picker and its adapters
	"orders.html":                {25, 110 << 10}, // 23, 101651: the shared picker and its adapters
	"orphans.html":               {18, 72 << 10},  // 16, 66151
	"overview.html":              {32, 186 << 10}, // 30, 172290
	"payloads.html":              {19, 83 << 10},  // 17, 76726
	"rds_explorer.html":          {19, 85 << 10},  // 17, 78632
	"robots.html":                {28, 127 << 10}, // 28, 129091: the Global Parameters tab (components/robot-globalparams-tab.js, one module with the tab's comparison rules; the fix loops' guards grew it past 126 KiB); 28, 128739 after fix loop 1; 26, 115848 at sm/u6-consumers: the localization board on the robot map's lanes (scene-net.js, components/scene-rows.js; +2 requests, +7028 B gz); 24, 108820
	"running-dashboard.html":     {7, 35 << 10},   // 6, 31965: the wall page's frame and its module, no page script of its own
	"sourcing.html":              {19, 78 << 10},  // 17, 72428
	"test-orders.html":           {22, 91 << 10},  // 20, 84246: the shared picker and its adapters
	"wiki.html":                  {18, 72 << 10},  // 16, 68440 - one content partial, no page script of its own
}

func TestPages_StaticSetLoadsInEveryBrowser(t *testing.T) {
	h := staticAssets()
	base := template.Must(template.New("").Funcs(templateFuncs(nil)).
		ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
	files, err := fs.Glob(templateFS, "templates/*.html")
	testutil.MustNoErr(t, err, "")
	pages := map[string]bool{}
	for _, f := range files {
		name := path.Base(f)
		if name == "layout.html" {
			continue
		}
		pages[name] = true
		set := template.Must(template.Must(base.Clone()).ParseFS(templateFS, f))
		// A page that writes its own document renders by its own name
		// (renderBare); every other one through the layout.
		entry := "layout"
		if strings.Contains(set.Lookup(name).Tree.Root.String(), "<html") {
			entry = name
		}
		html, err := assetcheck.Skeleton(set, entry, h)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		with := assetcheck.Load(h, html, assetcheck.WithImportMap)
		without := assetcheck.Load(h, html, assetcheck.NoImportMap)
		for _, r := range []struct {
			mode assetcheck.Mode
			res  assetcheck.Result
		}{{assetcheck.WithImportMap, with}, {assetcheck.NoImportMap, without}} {
			for _, p := range r.res.Problems {
				t.Errorf("%s (%s): %s", name, r.mode, p)
			}
		}
		if len(with.Modules()) == 0 {
			t.Errorf("%s loads no module: every Core page loads app.js or its own, so the tag reader has drifted", name)
		}
		if !slices.Equal(with.Modules(), without.Modules()) {
			t.Errorf("%s: the module set differs by browser:\n  with a map %v\n  without    %v",
				name, with.Modules(), without.Modules())
		}
		n, b := with.Boot()
		t.Logf("%s: cold boot %d requests, %d bytes; %d modules reachable", name, n, b, len(with.Modules()))
		switch budget, ok := corePageBudgets[name]; {
		case !ok:
			t.Errorf("%s has no budget: its cold boot is %d requests, %d bytes; add a row", name, n, b)
		case n > budget.requests || b > budget.bytes:
			t.Errorf("%s: cold boot %d requests, %d bytes, over its budget of %d, %d",
				name, n, b, budget.requests, budget.bytes)
		}
	}
	for name := range corePageBudgets {
		if !pages[name] {
			t.Errorf("a budget for %s, which is not a page template: delete the row", name)
		}
	}
}
