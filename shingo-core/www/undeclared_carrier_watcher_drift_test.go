package www

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInventoryPageReadsTheUndeclaredCarrierCount holds, as source text, the
// count history page's half of the carrier-rule watcher. A bin loaded into a
// carrier its payload does not declare lands, counts as stock on every
// inventory surface and is refused by every sourcing reader, so the count on
// that page and the list on /material-flags are what stand between "that bin
// can never be fetched" and nobody knowing. A JSON key would disable it
// silently: the Go field tag and the JS property are two spellings of one name
// in two languages, and `anomalySummary.undeclared_carrier_bins` evaluating to
// undefined renders as "no findings". No database, no browser.
func TestInventoryPageReadsTheUndeclaredCarrierCount(t *testing.T) {
	t.Parallel()

	const key = "undeclared_carrier_bins"

	goSrc := mustReadRepoFile(t, filepath.FromSlash("../uop/applier.go"))
	if !strings.Contains(goSrc, `json:"`+key+`"`) {
		t.Fatalf("uop.AnomalyDeltaSummary no longer publishes %q.\n"+
			"If the field was renamed, rename it in count-history.js in the same commit; "+
			"if it was deleted, the count history page has lost its only count of carriers "+
			"nothing will ever fetch.", key)
	}

	js := mustReadRepoFile(t, filepath.FromSlash("static/pages/count-history.js"))
	if !strings.Contains(js, "anomalySummary."+key) {
		t.Errorf("count-history.js does not read anomalySummary.%s.\n"+
			"An undefined property renders as zero findings, which is the reassuring "+
			"reading and the wrong one — the produce door lands these bins rather than "+
			"refusing them, so this count is what replaced the refusal.", key)
	}
	if !strings.Contains(js, "/material-flags") {
		t.Error("the count on /inventory/count-history does not link to /material-flags. A bare " +
			"number names no carrier and no fix; the list is on the other page.")
	}
}

func mustReadRepoFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (if the file moved, repoint this guard rather than "+
			"deleting it — a guard that cannot find its subject is a guard that "+
			"passes on nothing)", path, err)
	}
	return string(b)
}
