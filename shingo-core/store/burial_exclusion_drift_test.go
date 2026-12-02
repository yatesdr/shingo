package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBurialExclusionOneSpelling holds "is this slot in front of a bin
// somebody is coming for" to one spelling.
//
// The store selector (findStoreSlot) and the dig's shuffle search
// (SlotsBlockedByHardClaims) have different owner rules, but "in front of" and
// "coming for it" must mean one thing to both, or a bin is buried in the gap
// (docs/lanes.md, "Where a dig may park: the burial set"). A source test,
// because the two statements have different shapes (one candidate, a whole
// group), so only the shared expression can be checked directly.
func TestBurialExclusionOneSpelling(t *testing.T) {
	sites := map[string]string{
		"the store selector's burial clause": filepath.Join("nodes", "lanes.go"),
		"the dig's shuffle-slot exclusion":   "lane_queries.go",
	}
	for what, path := range sites {
		src, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(src), "ShallowerInSameLane(") {
			t.Errorf("%s (%s) no longer goes through ShallowerInSameLane.\n"+
				"Both the store selector and the dig must spell \"in front of\" the same way — if they "+
				"drift, one guard protects a set the other does not and a bin gets buried in the gap. "+
				"If the geometry genuinely needs to change, change the helper.", what, path)
		}
		// AND "COMING FOR IT" IS ONE SPELLING TOO: the claim, the aim, and a live
		// holder's pending row on the bin, the soft hold a complex demand's dig
		// takes on the bin it uncovers. A guard that reads two of the
		// three protects a set the other does not, which is the same gap.
		if !strings.Contains(string(src), `ComingForBinSQL("holder", "held_bin", "held")`) {
			t.Errorf("%s (%s) no longer joins its holder through ComingForBinSQL.\n"+
				"Both guards must read the same three spellings of \"this order is coming for that bin\" "+
				"(claim, aim, pending reservation). Change the helper, not one site.", what, path)
		}
		// Not also asserting the absence of the deleted bridge table's name: a
		// test that cannot tell a gravestone from a dependency would force the
		// gravestones out.
	}
}
