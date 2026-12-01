// Class selectors read out of a stylesheet literally, for the question
// CSSDeclaresClass (chips.go) does not ask: is a class declared bare in more
// than one stylesheet a page loads (Core's
// TestNoBareClassDeclaredInTwoCoLoadedStylesheets)? A compound or descendant
// selector says which element it means; a bare single class means every
// element with the name, the one shape that collides silently across two
// files that never mention each other.

package shared

import (
	"regexp"
	"sort"
	"strings"
)

// selectorBlockPattern captures the text before each `{` — the selector list of
// a rule, the prelude of an at-rule, or a keyframe stop. Nested at-rule bodies
// fall out for free: the prelude matches once (and is discarded by the `@`
// check in CSSBareClassSelectors) and the rules inside it match after it.
var selectorBlockPattern = regexp.MustCompile(`([^{}]+)\{`)

// bareClassPattern matches ONE class and nothing else: `.foo`, `.foo:hover`,
// `.foo::after`, `.foo:not(.bar)`. It deliberately does not match `.a .b`,
// `.a.b`, `.a > .b`, `div.a` or `.a[data-x]` — every one of those is scoped by
// something, and scoping is what makes a name safe to reuse.
var bareClassPattern = regexp.MustCompile(`^\.([A-Za-z_][0-9A-Za-z_-]*)(?:::?[0-9A-Za-z_-]+(?:\([^)]*\))?)*$`)

// CSSBareClassSelectors returns every class that src declares as a bare
// single-class selector, sorted and deduplicated. Comments are stripped first,
// for the reason CSSDeclaresClass strips them: prose above a rule describing
// the rule is normal, and counting it makes the scan report classes that were
// deleted.
func CSSBareClassSelectors(src string) []string {
	seen := map[string]bool{}
	for _, m := range selectorBlockPattern.FindAllStringSubmatch(cssCommentPattern.ReplaceAllString(src, " "), -1) {
		sel := strings.TrimSpace(m[1])
		if sel == "" || strings.HasPrefix(sel, "@") {
			continue
		}
		for _, part := range strings.Split(sel, ",") {
			if mm := bareClassPattern.FindStringSubmatch(strings.TrimSpace(part)); mm != nil {
				seen[mm[1]] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
