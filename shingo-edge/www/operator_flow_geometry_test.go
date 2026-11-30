package www

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestOperatorFlowGeometryPins runs the disjointness pins
// (operator-flow.geometry.test.js): the module picture's synthetic cells and
// the relation picture's (two plants' press shapes, a drifting weld line, a
// north-south line, a diagonal, rows of six and seven) drawn at every width
// the surfaces reach (640 to 1600 in steps of 40, plus the station's
// 1280x560): every drawn card inside the picture, no two overlapping, every
// text, chevron and tag fitting its card. The relation layout's (c, r)
// tables, the scope gate, the fading, the chevrons and the fallback line are
// checked there too. No database: the cells are built in the script on
// invented coordinates, so the pin can ask for shapes no seeded plant carries.
func TestOperatorFlowGeometryPins(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping geometry pins")
	}
	script := filepath.Join("testdata", "static", "operator-station", "operator-flow.geometry.test.js")
	out, err := exec.Command(nodePath, script).CombinedOutput()
	if err != nil {
		t.Fatalf("geometry pins failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("geometry: %s", out)
}
