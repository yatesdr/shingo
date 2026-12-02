package www

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain/flowspec"
)

// TestComposerSurfacesSpellNoFieldWordOfTheirOwn: a field is called what the
// claim calls it, from one table (flowspec.Label). It pins that the composer's
// two scripts and the Processes page spell none of the field words the
// retired tables used, as page text (comments stripped).
//
// Scar: five tables once spelled the words, so `paired_core_node` read "Paired
// Core Node" in a refusal, "paired position" in a preset diff and "Paired" in
// a heading, and an engineer had to work out which column a refusal meant.
func TestComposerSurfacesSpellNoFieldWordOfTheirOwn(t *testing.T) {
	t.Parallel()

	// The words the retired tables spelled, and the ones the first fix
	// replaced them with.
	// Both sets are banned as literals: the second lot were better words in a
	// second table, which is the same defect one step on.
	banned := []string{
		"old bins to", "new bins from", "stage new at", "park old at",
		"robot drives via", "third position",
		"paired position", "second paired position", "evacuation destination",
		"evacuation positions",
		"PAIRED BACK POSITION", "STAGE THE NEW BIN AT", "PARK NEW AT", "PARK OLD AT",
		"A/B PARTNER",
	}

	for _, rel := range []string{
		filepath.Join("static", "operator-station", "composer-model.js"),
		filepath.Join("static", "operator-station", "composer-render.js"),
		filepath.Join("static", "js", "pages", "processes-desktop.js"),
	} {
		body, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		// Comments explain what the words USED to be; the rule is about what
		// the page renders.
		src := stripJSComments(string(body))
		for _, w := range banned {
			if strings.Contains(strings.ToLower(src), strings.ToLower(w)) {
				t.Errorf("%s spells %q. A field is called what the claim calls it, and the word "+
					"comes from flowspec.Label — name the field and look it up.", rel, w)
			}
		}
	}
}

// TestRoutingRolesReadInboundAndOutbound: the routing set's three roles read
// Inbound, Staging and Outbound on the Processes page. Their keys stay source
// and destination (data, API, tests); only the words changed, because
// "Sources" beside "Destinations" read as two unrelated lists rather than the
// two ends of one trip. The old words are refused as page text so a new
// label does not bring them back.
func TestRoutingRolesReadInboundAndOutbound(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("static", "js", "pages", "processes-desktop.js"))
	testutil.MustNoErr(t, err, "read the Processes page")
	src := stripJSComments(string(body))
	for _, w := range []string{"Sources", "Destinations", " sources ·", " destinations"} {
		if strings.Contains(src, w) {
			t.Errorf("processes-desktop.js spells %q: the routing roles read Inbound and Outbound on screen", w)
		}
	}
	for _, w := range []string{"'Inbound'", "'Outbound'"} {
		if !strings.Contains(src, w) {
			t.Errorf("processes-desktop.js has no %s role label", w)
		}
	}
}

// TestFlowspecLabelsReachTheStation: the generated block the model reads
// carries the labels, so fieldWord has something to look up.
//
// Without this the fallback is silent and correct-looking: every word on the
// screen becomes the raw column name, which reads like somebody chose it.
func TestFlowspecLabelsReachTheStation(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("static", "operator-station", "flowspec-data.js"))
	testutil.MustNoErr(t, err, "read flowspec-data.js")
	for _, f := range []flowspec.Field{
		flowspec.SwapMode, flowspec.Role, flowspec.PairedCoreNode,
		flowspec.InboundStaging, flowspec.OutboundStaging,
		flowspec.InboundSource, flowspec.OutboundDestination,
		flowspec.ChangeoverEvacNodes, flowspec.KeyRoute,
	} {
		want := `"` + string(f) + `": "` + flowspec.Label(f) + `"`
		if !strings.Contains(string(body), want) {
			t.Errorf("flowspec-data.js carries no label for %s (want %s) — every word the composer "+
				"prints for it would fall back to the raw column name.\n"+
				"  regenerate: go test ./www -run TestStationFlowspecFileMatchesGo -update", f, want)
		}
	}
}

// stripJSComments removes // and /* */ so a note about a retired word is not
// read as the word, trailing comments included: a drift test that fires on
// prose teaches people to stop writing it. A `//` inside a string literal is
// read as a comment too (it truncates `esc('http://…')`); none of the three
// files scanned carries a banned word after one, and understanding JS
// strings would take a parser.
func stripJSComments(src string) string {
	src = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(src, " ")
	return regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(src, " ")
}
