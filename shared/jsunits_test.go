package shared

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// TestJSUnits runs each Node test script below as a subtest named for its file
// (`-run 'TestJSUnits/<file>'`); a script passes by exiting 0 having run to
// its end: ran-to-end.js, preloaded, fails one that drains with an await
// still waiting (ranToEndPreload). Skipped when
// `node` is not on PATH. A script that needs more than `node <script>` gets
// its own test. This file's name must not end in _js_test.go: Go reads that
// as GOOS=js and never builds it (scripts/check-go-file-build-constraints.sh).
func TestJSUnits(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	preload := ranToEndPreload(t)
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
			out, err := exec.Command(nodePath, "--require", preload, filepath.FromSlash(script)).CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed:\n%s\nerror: %v", script, out, err)
			}
			t.Logf("%s: %s", script, out)
		})
	}
}

// ranToEndPreload is the absolute path of shared/testdata/js/ran-to-end.js,
// which tells a JS unit file that ran to its end from one that drained.
func ranToEndPreload(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "js", "ran-to-end.js"))
	if err != nil {
		t.Fatalf("ran-to-end.js: %v", err)
	}
	return p
}

// TestRanToEnd_TellsAHangFromAnEnd runs files under ran-to-end.js: one whose
// await never returns fails, saying so, and so does one that drains with a
// promise still waiting; one that ran to its end passes, drained with nothing
// waiting or exited with a fake still waiting.
func TestRanToEnd_TellsAHangFromAnEnd(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping JS unit tests")
	}
	preload := ranToEndPreload(t)
	dir := t.TempDir()
	for _, c := range []struct {
		name, src string
		ends      bool
	}{
		{"hangs", "(async () => { await new Promise(() => {}); console.log('end'); })();", false},
		{"drained waiting", "const never = new Promise(() => {}); console.log('end');", false},
		{"sync end", "console.log('end');", true},
		{"async end", "(async () => { await new Promise((r) => setImmediate(r)); console.log('end'); })();", true},
		{"exited waiting", "const never = new Promise(() => {});\n" +
			"(async () => { await null; console.log('end'); process.exit(0); })();", true},
	} {
		file := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-")+".js")
		if err := os.WriteFile(file, []byte(c.src+"\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", c.name, err)
		}
		out, err := exec.Command(nodePath, "--require", preload, file).CombinedOutput()
		said := strings.Contains(string(out), "did not run to its end")
		if c.ends && (err != nil || said) {
			t.Errorf("%s: ran to its end, got %v:\n%s", c.name, err, out)
		}
		if !c.ends && (err == nil || !said) {
			t.Errorf("%s: did not run to its end, got exit %v, want a failure saying so:\n%s", c.name, err, out)
		}
	}
}
