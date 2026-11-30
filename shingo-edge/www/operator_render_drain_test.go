package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorRenderDrainJS runs the Node unit test for the unloader-window
// decisions: isUnloaderWindow (operator-board-model.js: which loader tiles are
// windows of a shared unloader, drawn as slots with the slot-only tap and the
// loader-board palette) and unloaderWindowColour (operator-render.js: the
// idle/awaiting/ready mapping). Skipped if `node` is not on PATH.
func TestOperatorRenderDrainJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-render-drain.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-render drain JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-render drain: %s", out)
}
