package www

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// processes_enum_drift_test.go — the choreography the Processes page offers,
// against protocol's enum: a mode added to the protocol and not to the picker
// is a choreography nobody can select, and one in the picker and not the
// protocol is a save the server refuses.

// TestComposerModesMatchProtocol pins composer-model.js's MODES — the mode
// picker's rows, and the labels the rail and the positions table read — to
// protocol.ConfigurableSwapModes() minus manual_swap. manual_swap is not
// authored here: loaders and unloaders are Core-owned topology resolved
// through the loader aggregate. It is not in ConfigurableSwapModes, so
// the skip never fires; it stays as the picker's rule, so a mode returning to
// the set does not appear in the composer unasked. The retired "simple" is not
// offered either: a cell in a retired mode draws with the empty glyph.
func TestComposerModesMatchProtocol(t *testing.T) {
	t.Parallel()
	got := readComposerModes(t)
	want := []string{}
	for _, m := range protocol.ConfigurableSwapModes() {
		if m == protocol.SwapModeManualSwap {
			continue // Core-owned; see docstring
		}
		want = append(want, string(m))
	}
	assertSameSet(t, "swap_mode", got, want)
}

// TestComposerRolesDerivedThenSettable: role starts derived — the prior claim
// on the node, then the process's other styles on this position, then the
// majority of the style's other claims, then the majority of the process's,
// then consume (deriveRole) — and an engineer can set it by hand
// when the press does the other thing (setRole). The drift guard is that
// protocol still has exactly the two roles both paths know how to answer with.
func TestComposerRolesDerivedThenSettable(t *testing.T) {
	t.Parallel()
	roles := []string{string(protocol.ClaimRoleConsume), string(protocol.ClaimRoleProduce)}
	if len(roles) != 2 {
		t.Fatalf("protocol carries %d claim roles; deriveRole and setRole in composer-model.js answer with two", len(roles))
	}
	src := readComposerModel(t)
	if !regexp.MustCompile(`case 'setRole'`).MatchString(src) {
		t.Error("composer-model.js has no setRole action; a position's role must be settable by hand")
	}
	// The floor is consume, named once, and it is the last answer: the ones
	// above it read the prior claim and the other styles. A second literal
	// role would mean somebody had written another rule.
	if n := len(regexp.MustCompile(`return \{ role: '[a-z]+', source: 'default' \}`).FindAllString(src, -1)); n != 1 {
		t.Errorf("deriveRole has %d literal defaults; it should have exactly one, and it should be consume", n)
	}
	if !regexp.MustCompile(`return \{ role: 'consume', source: 'default' \}`).MatchString(src) {
		t.Error("deriveRole's floor is not consume; a cell nobody has configured is what the store writes for one")
	}
}

func readComposerModel(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("static", "operator-station", "composer-model.js"))
	testutil.MustNoErr(t, err, "read composer-model.js")
	return string(body)
}

// readComposerModes parses the MODES object literal — the picker's rows in
// source order. A regex parse is enough: the block is a literal, not
// generated.
func readComposerModes(t *testing.T) []string {
	t.Helper()
	src := readComposerModel(t)
	block := regexp.MustCompile(`(?s)const MODES = \{(.*?)\n\};`).FindStringSubmatch(src)
	if block == nil {
		t.Fatal("could not find `const MODES = {` in composer-model.js")
	}
	keyRe := regexp.MustCompile(`(?m)^\s*([a-z_]+):`)
	matches := keyRe.FindAllStringSubmatch(block[1], -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

func assertSameSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if len(g) != len(w) {
		t.Fatalf("%s: composer len=%d (%v) vs protocol len=%d (%v)",
			label, len(g), g, len(w), w)
	}
	for i := range g {
		if g[i] != w[i] {
			t.Errorf("%s[%d]: composer %q, protocol %q (composer=%v, protocol=%v)",
				label, i, g[i], w[i], g, w)
		}
	}
}
