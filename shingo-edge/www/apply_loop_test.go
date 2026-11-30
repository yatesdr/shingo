package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPresetApplyLoop runs runPresetApply's two decisions under node: the order
// it saves the ticked styles in, and what a response means for a row. They sit
// in desktop-bodies.js so a test drives them without a DOM and the page calls
// the tested thing.
//
// Scar: the running style was saved in rail order, which moved the
// fingerprint's from-side under every later row and 409-cascaded through them,
// and a 409 re-previewed and then stopped, leaving the row unwritten.
func TestPresetApplyLoop(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping the apply-loop test")
	}
	script := filepath.Join("testdata", "static", "js", "pages", "apply-loop.test.js")
	out, err := exec.Command(nodePath, script).CombinedOutput()
	if err != nil {
		t.Fatalf("apply loop test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("apply loop: %s", out)
}
