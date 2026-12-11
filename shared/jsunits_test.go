package shared

import (
	"os/exec"
	"path"
	"path/filepath"
	"testing"
)

// TestJSUnits runs each Node test script below as a subtest named for its file
// (`-run 'TestJSUnits/<file>'`); a script passes by exiting 0. Skipped when
// `node` is not on PATH. A script that needs more than `node <script>` gets
// its own test. This file's name must not end in _js_test.go: Go reads that
// as GOOS=js and never builds it (scripts/check-go-file-build-constraints.sh).
func TestJSUnits(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	for _, script := range []string{
		"testdata/js/utils.dashboard.test.js",
		"testdata/js/utils.delegateactions.test.js",
		"testdata/js/utils.escape.test.js",
		"testdata/js/utils.livedurations.test.js",
		"testdata/js/utils.planttime.test.js",
		"testdata/js/utils.settings.test.js",
		"testdata/js/utils.tablesort.test.js",
	} {
		t.Run(path.Base(script), func(t *testing.T) {
			out, err := exec.Command(nodePath, filepath.FromSlash(script)).CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed:\n%s\nerror: %v", script, out, err)
			}
			t.Logf("%s: %s", script, out)
		})
	}
}
