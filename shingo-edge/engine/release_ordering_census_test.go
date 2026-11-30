package engine

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The release paths must not drift apart on ordering. Every operator release
// surface has gates and validations that can refuse, then side effects that
// cannot be taken back, and the failure mode when they interleave: an advisory
// refusal ("not yet, click again") that has already shipped a manifest, zeroed
// a count or created an order. This is a census, not an ordering analysis
// (whether a `return err` is a gate or a side effect is not decidable from
// source): it pins that the set of release surfaces is known, and that the two
// with real gate/side-effect tension state the rule where the next editor reads
// it (TestReleaseSurfacesStateTheirOrdering). A new surface fails until someone
// decides which half it belongs in.

// releaseSurfacesWithStatedOrdering are the release entry points whose bodies
// mix refusals with side effects, and which therefore have to say so. The value
// is the ordering test that pins the behaviour.
var releaseSurfacesWithStatedOrdering = map[string]string{
	"ReleaseStagedOrders":      "TestReleaseStagedOrders_HeldReleaseSplitsAtThePress",
	"ReleaseOrderWithLineside": "TestReleaseOrderWithLineside_U1FiresAfterTheRelease",
}

// releaseSurfacesWithoutGates are the entry points that have no gate/side-effect
// tension to state: thin wrappers, or paths whose every validation already
// precedes their single side effect.
var releaseSurfacesWithoutGates = map[string]string{
	"ReleaseNodeEmpty":             "wrapper around ReleaseNodePartial",
	"ReleaseNodePartial":           "wrapper around releaseNodeInternal",
	"ReleaseNodeWithRemainingUOP":  "wrapper around releaseNodeInternal",
	"ReleaseChangeoverWait":        "fans out to ReleaseChangeoverWaitForNode",
	"ReleaseChangeoverWaitForNode": "validates, then releases; no side effect precedes a refusal",
	"ReleaseChangeoverWaitFor":     "the same act as ReleaseChangeoverWaitForNode, its purpose named",
	// Quality containment's Verify Good: claim lookup, ambiguity and
	// bin-still-standing refusals all precede the move creation; the hold
	// marker clear follows the move as a best-effort audit write.
	"ReleaseFromContainment": "validates, then creates the release move; the hold clear follows it",
}

var engineReleaseFunc = regexp.MustCompile(`func \(e \*Engine\) (Release\w+|FinalizeProduce\w+)\(`)

func TestReleaseSurfacesAreCensused(t *testing.T) {
	t.Parallel()

	found := map[string]string{} // name -> file
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read package dir")
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Clean(name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, m := range engineReleaseFunc.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = name
		}
	}
	if len(found) == 0 {
		t.Fatal("no Engine release surfaces found — the matcher has drifted from the code")
	}

	var uncensused []string
	for name, file := range found {
		_, stated := releaseSurfacesWithStatedOrdering[name]
		_, exempt := releaseSurfacesWithoutGates[name]
		if !stated && !exempt {
			uncensused = append(uncensused, name+" ("+file+")")
		}
	}
	sort.Strings(uncensused)
	if len(uncensused) > 0 {
		t.Errorf("release surface(s) not censused:\n  %s\n\n"+
			"Every operator release path has the same two halves — refusals, then side effects —\n"+
			"and the same failure mode when they interleave: an advisory \"not yet, click again\"\n"+
			"that has already shipped a manifest, zeroed a count, or created an order. Decide which\n"+
			"half this one is, then either add it to releaseSurfacesWithStatedOrdering with the\n"+
			"ordering test that pins it, or to releaseSurfacesWithoutGates with the reason it has\n"+
			"no tension to state.",
			strings.Join(uncensused, "\n  "))
	}

	// A censused surface that no longer exists is a stale entry, and a stale
	// census reads as coverage it is not providing.
	for name, pinnedBy := range releaseSurfacesWithStatedOrdering {
		if _, ok := found[name]; !ok {
			t.Errorf("releaseSurfacesWithStatedOrdering names %s, which no longer exists — delete the entry", name)
			continue
		}
		// The named test must EXIST. An entry pointing at a test somebody
		// renamed or deleted is the census reporting coverage that is gone,
		// which is worse than an honest gap.
		if !testExistsInPackage(t, pinnedBy) {
			t.Errorf("%s is censused as pinned by %s, but no such test exists in this package.\n"+
				"Either restore the test or point the entry at the one that replaced it.", name, pinnedBy)
		}
	}
	for name := range releaseSurfacesWithoutGates {
		if _, ok := found[name]; !ok {
			t.Errorf("releaseSurfacesWithoutGates names %s, which no longer exists — delete the entry", name)
		}
	}
}

// TestReleaseSurfacesStateTheirOrdering checks that the two surfaces with real
// tension carry the rule in their own source, where the next person editing
// them will read it.
//
// Scar: ReleaseStagedOrders shipped the departing bin's manifest and zeroed the
// press before its collision gate, on a held release; ReleaseOrderWithLineside
// created a real unloader order (MaybeCreateUnloaderFullIn) before the release
// was enqueued.
func TestReleaseSurfacesStateTheirOrdering(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ file, marker string }{
		{"release_commit.go", "It cannot refuse on policy"},
		{"release_commit.go", "U1 AFTER THE RELEASE, NOT BEFORE IT"},
		{"release_doors.go", "refuses anything itself"},
	} {
		src, err := os.ReadFile(filepath.Clean(tc.file))
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if !strings.Contains(string(src), tc.marker) {
			t.Errorf("%s no longer states its gate/side-effect ordering (looked for %q).\n"+
				"The rule is what stops the next edit from putting a side effect above a refusal; "+
				"if the code changed shape, restate it rather than dropping it.", tc.file, tc.marker)
		}
	}
}

// testExistsInPackage reports whether a Test function of this name is declared
// anywhere in the package's test files.
func testExistsInPackage(t *testing.T, name string) bool {
	t.Helper()
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read package dir")
	decl := "func " + name + "("
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Clean(entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if strings.Contains(string(src), decl) {
			return true
		}
	}
	return false
}
