package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorModalSwapPairJS runs the Node unit tests for swapPair
// (static/operator-station/operator-modal.js): which two orders at a node the
// two-robot waiting arm treats as the coordinated pair, not the node's whole
// active-order list, so a leftover order neither names the blocker nor counts
// toward the >=2 guard. Skipped without `node`.
//
// Scar: a finished order lingered in a Springfield node's active list (a
// delivered order is not terminal), and the cell spent 13 minutes with no
// RELEASE button and a label naming the style being changed away from.
func TestOperatorModalSwapPairJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-modal-swap-pair.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-modal swapPair JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-modal swapPair: %s", out)
}
