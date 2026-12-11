//go:build docker

package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSharedFilesCarryNoSchemaMutation is the OpenShared lint guard. Files
// that share one database per file (testDBShared) break the contract with DDL
// mutation (ALTER TABLE / RENAME / DROP COLUMN in a Go string), which leaks to
// sibling tests, or by closing the shared handle (db.Close / db.DB.Close),
// which kills every sibling's connection; this fails the package naming the
// contract. Which files may share at all (FIFO-order files, global-unscoped
// asserts, fixed-world fixtures) is a review question, not a lintable shape.
func TestSharedFilesCarryNoSchemaMutation(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob test files: %v (files=%d) — cwd is %s", err, len(files), mustGetwd(t))
	}
	for _, file := range files {
		if file == "shared_open_shared_test.go" {
			continue // this guard names the patterns it forbids; don't match itself
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if !strings.Contains(string(body), "testDBShared(t)") {
			continue // not a shared file — per-test DBs may do anything
		}
		checkSharedFile(t, file, string(body))
	}
}

func checkSharedFile(t *testing.T, file, body string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.Contains(line, "ALTER TABLE"),
			strings.Contains(line, "RENAME COLUMN"),
			strings.Contains(line, "RENAME TO"),
			strings.Contains(line, "DROP COLUMN"):
			if isGoString(line) {
				t.Errorf("%s: schema mutation in a testDBShared file (line %q) — "+
					"a shared-DB file cannot heal DDL for its siblings; revert this file to testDB(t)",
					file, strings.TrimSpace(line))
			}
		case strings.Contains(line, ".Close()"):
			if strings.Contains(line, "db.Close()") || strings.Contains(line, "db.DB.Close()") {
				t.Errorf("%s: DB close in a testDBShared file (line %q) — "+
					"the handle is shared by every test in the file; use testDB(t) if the test needs to close",
					file, strings.TrimSpace(line))
			}
		}
	}
}

// isGoString reports whether the mutation keywords sit inside a Go string
// literal (an actual SQL statement) rather than in a comment, where a mention
// like "// no ALTER TABLE here" is documentation, not mutation.
func isGoString(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "//") {
		return false
	}
	return strings.Contains(trimmed, "`") || strings.Contains(trimmed, `"`)
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		return "(unknown)"
	}
	return wd
}
