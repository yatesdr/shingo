package shared

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol"
)

// TestStatusClassesCoversAllProtocolStatuses asserts that every value in
// protocol.AllStatuses() has a .badge-<status> rule in
// shared/status-classes.css, so a new status without one fails rather than
// rendering as the neutral base .badge. The check is presence only, in any
// selector or context (:root, [data-theme="dark"], a selector list).
func TestStatusClassesCoversAllProtocolStatuses(t *testing.T) {
	src := readShared(t, "status-classes.css")
	for _, s := range protocol.AllStatuses() {
		class := "badge-" + string(s)
		if !cssDeclaresClass(src, class) {
			t.Errorf("status-classes.css missing rule for .%s (protocol.Status %q)", class, s)
		}
	}
}

// TestStatusClassesNoStrayBadgeClasses asserts the inverse: no
// .badge-<x> class in the file references a status that isn't in
// protocol.AllStatuses(). Catches the case where a status was retired
// from the protocol but its CSS lingered.
//
// Allowlist:
//   - "sm" is a size modifier, not a status.
//   - "info", "warn", "muted" are non-status semantic chips — used by
//     pages like Edge's replenishment.html for source/confidence
//     labels that aren't lifecycle states. They're defined alongside
//     the status classes in shared/status-classes.css because they
//     share the .badge base style, but they're orthogonal to
//     protocol.AllStatuses().
//
// Any other non-status badge variants (e.g. role/subsystem chips)
// belong in a component-specific CSS file, not status-classes.css.
func TestStatusClassesNoStrayBadgeClasses(t *testing.T) {
	src := readShared(t, "status-classes.css")
	statusSet := make(map[string]bool)
	for _, s := range protocol.AllStatuses() {
		statusSet[string(s)] = true
	}
	allow := map[string]bool{
		"sm":    true,
		"info":  true,
		"warn":  true,
		"muted": true,
	}

	re := regexp.MustCompile(`\.badge-([a-zA-Z0-9_]+)`)
	for _, m := range re.FindAllStringSubmatch(src, -1) {
		suffix := m[1]
		if allow[suffix] {
			continue
		}
		if !statusSet[suffix] {
			t.Errorf("status-classes.css declares .badge-%s but protocol.AllStatuses() does not contain %q", suffix, suffix)
		}
	}
}

// TestTokensCSSHasRequiredSemantic ensures the design tokens the style
// guide promises are all defined. A removed token breaks every
// component that references it; this test fails fast on regression.
//
// Color tokens must appear in BOTH :root and [data-theme="dark"]
// blocks — a missing dark-mode override means the light value bleeds
// into dark and breaks contrast. Geometry tokens only need to exist
// once (they're theme-invariant).
func TestTokensCSSHasRequiredSemantic(t *testing.T) {
	src := readShared(t, "tokens.css")
	light := extractTheme(t, src, ":root")
	dark := extractTheme(t, src, `[data-theme="dark"]`)

	colorTokens := []string{
		"--bg", "--surface", "--border",
		"--text", "--text-muted",
		"--primary", "--primary-hover",
		"--success", "--danger", "--warning", "--info",
		// The substrate ramp: the themes share no value, so a step missing
		// from the dark block renders a light hairline over a near-black
		// panel, a hard white rule that does not look like a missing token.
		"--sub-1", "--sub-2", "--sub-3", "--sub-4", "--sub-5",
	}
	for _, tok := range colorTokens {
		if extractTokenValue(light, tok) == "" {
			t.Errorf("tokens.css :root missing %s", tok)
		}
		if extractTokenValue(dark, tok) == "" {
			t.Errorf("tokens.css [data-theme=dark] missing %s", tok)
		}
	}

	geometryTokens := []string{"--radius", "--shadow"}
	for _, tok := range geometryTokens {
		if extractTokenValue(light, tok) == "" {
			t.Errorf("tokens.css :root missing %s", tok)
		}
	}
}

// TestTokensCSSInfoDistinctFromPrimary holds --info and --primary to distinct
// colours in both themes, so an info callout never reads as a primary CTA.
// It pins the rule "they must differ" rather than the specific hexes.
func TestTokensCSSInfoDistinctFromPrimary(t *testing.T) {
	src := readShared(t, "tokens.css")
	light := extractTheme(t, src, ":root")
	dark := extractTheme(t, src, `[data-theme="dark"]`)
	for label, block := range map[string]string{"light": light, "dark": dark} {
		primary := extractTokenValue(block, "--primary")
		info := extractTokenValue(block, "--info")
		if primary == "" || info == "" {
			t.Errorf("%s theme missing --primary (%q) or --info (%q)", label, primary, info)
			continue
		}
		if strings.EqualFold(primary, info) {
			t.Errorf("%s theme: --info (%s) must differ from --primary (%s)", label, info, primary)
		}
	}
}

func cssDeclaresClass(src, class string) bool {
	// Any occurrence of `.<class>` followed by a selector terminator (space,
	// comma, brace, newline) counts. Permissive on purpose — we only need
	// to know the class is REACHABLE; the specific cascade isn't what the
	// drift test asserts.
	re := regexp.MustCompile(`\.` + regexp.QuoteMeta(class) + `[\s,{]`)
	return re.MatchString(src)
}

func extractTheme(t *testing.T, src, selector string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(selector) + `\s*\{(.*?)\}`)
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("could not find selector %q block in tokens.css", selector)
	}
	return m[1]
}

func extractTokenValue(block, name string) string {
	re := regexp.MustCompile(regexp.QuoteMeta(name) + `:\s*([^;]+);`)
	m := re.FindStringSubmatch(block)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func readShared(t *testing.T, name string) string {
	t.Helper()
	body, err := fs.ReadFile(Files, name)
	if err != nil {
		t.Fatalf("read embedded %s: %v", name, err)
	}
	return string(body)
}

// TestSourcingBadgeIsQueuedsAlias: `sourcing` has no badge of its own. It
// left the order ladder, and an old history row that still says it renders as
// the wait it was: .badge-sourcing is a selector in .badge-queued's rule, in
// both themes, for one release, and is deleted with the alias.
func TestSourcingBadgeIsQueuedsAlias(t *testing.T) {
	src := readShared(t, "status-classes.css")
	for _, pair := range []string{
		".badge-queued,\n.badge-sourcing ",
		"[data-theme=\"dark\"] .badge-queued,\n[data-theme=\"dark\"] .badge-sourcing ",
	} {
		if !strings.Contains(src, pair) {
			t.Errorf("status-classes.css: .badge-sourcing is not an alias in queued's rule (want %q)", pair)
		}
	}
	if n := strings.Count(src, ".badge-sourcing"); n != 3 {
		t.Errorf(".badge-sourcing appears %d times, want 3 (the note and the two aliases): a rule of its own is a second colour for a status that has none", n)
	}
}
