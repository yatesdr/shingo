package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestComposerModalJS runs the Node unit test for the station's pick-a-part
// modal in static/operator-station/composer-render.js — which screen each tap
// leads to (two off only with a two-produce recipe, a live style used
// silently, one recipe used, several asked by name, none → an engineer,
// Positions only with the switch on) and the part rows' words (Core's verdict
// pill, the style a part runs as, a CATID). Skipped if `node` is not on PATH.
// The spots step runs on the server's own card, read through the station's
// composer route from handlers_flow_spots_test.go's fixtures (newPress6
// ungrouped, newPressGrouped), each written to the test's temp dir, not
// beside the script, where two runs of this package would race on it.
func TestComposerModalJS(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	dir := t.TempDir()
	press6Path := writeComposerRead(t, newPress6(t), filepath.Join(dir, "press6.json"))
	groupedPath := writeComposerRead(t, newPressGrouped(t).press6, filepath.Join(dir, "press6-grouped.json"))
	scriptPath := filepath.Join("testdata", "static", "operator-station", "composer-modal.test.js")
	out, err := exec.Command(nodePath, scriptPath, press6Path, groupedPath).CombinedOutput()
	if err != nil {
		t.Fatalf("composer modal JS test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("composer modal: %s", out)
}

// writeComposerRead writes the station's composer read of f to path.
func writeComposerRead(t *testing.T, f press6, path string) string {
	t.Helper()
	resp := doRequest(t, f.router, "GET", fmt.Sprintf("/api/operator-stations/%d/composer", f.station), nil, nil)
	assertStatus(t, resp, http.StatusOK)
	var flow map[string]any
	must(t, json.NewDecoder(resp.Body).Decode(&flow), "decode the composer read")
	blob, err := json.Marshal(flow)
	must(t, err, "marshal the composer read")
	must(t, os.WriteFile(path, blob, 0o644), "write the composer read")
	return path
}
