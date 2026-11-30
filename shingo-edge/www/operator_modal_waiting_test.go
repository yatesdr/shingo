package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorModalWaitingJS runs the Node unit tests for waitingLabel
// (static/operator-station/operator-modal.js), the label on the disabled
// two-robot "waiting" button: the one thing a two-robot swap operator sees
// while they cannot act. It pins that the reason reaches the operator.
// Skipped without `node`.
//
// Scar: a Springfield cell showed a bare "WAITING FOR OTHER ROBOT" for 32
// minutes while the supply leg faulted three times, and the abandon sweep then
// cancelled both legs.
func TestOperatorModalWaitingJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-modal-waiting.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-modal waitingLabel JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-modal waitingLabel: %s", out)
}
