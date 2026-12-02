package shared

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// The chip contrast floors, for the `.chip-*` family in components.css: a
// second pill vocabulary beside the Signal badges, whose fill is a
// color-mix wash composited over the surface it lands on (CompositeOver).
// The text floor is a hard 4.5:1. The boundary floor (SC 1.4.11) holds opaque
// chips only: a translucent chip is a non-interactive pill around a label that
// carries the meaning, and lifting its wash to 3:1 would make it a badge
// (TestChipBoundaryNeedsNearOpacity). That rests on every chip printing a
// label; an icon-only chip puts the meaning back in the shape and the floor
// back on it.

type chipSpec struct {
	class   string
	fillTok string  // token composited to make the background
	alpha   float64 // color-mix percentage / 100; 1.0 = opaque
	inkTok  string  // token used for the label — MUST NOT be fillTok
}

func (c chipSpec) opaque() bool { return c.alpha >= 1.0 }

// Declared here rather than parsed out of the CSS, because a color-mix parser
// would be a second implementation of the cascade to get wrong. The
// exhaustiveness check is what stops the table drifting: every `.chip-<x>`
// rule in components.css must appear here, and every entry here must still
// exist in the CSS.
var chipSpecs = []chipSpec{
	{class: "chip-ok", fillTok: "--viz-green", alpha: 0.16, inkTok: "--chip-ink-ok"},
	{class: "chip-near", fillTok: "--viz-amber", alpha: 0.18, inkTok: "--chip-ink-near"},
	{class: "chip-below", fillTok: "--viz-coral", alpha: 0.18, inkTok: "--chip-ink-below"},
	{class: "chip-muted", fillTok: "--text-muted", alpha: 0.15, inkTok: "--chip-ink-muted"},
	// The only opaque chip, held to the boundary floor too.
	{class: "chip-err", fillTok: "--viz-coral", alpha: 1.0, inkTok: "--chip-ink-err"},
	// Shares .chip-near's ink on purpose; see components.css.
	{class: "chip-warn", fillTok: "--viz-amber", alpha: 0.20, inkTok: "--chip-ink-near"},
}

var chipRuleRe = regexp.MustCompile(`(?m)^\.(chip-[a-z]+)\s*\{`)

const (
	// SC 1.4.3, AA, normal text. Chip labels are 0.74rem/600 — under the
	// large-text cut-off, so 4.5 applies, not 3.0.
	chipTextFloor = AANormalText
	// SC 1.4.11, asserted for opaque chips only (see the header).
	chipBoundaryFloor = AANonText
)

func TestChipContrast(t *testing.T) {
	themes := tokenThemes(t, readShared(t, "tokens.css"))
	componentsSrc := readShared(t, "components.css")

	// Exhaustiveness, both directions. An unmeasured chip is the entire
	// failure mode this file exists for.
	declared := map[string]bool{}
	for _, m := range chipRuleRe.FindAllStringSubmatch(componentsSrc, -1) {
		declared[m[1]] = true
	}
	if len(declared) == 0 {
		t.Fatal("no .chip-* rules found in components.css — the recogniser has drifted and this test is a no-op")
	}
	inTable := map[string]bool{}
	for _, c := range chipSpecs {
		inTable[c.class] = true
	}
	for class := range declared {
		if !inTable[class] {
			t.Errorf(".%s has a rule in components.css but no entry in chipSpecs, so nothing measures its contrast.\n"+
				"  Add it: fill token, color-mix percentage, ink token.", class)
		}
	}
	for class := range inTable {
		if !declared[class] {
			t.Errorf("chipSpecs carries .%s but components.css no longer declares it — delete the stale entry", class)
		}
	}

	var measured int
	worstText := 999.0
	var worstTextAt string

	for _, themeName := range []string{"light", "dark"} {
		tbl := themes[themeName]
		// Chips ride on cards and on the page, same as the viz tokens, and the
		// worse of the two is the one that has to pass.
		for _, surfTok := range []string{"--surface", "--bg"} {
			surfHex := resolveToken(tbl, surfTok)
			if !isHex(surfHex) {
				t.Fatalf("%s theme: %s resolved to %q, not a hex colour", themeName, surfTok, surfHex)
			}
			surf := mustColor(t, surfHex)

			for _, c := range chipSpecs {
				fillHex := resolveToken(tbl, c.fillTok)
				inkHex := resolveToken(tbl, c.inkTok)
				if !isHex(fillHex) || !isHex(inkHex) {
					t.Errorf("%s theme: .%s resolved to fill=%q ink=%q — not both hex, so no ratio can be computed.\n"+
						"  A --chip-ink-* token missing from one theme block is the likely cause.",
						themeName, c.class, fillHex, inkHex)
					continue
				}

				fill := CompositeOver(mustColor(t, fillHex), c.alpha, surf)
				textRatio := ContrastRatio(mustColor(t, inkHex), fill)
				measured++
				where := fmt.Sprintf("%s/%s on %s", themeName, c.class, surfTok)

				if textRatio < worstText {
					worstText, worstTextAt = textRatio, where
				}

				if textRatio < chipTextFloor {
					t.Errorf("chip text below AA — %s: ink %s (%s) on the composited fill (%s at %.0f%% over %s) is %.2f:1, "+
						"floor %.2f:1.\n"+
						"  Re-derive the ink: scale the fill hue toward black (light) or white (dark) until it clears "+
						"on the WORSE of --surface and --bg.",
						where, inkHex, c.inkTok, c.fillTok, c.alpha*100, surfHex, textRatio, chipTextFloor)
				}

				// Boundary floor: opaque chips only. See the header for why a
				// labelled translucent pill is outside SC 1.4.11.
				if c.opaque() {
					boundRatio := ContrastRatio(fill, surf)
					if boundRatio < chipBoundaryFloor {
						t.Errorf("opaque chip boundary below AA — %s: the fill is %.2f:1 against the surface, floor %.2f:1.\n"+
							"  This chip has no wash to hide behind: its pill IS the object being seen.",
							where, boundRatio, chipBoundaryFloor)
					}
				}
			}
		}
	}

	if measured == 0 {
		t.Fatal("no chips measured — the token table or the chip table has drifted")
	}
	t.Logf("chips measured: %d | text: worst %.2f:1 at %s (floor %.2f)", measured, worstText, worstTextAt, chipTextFloor)
}

// TestChipInkIsNotItsFill asserts the structural rule directly: a chip whose
// ink token is its fill token cannot be tuned into compliance, since the fill
// is a wash of the ink and the gap between them is capped by the mix.
// TestChipContrast would catch a re-collapse only where the ratio lands under
// 4.5, which on a dark surface with a bright mark it might not.
//
// Scar: five of the six chips once drew ink and fill from one token, which put
// every light-theme combination below the text floor.
func TestChipInkIsNotItsFill(t *testing.T) {
	for _, c := range chipSpecs {
		if c.inkTok == c.fillTok {
			t.Errorf(".%s uses %s for both fill and ink.\n"+
				"  A chip's fill is a wash of its ink, so the two cannot both be tuned — "+
				"give the chip a --chip-ink-* token.", c.class, c.fillTok)
		}
		if !strings.HasPrefix(c.inkTok, "--chip-ink-") {
			t.Errorf(".%s draws its ink from %s, which is not a --chip-ink-* token.\n"+
				"  --viz-* are MARK colours held to 3:1 and --sub-* are STRUCTURE steps; "+
				"neither is held to a text floor. Ink is type and needs a type token.", c.class, c.inkTok)
		}
	}
}

// TestChipBoundaryNeedsNearOpacity holds the fact the header's boundary rule
// rests on: no translucent chip could reach 3:1 against the surface at an
// opacity that still reads as a wash (50% or less). If a token change lets one
// reach it cheaply, this fails, and the boundary floor should be weighed for
// that chip rather than inherited.
func TestChipBoundaryNeedsNearOpacity(t *testing.T) {
	const washCeiling = 0.50
	themes := tokenThemes(t, readShared(t, "tokens.css"))

	for _, c := range chipSpecs {
		if c.opaque() {
			continue
		}
		// Smallest alpha at which this fill clears the boundary floor on the
		// WORSE of the two surfaces, in the worse theme.
		needed := -1.0
		for i := 1; i <= 100; i++ {
			a := float64(i) / 100.0
			worst := 999.0
			for _, themeName := range []string{"light", "dark"} {
				tbl := themes[themeName]
				for _, surfTok := range []string{"--surface", "--bg"} {
					surf := mustColor(t, resolveToken(tbl, surfTok))
					fill := CompositeOver(mustColor(t, resolveToken(tbl, c.fillTok)), a, surf)
					if r := ContrastRatio(fill, surf); r < worst {
						worst = r
					}
				}
			}
			if worst >= chipBoundaryFloor {
				needed = a
				break
			}
		}
		if needed < 0 {
			t.Logf(".%s cannot reach %.1f:1 against the surface at any opacity", c.class, chipBoundaryFloor)
			continue
		}
		t.Logf(".%s would need %.0f%% opacity to clear the %.1f:1 boundary floor (ships at %.0f%%)",
			c.class, needed*100, chipBoundaryFloor, c.alpha*100)
		if needed <= washCeiling {
			t.Errorf(".%s reaches the %.1f:1 boundary floor at only %.0f%% opacity, still within wash range.\n"+
				"  The ruling that SC 1.4.11 does not reach this chip was justified by the cost of satisfying it "+
				"(69-89%% opacity, i.e. becoming a Signal badge). That justification no longer holds here — "+
				"revisit the ruling for this chip.", c.class, chipBoundaryFloor, needed*100)
		}
	}
}
