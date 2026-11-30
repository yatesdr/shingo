package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorModalPairWaitJS runs the Node unit tests for pairWaitingLabel
// (static/operator-station/operator-modal.js), the label on the disabled pair
// "waiting" button, and for which arm of cellCardAction a pair takes to reach
// it. The arm keys on two linked live legs and releases_as_pair (the server's
// "is this pair released together"), not swap_mode, so a press-index pair gets
// it too. The label carries the position, the leg to watch and every distinct
// cause across the pair: a pair parked for two reasons that showed one leg's
// cause could drop the actionable one. Skipped without `node`.
func TestOperatorModalPairWaitJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-modal-pair-wait.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-modal pairWaitingLabel JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-modal pairWaitingLabel: %s", out)
}
