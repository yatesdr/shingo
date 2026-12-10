package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestGlobalParamsTabJS runs robot-globalparams-tab.test.js: the tab's
// client-side comparison rules (equal, cellState, rowShows) driven against
// the same vectors the Go suite pins — the plantclock convention, extended
// to a module component through the helper-pins realm's ES-module loader.
//
// The comparison is client-side BY DESIGN (the master dropdown must not
// refetch), so its rules live where only the JS guards can see them; a
// silent edit there used to change the tab's semantics with no failing
// test on either side (verification round 1, convergent slate-wolverine F1
// / amber-kestrel F8 / indigo-kestrel #4). Skipped without node, like the
// other JS wrappers; scripts/gate.sh refuses to run without node.
func TestGlobalParamsTabJS(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	script := filepath.Join("testdata", "static", "components", "robot-globalparams-tab.test.js")
	out, err := exec.Command(nodePath, script).CombinedOutput()
	if err != nil {
		t.Fatalf("globalparams tab JS tests failed:\n%s\nerror: %v", out, err)
	}
}
