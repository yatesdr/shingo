package shared

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Chip-class drift support: a chip is `.chip` (the pill) plus a `.chip-<x>`
// modifier (the colour), and a modifier with no rule renders as a bare pill
// the colour of the page behind it. Core's
// TestEveryChipModifierHasAStylesheetRule finds one with these helpers.

// chipUsePattern matches a class attribute or className assignment that
// applies the base `chip` class, capturing the whole class list so the
// modifiers can be pulled out of it. Requiring the base class is the point:
// `plc-chip-connected` (shingoedge.css) is another component's vocabulary,
// not a chip modifier, and needs no colour rule.
var chipUsePattern = regexp.MustCompile(`class(?:Name)?\s*=\s*["']([^"']*\bchip\b[^"']*)["']`)

// chipModifierPattern pulls the `chip-<x>` tokens out of one class list.
var chipModifierPattern = regexp.MustCompile(`\bchip-([a-z0-9-]+)\b`)

// ChipModifiers returns every `chip-<x>` modifier applied alongside the base
// `chip` class in src, sorted and deduplicated.
func ChipModifiers(src string) []string {
	seen := map[string]bool{}
	for _, m := range chipUsePattern.FindAllStringSubmatch(src, -1) {
		classes := m[1]
		// The base class must stand alone in the list. `plc-chip` contains
		// "chip" as a substring but is not it.
		if !hasClass(classes, "chip") {
			continue
		}
		for _, mod := range chipModifierPattern.FindAllStringSubmatch(classes, -1) {
			seen["chip-"+mod[1]] = true
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// cssCommentPattern matches a /* ... */ block, including multi-line ones.
var cssCommentPattern = regexp.MustCompile(`(?s)/\*.*?\*/`)

// CSSDeclaresClass reports whether src contains a rule for `.class`: any
// occurrence followed by a selector terminator, wherever it sits in the
// cascade, since the question is whether the class is reachable at all, not
// which rule wins. Comments are stripped first, so prose naming a class above
// its rule cannot stand in for the rule.
func CSSDeclaresClass(src, class string) bool {
	re := regexp.MustCompile(`\.` + regexp.QuoteMeta(class) + `[\s,{:.]`)
	return re.MatchString(cssCommentPattern.ReplaceAllString(src, " "))
}

func hasClass(classList, want string) bool {
	return slices.Contains(strings.Fields(classList), want)
}
