package www

import (
	"os/exec"
	"path"
	"path/filepath"
	"testing"
)

// TestJSUnits runs each Node test script below as a subtest named for its file
// (`-run 'TestJSUnits/<file>'`); a script passes by exiting 0 having run to
// its end: ran-to-end.js, preloaded, fails one that drains with an await
// still waiting (ranToEndPreload). Skipped when
// `node` is not on PATH. A script that needs more than `node <script>` gets
// its own test. This file's name must not end in _js_test.go: Go reads that
// as GOOS=js and never builds it (scripts/check-go-file-build-constraints.sh).
func TestJSUnits(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	preload := ranToEndPreload(t)
	for _, script := range []string{
		"testdata/static/app.entersubmits.test.js",
		"testdata/static/components/drills.layer.test.js",
		"testdata/static/pages/bins-lineside.buckets.test.js",
		"testdata/static/pages/bins.keystrip.test.js",
		"testdata/static/pages/bins.rdskeys.test.js",
		"testdata/static/pages/bins.row.test.js",
		"testdata/static/pages/dashboard-landing.maxwait.test.js",
		"testdata/static/pages/dashboard-map.curve.test.js",
		"testdata/static/pages/dashboard-map.render.test.js",
		"testdata/static/pages/dashboard-map.stall.test.js",
		"testdata/static/pages/fleet-notices.test.js",
		"testdata/static/pages/live-schedule.test.js",
		"testdata/static/pages/loaders.flow.test.js",
		"testdata/static/pages/localization-board.test.js",
		"testdata/static/pages/mission-detail.stages.test.js",
		"testdata/static/pages/news-waits.test.js",
		"testdata/static/pages/nodes-detail.popup-save.test.js",
		"testdata/static/pages/nodes-group.popup.test.js",
		"testdata/static/pages/nodes-kanban.keeper.test.js",
		"testdata/static/pages/nodes.escape-layer.test.js",
		"testdata/static/pages/orders.hard-release.test.js",
		"testdata/static/pages/overview.maxwait.test.js",
		"testdata/static/pages/payloads.edit-save.test.js",
		"testdata/static/pages/sourcing.reload.test.js",
	} {
		t.Run(path.Base(script), func(t *testing.T) {
			out, err := exec.Command(nodePath, "--require", preload, filepath.FromSlash(script)).CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed:\n%s\nerror: %v", script, out, err)
			}
			t.Logf("%s: %s", script, out)
		})
	}
}

// ranToEndPreload is the absolute path of shared/testdata/js/ran-to-end.js,
// which tells a JS unit file that ran to its end from one that drained.
func ranToEndPreload(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "shared", "testdata", "js", "ran-to-end.js"))
	if err != nil {
		t.Fatalf("ran-to-end.js: %v", err)
	}
	return p
}
