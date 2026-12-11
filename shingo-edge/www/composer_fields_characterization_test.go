package www

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain/flowspec"
)

// TestComposerFieldsCharacterization runs the Node-based characterization of
// the composer's field rules: every (role, swap_mode) cell against the model,
// which fails if it pins fewer than the 528 facts the retired claim-editor
// suite pinned. No npm; skipped when node is absent.
func TestComposerFieldsCharacterization(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping the composer field characterization")
	}
	scriptPath := filepath.Join("testdata", "static", "js", "pages", "composer-fields.characterization.test.js")
	out, err := exec.Command(nodePath, scriptPath).CombinedOutput()
	if err != nil {
		t.Fatalf("composer field characterization failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("composer fields: %s", out)
}

// -update regenerates the station's flowspec copy.
var updateFlowspec = flag.Bool("update", false, "regenerate the station's flowspec copy")

// TestStationFlowspecFileMatchesGo: flowspec-data.js is flowspec.ExportJSON,
// byte for byte. A file, not an endpoint: the composer clears the fields a
// choreography forbids as the operator changes it, so its oracle cannot sit
// behind a round trip. The station and processes.html load this one file, Go
// is its only author, and this test is its one -update:
//
//	go test ./www -run TestStationFlowspecFileMatchesGo -update
func TestStationFlowspecFileMatchesGo(t *testing.T) {
	t.Parallel()
	path := filepath.Join("static", "operator-station", "flowspec-data.js")
	want, err := flowspec.ExportJSON()
	testutil.MustNoErr(t, err, "")
	body := append([]byte(stationFlowspecHeader), want...)
	body = append(bytes.TrimSuffix(body, []byte("\n")), []byte(";\n")...)
	if *updateFlowspec {
		testutil.MustNoErr(t, os.WriteFile(path, body, 0o644), "")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is missing; regenerate: go test ./www -run TestStationFlowspecFileMatchesGo -update", path)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("%s is stale against domain/flowspec.\n"+
			"  regenerate: go test ./www -run TestStationFlowspecFileMatchesGo -update", path)
	}
	if bytes.Contains(got, []byte("\r")) {
		t.Errorf("%s carries CR bytes; the repo is LF", path)
	}
}

// The station file's preamble. A classic script so composer-model.js can be
// loaded the same way by the browser and by its Node test.
const stationFlowspecHeader = `// flowspec-data.js — GENERATED from domain/flowspec by
// TestStationFlowspecFileMatchesGo. Do not edit: regenerate with
//   go test ./www -run TestStationFlowspecFileMatchesGo -update
// The Flow Composer reads window.FLOWSPEC to know which fields a choreography
// forbids, so a stale copy here is a cell the operator can still fill and the
// server then refuses.
window.FLOWSPEC = `
