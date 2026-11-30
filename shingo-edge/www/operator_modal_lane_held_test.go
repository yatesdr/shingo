package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorModalLaneHeldJS runs the Node unit tests for isStationReleasable
// (static/operator-station/operator-modal.js), which decides whether a staged
// order is offered a RELEASE button. Core writes `staged` for an order parked
// at a lane's gate point too, a wait whose precondition (the lane being safe)
// no station can observe or bring about, and Core refuses that release. It
// pins the CONTROL/STATUS split: the order still renders with its status and
// reason, and only the button goes. Skipped without `node`.
func TestOperatorModalLaneHeldJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-modal-lane-held.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-modal isStationReleasable JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-modal isStationReleasable: %s", out)
}
