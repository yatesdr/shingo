package domain

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"shingoedge/domain/flowspec"

	"shingo/protocol"
)

// TestSwapModeWordsMatchTheModel holds composer-model.js's MODES block, the
// JavaScript copy the Edge's screens render their chips and cards from, to the
// one table (shared/swapwords, read through SwapModeWord), which builds a
// preset's suggested name and names each type on Core's Test Orders page. Two
// spellings of "2-robot index" would put one of
// them on the Presets tab and the other on every other screen.
func TestSwapModeWordsMatchTheModel(t *testing.T) {
	path := filepath.Join("..", "www", "static", "operator-station", "composer-model.js")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	block := regexp.MustCompile(`(?s)const MODES = \{(.*?)\};`).FindSubmatch(body)
	if block == nil {
		t.Fatal("composer-model.js has no MODES block — the recogniser has drifted and this test is a no-op")
	}
	pairs := regexp.MustCompile(`(\w+):\s*'([^']*)'`).FindAllStringSubmatch(string(block[1]), -1)
	if len(pairs) == 0 {
		t.Fatal("parsed no modes out of the MODES block")
	}
	seen := 0
	for _, p := range pairs {
		mode, want := p[1], p[2]
		if got := SwapModeWord(protocol.SwapMode(mode)); got != want {
			t.Errorf("SwapModeWord(%q) = %q, the model says %q", mode, got, want)
		}
		seen++
	}
	if seen != 4 {
		t.Errorf("the model declares %d modes; SwapModeWord was written against 4", seen)
	}
	// MODES IS THE CHOOSER'S LIST: "+ Add a position" on a flow with no rows
	// offers exactly these, so they are the modes a recipe can take — the
	// configurable set, the loader's manual swap not among them.
	declared := map[string]bool{}
	for _, p := range pairs {
		declared[p[1]] = true
	}
	for _, m := range protocol.ConfigurableSwapModes() {
		if !declared[string(m)] {
			t.Errorf("the model's MODES has no %q; the chooser would not offer a mode a recipe can take", m)
		}
	}
	if len(declared) != len(protocol.ConfigurableSwapModes()) {
		t.Errorf("the model's MODES has %d modes, the configurable set %d", len(declared), len(protocol.ConfigurableSwapModes()))
	}
	// A mode nothing names gets no word, so a suggested name says the
	// positions alone rather than inventing a label.
	if w := SwapModeWord(protocol.SwapModeManualSwap); w != "" {
		t.Errorf("SwapModeWord(manual_swap) = %q; a loader board is not a choreography a preset names", w)
	}
}

// TestSwapModeWordsAreTitleCase is which words the table and its copy hold:
// title case, "1‑Robot Swap" and never "1 robot swap". The test above only
// says the two agree; this says what they agree on, with the non-breaking
// hyphen kept (U+2011).
func TestSwapModeWordsAreTitleCase(t *testing.T) {
	want := map[protocol.SwapMode]string{
		protocol.SwapModeTwoRobotPressIndex: "Index Swap",
		protocol.SwapModeTwoRobot:           "2‑Robot Swap",
		protocol.SwapModeSingleRobot:        "1‑Robot Swap",
		protocol.SwapModeSequential:         "Sequential A/B",
	}
	for mode, w := range want {
		if got := SwapModeWord(mode); got != w {
			t.Errorf("SwapModeWord(%s) = %q, want %q", mode, got, w)
		}
	}
}

// TestShapeFieldsAreRealClaimFields holds the rule that a field is called
// what the claim calls it: every field shapeFields names is one flowspec
// knows (a typo would render as the raw string), and the invented headings
// (`old bins to` for outbound_destination and the like) are refused by
// label, so a revert is red.
func TestShapeFieldsAreRealClaimFields(t *testing.T) {
	for _, f := range shapeFields {
		if flowspec.Label(f.field) == string(f.field) {
			t.Errorf("shapeFields names %q and flowspec has no label for it, so the diff would show "+
				"the raw column name — add it to fieldLabels or fix the name", f.field)
		}
	}
	// AND THE INVENTED WORDS ARE GONE, by name, so a revert is red rather than
	// quietly re-passing. They are checked against the LABELS now, because the
	// words no longer live in this package at all.
	for _, f := range shapeFields {
		for _, gone := range []string{"old bins to", "new bins from", "stage new at",
			"park old at", "robot drives via", "third position"} {
			if flowspec.Label(f.field) == gone {
				t.Errorf("%q is worded %q again — F3 replaced it with the claim's own name", f.field, gone)
			}
		}
	}
	// The part is in the list of neither: a preset is a shape, never a part.
	for _, f := range shapeFields {
		if f.field == flowspec.PayloadCode {
			t.Error("shapeFields names payload_code — a preset that carried the part would report " +
				"every member as drifted the moment a second part used it")
		}
	}
}

// TestShapeFieldsMatchTheModel holds shapeFields to composer-model.js's
// SHAPE_FIELDS: the same fields in the same order, by name, since both look
// the words up in flowspec's labels. The server words a drifted member's
// fields on the Presets tab and the desktop words an apply's diff one click
// away, so a second spelling or order would read as a different field.
func TestShapeFieldsMatchTheModel(t *testing.T) {
	path := filepath.Join("..", "www", "static", "operator-station", "composer-model.js")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	block := regexp.MustCompile(`(?s)const SHAPE_FIELDS = \[(.*?)
\];`).FindSubmatch(body)
	if block == nil {
		t.Fatal("composer-model.js has no SHAPE_FIELDS block — the recogniser has drifted and this test is a no-op")
	}
	fields := regexp.MustCompile(`field:\s*'([^']*)'`).FindAllStringSubmatch(string(block[1]), -1)
	if len(fields) == 0 {
		t.Fatal("parsed no field names out of the SHAPE_FIELDS block")
	}
	if len(fields) != len(shapeFields) {
		t.Fatalf("the model declares %d shape fields, shapeFields has %d — a shape is one thing or it is not a shape",
			len(fields), len(shapeFields))
	}
	for i, f := range fields {
		if got, want := string(shapeFields[i].field), f[1]; got != want {
			t.Errorf("shapeFields[%d] is %q, the model says %q", i, got, want)
		}
	}
}
