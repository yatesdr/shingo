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
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	preload := ranToEndPreload(t)
	for _, script := range []string{
		"testdata/static/js/changeover-start.test.js",
		"testdata/static/js/pages/apply-loop.test.js",
		"testdata/static/js/pages/ask-pending.test.js",
		"testdata/static/js/pages/changeover.advisory.test.js",
		"testdata/static/js/pages/changeover.refresh.test.js",
		"testdata/static/js/pages/config-backups.test.js",
		"testdata/static/js/pages/config.doors.test.js",
		"testdata/static/js/pages/containment.feedspin.test.js",
		"testdata/static/js/pages/desktop-bodies.characterization.test.js",
		"testdata/static/js/pages/leg-pickers.characterization.test.js",
		"testdata/static/js/pages/orders.release-confirm.test.js",
		"testdata/static/js/pages/processes-desktop.popover-acts.test.js",
		"testdata/static/operator-station/composer-boot.test.js",
		"testdata/static/operator-station/kanban_pins_push_as.test.js",
		"testdata/static/operator-station/operator-board-model.test.js",
		"testdata/static/operator-station/operator-board-settings.test.js",
		"testdata/static/operator-station/operator-boot-watchdog.test.js",
		"testdata/static/operator-station/operator-changeover-load-card.test.js",
		"testdata/static/operator-station/operator-flow.geometry.test.js",
		"testdata/static/operator-station/operator-flow.surface.test.js",
		"testdata/static/operator-station/operator-loader-station.test.js",
		"testdata/static/operator-station/operator-modal-clear-running.test.js",
		"testdata/static/operator-station/operator-modal-departed.test.js",
		"testdata/static/operator-station/operator-modal-destination.test.js",
		"testdata/static/operator-station/operator-modal-home-transit.test.js",
		"testdata/static/operator-station/operator-modal-lane-held.test.js",
		"testdata/static/operator-station/operator-modal-loader-clear.test.js",
		"testdata/static/operator-station/operator-modal-pair-wait.test.js",
		"testdata/static/operator-station/operator-modal-send-back.test.js",
		"testdata/static/operator-station/operator-modal-swap-pair.test.js",
		"testdata/static/operator-station/operator-modal-waiting.test.js",
		"testdata/static/operator-station/operator-pulled-directly.test.js",
		"testdata/static/operator-station/operator-push.test.js",
		"testdata/static/operator-station/operator-queue-cause.test.js",
		"testdata/static/operator-station/operator-refresh.test.js",
		"testdata/static/operator-station/operator-release-offer.test.js",
		"testdata/static/operator-station/operator-release-purpose.test.js",
		"testdata/static/operator-station/operator-release-single-outcome.test.js",
		"testdata/static/operator-station/order-status-label.test.js",
		"testdata/static/operator-station/operator-render-clear-panels.test.js",
		"testdata/static/operator-station/operator-render-drain.test.js",
		"testdata/static/operator-station/operator-render-state-words.test.js",
		"testdata/static/operator-station/operator-robot-panel.test.js",
		"testdata/static/operator-station/operator-safe-taps.test.js",
		"testdata/static/operator-station/operator-tile.test.js",
		"testdata/static/operator-station/operator-window-state.test.js",
	} {
		t.Run(path.Base(script), func(t *testing.T) {
			t.Parallel()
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
