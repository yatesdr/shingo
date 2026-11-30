package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorRobotPanelJS runs the Node pins of the robot panel on a cell
// operator screen (operator-robot-panel.test.js): when it shows and goes, what
// it draws on the shared scene modules, each robot's destination accented,
// driving read from the positions after a Core-side release, its crop with
// one robot, a swap and eight, position lost, the tap that never reaches the
// control under it, the TAP TO HIDE hint and a tap on it, the toggle
// remembered per screen, {available: false}, and that hidden is zero work.
// The panel counts a missing first position against the interval_ms of the
// stream's {available} frame (protocol.RobotPollInterval;
// TestRobotStream_AvailableOnConnectAndOnEveryChange). Skipped without `node`.
func TestOperatorRobotPanelJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-robot-panel.test.js")
	out, err := exec.Command(nodePath, scriptPath).CombinedOutput()
	if err != nil {
		t.Fatalf("operator robot panel JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("%s", out)
}
