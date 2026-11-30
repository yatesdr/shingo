package plantspec

import (
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
)

// TestCommittedSpecsValidate runs the validator over every plant spec in the
// repository.
//
// The specs are the sim's fixtures, and a fixture that cannot be seeded is a
// scenario nobody can run; this catches one in milliseconds, with no
// containers, where seeddev needs Postgres and SQLite up.
func TestCommittedSpecsValidate(t *testing.T) {
	t.Parallel()
	specs, err := filepath.Glob(filepath.Join("..", "..", "plants", "*.yaml"))
	testutil.MustNoErr(t, err, "glob plants")
	if len(specs) == 0 {
		t.Fatal("no plant specs found — the path is wrong, and a test that checks nothing passes")
	}
	for _, spec := range specs {
		t.Run(filepath.Base(spec), func(t *testing.T) {
			t.Parallel()
			p, err := Load(spec)
			testutil.MustNoErr(t, err, "load")
			if err := p.Validate(); err != nil {
				t.Errorf("%v", err)
			}
		})
	}
}
