package reconciliation_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// acquiringSpelling matches the acquiring set written out by hand in a SQL
// string, in either order, with or without spaces: `'pending','queued'`, the
// set protocol.IsAcquiring holds, and `'queued','sourcing'`, its old spelling.
var acquiringSpelling = regexp.MustCompile(
	`'pending'\s*,\s*'queued'|'queued'\s*,\s*'pending'|'queued'\s*,\s*'sourcing'|'sourcing'\s*,\s*'queued'`)

// TestAcquiringSetHasExactlyOneSpelling is blocking_drift_test's guard applied
// to the acquiring set: no query spells it by hand. protocol.AcquiringStatusSQLList
// is its one definition (protocol.IsAcquiring in Go, held to it in
// status_test.go); a non-test Go file of the module spelling it
// (acquiringSpelling) fails here. A source scan, because the claim is how the
// set is spelled: spellings that agree by coincidence read as by design.
//
// Scar: store/reconciliation carried its own `'queued','sourcing'` under a
// comment saying no protocol predicate meant "still acquiring", though
// protocol.IsAcquiring already did.
func TestAcquiringSetHasExactlyOneSpelling(t *testing.T) {
	t.Parallel()
	root, err := moduleRootDir()
	testutil.MustNoErr(t, err, "resolve module root")
	var found []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		for i, line := range strings.Split(string(body), "\n") {
			// Comments name the values to explain them; that is documentation of
			// the set, not a second definition of it.
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if acquiringSpelling.MatchString(line) {
				found = append(found, filepath.ToSlash(rel)+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(found) != 0 {
		t.Fatalf("the acquiring set must not be spelled at a query; found %d:\n  %s\n\n"+
			"Use protocol.AcquiringStatusSQLList() (or protocol.IsAcquiring in Go). A hand-written "+
			"copy is a second definition of which orders are still acquiring their material, and "+
			"that is the set the whole meaning migration turns on.",
			len(found), strings.Join(found, "\n  "))
	}
}

// moduleRootDir walks up until it finds go.mod, rather than counting ".." hops.
func moduleRootDir() (string, error) {
	dir, err := filepath.Abs(".")
	if err != nil {
		return "", err
	}
	for {
		if _, serr := os.Stat(filepath.Join(dir, "go.mod")); serr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
}
