package shared

import (
	"fmt"
	"regexp"
	"sort"
	"testing"
)

// The body-text ramp, measured: the tokens that paint ordinary page text, which
// the badge, chip and chart tests do not reach. Every `--text*` token in
// tokens.css must be in textTokens, so a new one forces a measurement.

// textSurfaces are the elevation steps that host text, each with the evidence
// that it does. `--elev-canvas` is absent: no stylesheet or template uses it,
// so a failure against it would be one no reader sees. If it gains a use site,
// add it here.
var textSurfaces = []struct{ token, why string }{
	{"--elev-surface", "cards and panels — the common case"},
	{"--bg", "the page behind the cards; aliases --elev-base"},
	{"--elev-raised", "raised panels and hover states: components.css .kpi-tile--clickable:hover and the .ov-support panel, style.css .rh-editor > td and .rh-row:hover"},
}

// textTokens is the whole body-text family. Every member is type, so every
// member takes the normal-text floor; a `--text*` token that is not type is a
// naming bug, not an exemption.
var textTokens = []string{
	"--text",
	"--text-muted",
	"--text-strong",
}

var textTokenPattern = regexp.MustCompile(`(?m)^\s*(--text[a-zA-Z0-9-]*)\s*:`)

// TestBodyTextTokensClearAA holds every textTokens member to WCAG AA on every
// textSurfaces step in both themes, and textTokens to exactly the `--text*`
// tokens tokens.css declares.
//
// Scar: --text-tertiary measured 2.91:1 on the light page, below the text floor
// in both themes, on live KPI strips; no test named it. It could not be fixed
// in place (the lightest passing grey was darker than --text-muted), so it was
// deleted and its uses took --text-muted, or --sub-4 for a mark.
func TestBodyTextTokensClearAA(t *testing.T) {
	src := readShared(t, "tokens.css")
	themes := tokenThemes(t, src)

	// Exhaustiveness, both ways. This is the load-bearing half of the test.
	declared := map[string]bool{}
	for _, m := range textTokenPattern.FindAllStringSubmatch(src, -1) {
		declared[m[1]] = true
	}
	if len(declared) == 0 {
		t.Fatal("no --text* tokens found in tokens.css — the recogniser has drifted and this test is a no-op")
	}
	inTable := map[string]bool{}
	for _, tok := range textTokens {
		inTable[tok] = true
	}
	for _, tok := range sortedTextKeys(declared) {
		if !inTable[tok] {
			t.Errorf("%s is declared in tokens.css but is not in textTokens, so nothing measures it.\n"+
				"  Add it here and let it be measured. If it cannot clear %.1f:1 on every surface in textSurfaces, it is\n"+
				"  not a type token — and note that --text-tertiary was DELETED for exactly this reason: the ramp has no\n"+
				"  room for a step below --text-muted (4.58:1 on the worse light surface) that is still readable.",
				tok, AANormalText)
		}
	}
	for _, tok := range textTokens {
		if !declared[tok] {
			t.Errorf("textTokens carries %s but tokens.css no longer declares it — delete the stale entry", tok)
		}
	}

	var measured int
	worst := 999.0
	var worstAt string

	for _, themeName := range []string{"light", "dark"} {
		tbl := themes[themeName]
		for _, surf := range textSurfaces {
			surfHex := resolveToken(tbl, surf.token)
			if !isHex(surfHex) {
				t.Fatalf("%s theme: %s resolved to %q, not a hex colour", themeName, surf.token, surfHex)
			}
			bg := mustColor(t, surfHex)

			for _, tok := range textTokens {
				fgHex := resolveToken(tbl, tok)
				if !isHex(fgHex) {
					t.Errorf("%s theme: %s resolved to %q, not a hex colour — no ratio can be computed, which is how a\n"+
						"  token missing from one theme block passes unmeasured", themeName, tok, fgHex)
					continue
				}
				got := ContrastRatio(mustColor(t, fgHex), bg)
				measured++
				where := fmt.Sprintf("%s/%s on %s", themeName, tok, surf.token)
				if got < worst {
					worst, worstAt = got, where
				}
				if got < AANormalText {
					t.Errorf("body text below AA — %s: %s on %s (%s) is %.4f:1, floor %.1f:1 (WCAG 2.2 SC 1.4.3, AA, normal text).\n"+
						"  That surface hosts text: %s.\n"+
						"  Fix the TOKEN, not the call site — and solve the new value against the WORST surface in\n"+
						"  textSurfaces, because a token used in three places has to pass in the weakest one.",
						where, fgHex, surf.token, surfHex, got, AANormalText, surf.why)
				}
			}
		}
	}

	if measured == 0 {
		t.Fatal("no text/surface pairs measured — the token table or the surface list has drifted")
	}
	t.Logf("body text: %d pairs measured, worst %.4f:1 at %s (floor %.1f:1)", measured, worst, worstAt, AANormalText)
}

func sortedTextKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
