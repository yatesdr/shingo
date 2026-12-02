package orders_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/store/orders"
)

// rankHome is the one file allowed to spell the plant's demand ordering: the
// comparator and its SQL twin live together, and everything else composes them.
const rankHome = "store/orders/demand_rank.go"

// rankSpelling matches the ordering written out by hand: `priority DESC`, in
// any case, qualified or not, on a line that is not a // comment.
var rankSpelling = regexp.MustCompile(`(?i)priority\s+DESC`)

// TestNoThirdSpellingOfTheDemandRanking refuses `priority DESC` in any
// non-test Go file of the module but rankHome, so a change to the demand
// ranking (orders.DemandRank) lands in one place: a copy elsewhere would agree
// with it only until one of the two is edited. It reads SQL spellings only; a
// Go comparator written beside Outranks is review's to catch.
func TestNoThirdSpellingOfTheDemandRanking(t *testing.T) {
	t.Parallel()
	root, err := moduleRootForRank()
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
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if filepath.ToSlash(rel) == rankHome {
			return nil
		}
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		for i, line := range strings.Split(string(body), "\n") {
			// Prose naming the ordering explains it; that is documentation of the
			// seam, not a second definition of it.
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if rankSpelling.MatchString(line) {
				found = append(found, filepath.ToSlash(rel)+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(found) != 0 {
		t.Fatalf("the demand ranking must not be spelled at a query; found %d:\n  %s\n\n"+
			"Compose orders.DemandRankOrderBySQL (in SQL) or orders.DemandRank.Outranks (in Go). "+
			"The ranking has exactly two callers by ruling — the line's ORDER BY and the steal's "+
			"outrank check — because the day it becomes time-to-empty it has to change in one place.",
			len(found), strings.Join(found, "\n  "))
	}
}

// TestDemandRankOrderBySQL_IsTotal pins the tiebreak, which the source scan
// above cannot see: it counts SPELLINGS, and a spelling that stops at
// (priority, created_at) is still exactly one.
//
// Without a total order the scan hands back tied rows in whatever sequence
// Postgres chose that call, so the line's order is not a fact about the plant —
// and TestDemandRank_TheScanOrderIsTheComparator, which walks the result
// pairwise against the comparator, has no answer for a pair neither side
// outranks. The tiebreak is the row id because ids ascend with creation, so it
// agrees with the ageing guarantee instead of cutting across it.
func TestDemandRankOrderBySQL_IsTotal(t *testing.T) {
	t.Parallel()
	got := orders.DemandRankOrderBySQL()
	for _, want := range []string{"priority DESC", "created_at ASC", "id ASC"} {
		if !strings.Contains(got, want) {
			t.Errorf("the line's ORDER BY is %q, and it is missing %q. "+
				"Priority, then age, then the row id — the last one is what makes the ranking TOTAL, "+
				"so two demands the plant cannot otherwise separate still come back in one order "+
				"every time.", got, want)
		}
	}
}

// moduleRootForRank walks up until it finds go.mod.
func moduleRootForRank() (string, error) {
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
