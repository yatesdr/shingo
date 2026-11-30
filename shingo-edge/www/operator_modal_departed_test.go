package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorModalDepartedJS runs the Node unit tests for cellCardAction
// (static/operator-station/operator-modal.js), which decides the one button a
// swap cell's card offers. It pins the CONTROL/STATUS split the lane-held test
// pins for RELEASE: a departed leg is still listed, labelled TO MARKET, and
// drives none of the card's four decisions. Skipped without `node`.
//
// Scar: in a Springfield press trial one robot cleared the press and drove the
// full tote to the supermarket while the other set the fresh carrier on. The
// cell was filled and the next swap would have been accepted, but the card
// counted the departed leg as in flight and showed a disabled ROBOT IN TRANSIT
// for the length of a supermarket round trip.
func TestOperatorModalDepartedJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	scriptPath := filepath.Join("testdata", "static", "operator-station", "operator-modal-departed.test.js")
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("operator-modal cellCardAction JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-modal cellCardAction: %s", out)
}
