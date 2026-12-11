package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestInventoryLedgerPanelsJS runs the Node-based render tests for the count
// ledger lists on /inventory/count-history (the dropped holds, the
// declared-full stamps, the bins below zero) and for the keeper's levels on
// the Nodes page and the lineside buckets on the Bins page
// (testdata/static/pages/count-history.ledger.test.js). Skipped if `node` is
// not on PATH, as the other JS test wrappers are.
//
// This file's name must not end in _js_test.go: Go reads a trailing _js as a
// GOOS=js build constraint and leaves the file out of every normal build.
func TestInventoryLedgerPanelsJS(t *testing.T) {
	runPageNodeTest(t, "count-history.ledger.test.js", "count history ledger lists")
}

// TestInventoryLoopJS runs the Node-based render tests for /inventory's one
// table (testdata/static/pages/inventory.loop.test.js): the doubt line, the chips, the
// fold, the meter and the units.
func TestInventoryLoopJS(t *testing.T) {
	runPageNodeTest(t, "inventory.loop.test.js", "inventory table")
}

// runPageNodeTest runs one testdata/static/pages Node test file.
func runPageNodeTest(t *testing.T, file, what string) {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	out, err := exec.Command(nodePath, filepath.Join("testdata", "static", "pages", file)).CombinedOutput()
	if err != nil {
		t.Fatalf("%s tests failed:\n%s\nerror: %v", what, out, err)
	}
	t.Logf("%s: %s", what, out)
}
