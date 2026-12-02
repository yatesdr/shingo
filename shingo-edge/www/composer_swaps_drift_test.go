package www

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"shingo/protocol"
)

// TestComposerCharacterizationSwapsAreProtocolModes pins the Flow Composer
// characterization suite's SWAPS list to protocol.AllSwapModes().
//
// Its mode list is typed by hand, so a mode added to protocol/ would be a cell
// nothing characterizes while the suite stays green. ALL modes, not
// ConfigurableSwapModes: the suite pins the retired `simple` and
// `manual_swap` too. flowspec-data.js's `modes` is generated, and
// TestStationFlowspecFileMatchesGo holds it.
func TestComposerCharacterizationSwapsAreProtocolModes(t *testing.T) {
	t.Parallel()
	path := filepath.Join("testdata", "static", "js", "pages", "composer-fields.characterization.test.js")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := regexp.MustCompile(`const SWAPS = \[([^\]]*)\];`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("%s: `const SWAPS = [...]` not found — has the list moved?", path)
	}
	var js []string
	for _, v := range regexp.MustCompile(`'([a-z_]+)'`).FindAllSubmatch(m[1], -1) {
		js = append(js, string(v[1]))
	}
	var goModes []string
	for _, mode := range protocol.AllSwapModes() {
		goModes = append(goModes, string(mode))
	}
	sort.Strings(js)
	sort.Strings(goModes)
	if len(js) != len(goModes) {
		t.Fatalf("SWAPS = %v, protocol.AllSwapModes() = %v", js, goModes)
	}
	for i := range js {
		if js[i] != goModes[i] {
			t.Fatalf("SWAPS = %v, protocol.AllSwapModes() = %v", js, goModes)
		}
	}
}
