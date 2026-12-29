package www

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingocore/dispatch/binresolver"
)

// TestNodeAlgorithmVocabularyMatchesResolver pins the group pop-up to the
// resolver's constants: the retrieve and store algorithm codes it offers
// (nodes-group.js RETRIEVE, STORE) and the settings it posts them under.
//
// Both sides are hand-typed. A code the page offers and the resolver does not
// know falls through to the resolver's default (FIFO / LKND) with no error, so
// an operator picks an algorithm and gets a different one; a setting posted
// under another spelling is read by nothing, and the group runs its default.
func TestNodeAlgorithmVocabularyMatchesResolver(t *testing.T) {
	t.Parallel()
	js := readFile(t, filepath.Join("static", "pages", "nodes-group.js"))

	codes := func(table string) []string {
		m := regexp.MustCompile(`(?m)^const ` + table + ` = \[(.*)\];$`).FindStringSubmatch(js)
		if m == nil {
			t.Fatalf("nodes-group.js: const %s not found; repoint this pin", table)
		}
		var out []string
		for _, c := range regexp.MustCompile(`\['([^']*)', '[^']*'\]`).FindAllStringSubmatch(m[1], -1) {
			out = append(out, c[1])
		}
		sort.Strings(out)
		return out
	}
	sorted := func(v ...string) []string { sort.Strings(v); return v }

	if got, want := codes("RETRIEVE"), sorted(binresolver.RetrieveFIFO, binresolver.RetrieveCOST, binresolver.RetrieveFAVL); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("nodes-group.js retrieval codes = %v, resolver codes = %v", got, want)
	}
	if got, want := codes("STORE"), sorted(binresolver.StoreLKND, binresolver.StoreDPTH); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("nodes-group.js storage codes = %v, resolver codes = %v", got, want)
	}

	// The settings door takes each setting under the resolver's property key.
	settings := regexp.MustCompile(`(?s)function settingsOf\(g\) \{(.*?)\n\}`).FindStringSubmatch(js)
	if settings == nil {
		t.Fatalf("nodes-group.js: settingsOf not found; repoint this pin")
	}
	for _, key := range []string{binresolver.PropRetrieveAlgorithm, binresolver.PropStoreAlgorithm, binresolver.PropResolveAround} {
		if !strings.Contains(settings[1], "\n        "+key+": g."+key) {
			t.Errorf("nodes-group.js does not read and post the setting %q (resolver key) — the saved value is read by nothing", key)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}
