package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorBootWatchdogJS runs the Node unit tests for the boot watchdog,
// the inline script in templates/operator-display.html (read from the
// shipping template) that reloads a board whose ES module graph failed to
// link: a healthy board does not arm, an unchanged build id does not reload (a
// spin loop), and a changed one reloads exactly once. Skipped without `node`;
// the repolint's js-parse rule does not skip that way.
//
// Scar: at Hopkinsville a stray `}` in operator-release.js left the module
// graph unlinked and every board on "Loading..." behind a healthy server.
// createSSE's reload on a new build id lives inside that graph, so the break
// disabled its own recovery and the boards were refreshed by hand.
func TestOperatorBootWatchdogJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-boot-watchdog.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator boot watchdog JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator boot watchdog: %s", out)
}
