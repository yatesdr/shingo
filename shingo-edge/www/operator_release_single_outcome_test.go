package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorReleaseSingleOutcome runs the Node harness for
// singleOutcomeReleaseBody, which decides whether tapping RELEASE opens the
// disposition prompt. It pins which shapes skip the prompt (a produce node,
// whose disposition the engine discards; a consume node at zero UoP with no
// payload chips, whose prompt has one actionable button) and which keep it:
// remaining_uop > 0 is the operator choosing between a partial return and an
// under-count declaration, and collapsing it would fabricate a
// missing-inventory record.
//
// Scar: both plants reported tapping RELEASE twice for one action: the prompt
// answered it with RELEASE FULL / RELEASE EMPTY.
func TestOperatorReleaseSingleOutcome(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping release single-outcome test")
	}
	script := filepath.Join("testdata", "static", "operator-station", "operator-release-single-outcome.test.js")
	out, err := exec.Command(nodePath, script).CombinedOutput()
	if err != nil {
		t.Fatalf("release single-outcome test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("release single-outcome: %s", out)
}
