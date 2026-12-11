package processes_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestProcessNodeWritersPublishTheirGeneration scans the Edge module for a
// non-test file that writes process_nodes and never mentions NodeGeneration. A
// tree scan, not a unit test, because the defect is a writer nobody thought
// of: it fails nothing and logs nothing, and a board draws the cell as it was
// (processes.BumpNodeGeneration). It is file-level: a second writer in a file
// that already bumps passes; a new writer in a new file is the case it holds.
func TestProcessNodeWritersPublishTheirGeneration(t *testing.T) {
	root := moduleRoot(t)
	write := regexp.MustCompile(`(?i)(INSERT INTO|UPDATE|DELETE FROM)\s+process_nodes\b`)

	// The migrations (store/migrations.go, store/migration_vNN*.go) and the
	// schema package are exempt: they run inside store.Open, before any board
	// holds a version to invalidate.
	exempt := func(rel string) bool {
		rel = filepath.ToSlash(rel)
		return strings.HasPrefix(rel, "store/migration") ||
			strings.HasPrefix(rel, "store/schema/")
	}

	var missing []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if name := info.Name(); name == "node_modules" || name == "testdata" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if exempt(rel) {
			return nil
		}
		blob, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		src := string(blob)
		if !write.MatchString(src) {
			return nil
		}
		if strings.Contains(src, "NodeGeneration") {
			return nil
		}
		missing = append(missing, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(missing) > 0 {
		t.Errorf("these files write process_nodes and never publish the generation:\n  %s\n\n"+
			"A station poll carries a cell-picture VERSION rather than the picture, and\n"+
			"processes.NodeGeneration is the half of that version nothing can derive. A write\n"+
			"that does not bump it leaves every board drawing the cell as it was, with nothing\n"+
			"saying so. Add processes.BumpNodeGeneration() after the write lands (after the\n"+
			"COMMIT, if it is in a transaction).",
			strings.Join(missing, "\n  "))
	}
}

// moduleRoot walks up from this package to the directory holding go.mod, so
// the scan covers the whole edge module rather than this one package.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	testutil.MustNoErr(t, err, "getwd")
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("no go.mod above %s; this scan has to see the whole module", dir)
	return ""
}
