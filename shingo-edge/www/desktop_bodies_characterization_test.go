package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestDesktopBodiesCharacterization freezes every builder in
// desktop-bodies.js, over inputs copied from each caller's argument shapes, so
// a rework of the Processes page's sheets cannot move a body without a red
// test. If a body must change, that is a decision to write down, not a silent
// edit.
func TestDesktopBodiesCharacterization(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping the desktop-bodies characterisation")
	}
	script := filepath.Join("testdata", "static", "js", "pages", "desktop-bodies.characterization.test.js")
	out, err := exec.Command(nodePath, script).CombinedOutput()
	if err != nil {
		t.Fatalf("desktop-bodies characterisation failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("desktop bodies: %s", out)
}
