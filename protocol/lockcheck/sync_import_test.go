package lockcheck

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

var declaresALock = regexp.MustCompile(`lockcheck\.(RW)?Mutex\[`)

// TestEveryFileThatDeclaresALockImportsSync holds each non-test file outside
// lockcheck, in Core, the Edge and protocol, that declares a lockcheck lock to
// importing sync (blank when nothing else there uses it), so the production
// alias inlines the lock's fast path as a lock declared with sync does.
//
// Scar: Go inlines that fast path into a package that has sync's inline
// bodies, which a package that never imports sync may lack. cms/poster, the
// one lock-declaring package without them, called sync.(*Mutex).Lock where a
// lock declared with sync inlined its compare-and-swap.
func TestEveryFileThatDeclaresALockImportsSync(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	checked := 0
	for _, mod := range []string{"shingo-core", "shingo-edge", "protocol"} {
		err := filepath.WalkDir(filepath.Join(root, mod), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
				filepath.Base(filepath.Dir(path)) == "lockcheck" {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly|parser.ParseComments)
			if err != nil {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !declaresALock.Match(stripComments(src)) {
				return nil
			}
			checked++
			for _, im := range f.Imports {
				if im.Path.Value == `"sync"` {
					return nil
				}
			}
			t.Errorf("%s declares a lockcheck lock and does not import sync", path)
			return nil
		})
		testutil.MustNoErr(t, err, "")
	}
	if checked < 50 {
		t.Fatalf("checked %d files that declare a lock; the walk missed the tree", checked)
	}
}

func stripComments(src []byte) []byte {
	return regexp.MustCompile(`//[^\n]*`).ReplaceAll(src, nil)
}
