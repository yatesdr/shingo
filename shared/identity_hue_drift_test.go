package shared

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The robot identity hues and the style guide's account of them
// (docs/ui-style-guide/04-design-tokens.md, "Robot identity hues"). The three
// tokens are the only saturated colours on a cell picture or plant map that
// are not a status. These tests hold the master to the prose: a hue that moves
// while the guide quotes the old one, or is added and never written down, is
// a rule nobody can find. That both surfaces declare every --os-* alias the
// glyph file reads is the Edge's TestBothSurfacesDeclareTheGlyphFilesTokens.

// identityHues is the set, and the guide's table must carry every one.
var identityHues = []string{"--robot-1", "--robot-2", "--station"}

func TestIdentityHuesAreDeclaredOnce(t *testing.T) {
	src := readShared(t, "tokens.css")
	root := extractTheme(t, src, ":root")
	dark := extractTheme(t, src, `[data-theme="dark"]`)
	for _, tok := range identityHues {
		if extractTokenValue(root, tok) == "" {
			t.Errorf("tokens.css :root declares no %s", tok)
		}
		// THEME-INVARIANT ON PURPOSE, and this is the assertion that says so.
		// A robot's colour is its identity: the same robot on a light admin
		// page and a dark HMI is the same robot, and a per-theme value would
		// mean the teal leg on the desktop and the teal leg on the station
		// were two different teals nobody had reconciled.
		if v := extractTokenValue(dark, tok); v != "" {
			t.Errorf("tokens.css overrides %s in the dark theme (%s); an identity hue is one value, both themes", tok, v)
		}
	}
	if extractTokenValue(root, "--robot-1") == extractTokenValue(root, "--robot-2") {
		t.Error("Robot 1 and Robot 2 share a value — two robots on one picture would be indistinguishable")
	}
}

// TestStyleGuideQuotesTheIdentityHues holds the guide's token block to
// tokens.css, value for value.
func TestStyleGuideQuotesTheIdentityHues(t *testing.T) {
	src := readShared(t, "tokens.css")
	root := extractTheme(t, src, ":root")
	guide := readStyleGuide(t)
	for _, tok := range identityHues {
		want := extractTokenValue(root, tok)
		if want == "" {
			t.Fatalf("tokens.css declares no %s — this test would pass vacuously", tok)
		}
		// The guide names it, in its token block and in its own table.
		hits := regexp.MustCompile(regexp.QuoteMeta(tok)).FindAllString(guide, -1)
		if len(hits) < 2 {
			t.Errorf("docs/ui-style-guide.md mentions %s %d time(s); it belongs in the shared token block AND in the identity-hue table",
				tok, len(hits))
		}
		if !regexp.MustCompile(regexp.QuoteMeta(want)).MatchString(guide) {
			t.Errorf("docs/ui-style-guide.md never quotes %s's value %s. Whichever is right, both move together.", tok, want)
		}
	}
}

// readStyleGuide reads the guide off disk. It is not embedded — it is
// documentation, not a served asset — so the path is relative to this package
// and up two levels to the repo root.
func readStyleGuide(t *testing.T) string {
	t.Helper()
	parts, err := filepath.Glob(filepath.Join("..", "docs", "ui-style-guide", "*.md"))
	testutil.MustNoErr(t, err, "glob docs/ui-style-guide")
	if len(parts) == 0 {
		t.Fatal("docs/ui-style-guide/ holds no parts — the guide is split, not gone")
	}
	sort.Strings(parts)
	var b strings.Builder
	for _, p := range parts {
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		b.Write(body)
	}
	return b.String()
}

// ── the ink on a fill, and the scrim ─────────────────────────────────────────
//
// Two tokens with the hues' failure mode from the other direction: where a
// token is missing, each component writes its own literal (two scrims, .5 on
// the Edge and .45 on Core, that nobody chose to differ). These hold that each
// token exists, the guide quotes its value, and the components read it on
// both admin surfaces, since a token nothing reads is one the next literal
// ignores.

// surfaceInkTokens is the pair, with whether the dark theme is allowed to
// override it. The ink is not: the fill under it is theme-invariant, so
// the white on it is one value. The scrim is: the page it darkens is.
var surfaceInkTokens = []struct {
	name     string
	perTheme bool
}{
	{"--on-accent-solid", false},
	{"--scrim", true},
}

func TestSurfaceInkTokensAreDeclared(t *testing.T) {
	src := readShared(t, "tokens.css")
	root := extractTheme(t, src, ":root")
	dark := extractTheme(t, src, `[data-theme="dark"]`)
	for _, tok := range surfaceInkTokens {
		if extractTokenValue(root, tok.name) == "" {
			t.Errorf("tokens.css :root declares no %s", tok.name)
		}
		v := extractTokenValue(dark, tok.name)
		switch {
		case tok.perTheme && v == "":
			t.Errorf("tokens.css does not override %s in the dark theme; the scrim darkens a page whose colour changes, so its value has to change with it", tok.name)
		case !tok.perTheme && v != "":
			t.Errorf("tokens.css overrides %s in the dark theme (%s); it sits on a theme-invariant fill, so it is one value in both", tok.name, v)
		}
	}
}

func TestStyleGuideQuotesTheSurfaceInkTokens(t *testing.T) {
	src := readShared(t, "tokens.css")
	root := extractTheme(t, src, ":root")
	guide := readStyleGuide(t)
	for _, tok := range surfaceInkTokens {
		want := extractTokenValue(root, tok.name)
		if want == "" {
			t.Fatalf("tokens.css declares no %s — this test would pass vacuously", tok.name)
		}
		if !regexp.MustCompile(regexp.QuoteMeta(tok.name)).MatchString(guide) {
			t.Errorf("docs/ui-style-guide.md never names %s; a token with no entry in the guide is a token nobody knows the rule for", tok.name)
		}
		if !regexp.MustCompile(regexp.QuoteMeta(want)).MatchString(guide) {
			t.Errorf("docs/ui-style-guide.md never quotes %s's value %s. Whichever is right, both move together.", tok.name, want)
		}
	}
}

// TestSurfaceInkTokensAreReadByBothAdminSurfaces is the half that keeps the
// literal from coming back. Each entry is a file and the declarations that
// must reference the token rather than spell the colour out.
func TestSurfaceInkTokensAreReadByBothAdminSurfaces(t *testing.T) {
	//
	// MATCHED AS A DECLARATION, not as bytes. These were whitespace-exact
	// strings ("background: var(--scrim);"), so reformatting the stylesheet —
	// two spaces, a line break, a shorthand — failed a test about whether the
	// token is read at all. The property and the var() are the rule.
	decl := func(prop, tok string) *regexp.Regexp {
		return regexp.MustCompile(regexp.QuoteMeta(prop) + `\s*:\s*var\(\s*` + regexp.QuoteMeta(tok) + `\s*[,)]`)
	}
	for _, c := range []struct {
		path string
		want *regexp.Regexp
	}{
		{filepath.Join("..", "shingo-edge", "www", "static", "css", "shingoedge.css"), decl("background", "--scrim")},
		{filepath.Join("..", "shingo-edge", "www", "static", "css", "shingoedge.css"), decl("color", "--on-accent-solid")},
		{filepath.Join("..", "shingo-core", "www", "static", "style.css"), decl("background", "--scrim")},
		{filepath.Join("..", "shingo-core", "www", "static", "style.css"), decl("color", "--on-accent-solid")},
		// No processes-desktop.css row: the Processes page's #pd-scrim
		// carries .modal-overlay, so its one scrim is shingoedge.css's above.
		// .pd-btn.primary sits in components.css with .set-btn.primary.
		{"components.css", decl("color", "--on-accent-solid")},
	} {
		body, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatalf("read %s: %v", c.path, err)
		}
		if !c.want.Match(body) {
			t.Errorf("%s has no declaration matching %v — the literal it replaced is the thing this token exists to prevent", c.path, c.want)
		}
	}
}

// TestTheStationPictureCarriesNoLiteralColour holds flow-picture.css, the one
// stylesheet the station and the Processes page share, to tokens only.
//
// Scar: it carried literal colours once, and the near-white two of them used
// was --text-strong's dark value, which put a position's name in near-white on
// a white card on the light Processes page.
func TestTheStationPictureCarriesNoLiteralColour(t *testing.T) {
	path := filepath.Join("..", "shingo-edge", "www", "static", "operator-station", "flow-picture.css")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	// Comments are stripped first: this file's own header explains which
	// colours it used to spell out, and a rule that reported its own prose
	// would be one nobody could satisfy.
	body = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAll(body, []byte(" "))
	lit := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|rgba?\(`)
	var offenders []string
	for _, line := range strings.Split(string(body), "\n") {
		if lit.MatchString(line) {
			offenders = append(offenders, strings.TrimSpace(line))
		}
	}
	if len(offenders) > 0 {
		t.Errorf("flow-picture.css spells out %d colour(s). Both surfaces load shared/tokens.css now, "+
			"so there is no reason left for a literal here — add a token:\n  %s",
			len(offenders), strings.Join(offenders, "\n  "))
	}
}
