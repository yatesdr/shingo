package www

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// css_dead_token_test.go — var() chains no stylesheet declares, and the
// --os-* tokens a file both surfaces load cannot lean on alone.

var (
	cssDeclRe = regexp.MustCompile(`(--[A-Za-z0-9_-]+)\s*:`)
	cssVarRe  = regexp.MustCompile(`var\(\s*(--[A-Za-z0-9_-]+)\s*(,)?`)
	// setProperty('--x', …) — a token declared at runtime rather than in a rule.
	cssSetPropRe = regexp.MustCompile(`setProperty\(\s*.(--[A-Za-z0-9_-]+)`)
)

// cssRoots are the stylesheets this repo ships, plus the templates, which
// declare tokens inline in a <style> block here and there.
var cssRoots = []string{
	filepath.Join("..", "..", "shared"),
	filepath.Join("..", "..", "shingo-edge", "www", "static"),
	filepath.Join("..", "..", "shingo-edge", "www", "templates"),
	filepath.Join("..", "..", "shingo-core", "www", "static"),
	filepath.Join("..", "..", "shingo-core", "www", "templates"),
}

func cssFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, root := range cssRoots {
		err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(p))
			if ext != ".css" && ext != ".html" && ext != ".js" {
				return nil
			}
			if strings.Contains(filepath.ToSlash(p), "/vendor/") || strings.HasSuffix(p, ".min.css") ||
				strings.HasSuffix(p, ".min.js") || strings.HasSuffix(p, ".test.js") {
				return nil
			}
			out = append(out, p)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if len(out) == 0 {
		t.Fatal("found no stylesheets at all — the walk has drifted and this test is a no-op")
	}
	return out
}

// chainsOf splits one declaration into its var() chains. `var(--a, var(--b))`
// is one chain [--a --b]; two unrelated var() on one line are two chains.
//
// A chain is REPORTABLE only when it can fail to resolve, which means its
// innermost var() has no fallback at all. `var(--a, 8px)` and
// `var(--a, var(--b, #fff))` always resolve, whatever is declared.
func chainsOf(decl string) [][]string {
	var out [][]string
	idx := cssVarRe.FindAllStringSubmatchIndex(decl, -1)
	consumed := map[int]bool{}
	for i, m := range idx {
		if consumed[i] {
			continue
		}
		chain := []string{decl[m[2]:m[3]]}
		last := m
		end := m[1]
		// Follow the fallback while it is itself a var(): the next match must
		// start immediately, with only whitespace between.
		for j := i + 1; j < len(idx); j++ {
			if last[4] == -1 || strings.TrimSpace(decl[end:idx[j][0]]) != "" {
				break
			}
			consumed[j] = true
			chain = append(chain, decl[idx[j][2]:idx[j][3]])
			last = idx[j]
			end = idx[j][1]
		}
		// The innermost var() carries a comma, so its fallback is a literal
		// (anything that was another var() was consumed into the chain above).
		// A literal always resolves.
		if last[4] != -1 {
			continue
		}
		out = append(out, chain)
	}
	return out
}

// knownDead is old debt the guard passes by name, so it stays live over
// everything else: chains whose innermost token was never declared, each a
// rename nobody finished. Deleting a name makes the guard demand its fix.
var knownDead = map[string]string{
	"--warn-border":   "shingo-core/www/static/style.css — the warn/danger trio was never declared",
	"--warn-text":     "shingo-core/www/static/style.css",
	"--warn-bg":       "shingo-core/www/static/style.css",
	"--danger-border": "shingo-core/www/static/style.css",
	"--danger-text":   "shingo-core/www/static/style.css",
	"--danger-bg":     "shingo-core/www/static/style.css",
	"--mono":          "shingo-core/www/static/style.css — font stack, never declared",
	"--bg-card":       "shingo-edge/www/templates/manual-message.html — inline <style>",
	"--border-color":  "shingo-edge/www/templates/manual-message.html — inline <style>",
}

// TestSharedRendererNamesBothSurfacesTokens pins that a file both surfaces
// load (operator-flow.js, flow-picture.css) names no bare --os-* token: --os-*
// is declared in operator.css, so it passes the repo-wide scan, and the
// desktop never loads operator.css. Write var(--os-x, var(--shared-x)).
//
// Scar: eight inline styles operator-flow.js writes named only the station's
// token, so on the Processes page the in/out corner glyphs and both dock notes
// lost the teal and indigo that say which robot.
func TestSharedRendererNamesBothSurfacesTokens(t *testing.T) {
	t.Parallel()
	// Files the station and the desktop both load.
	shared := []string{
		filepath.Join("static", "operator-station", "operator-flow.js"),
		filepath.Join("static", "operator-station", "flow-picture.css"),
	}
	bare := regexp.MustCompile(`var\(\s*--os-[A-Za-z0-9_-]+\s*\)`)
	for _, f := range shared {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") || strings.HasPrefix(strings.TrimSpace(line), "*") {
				continue
			}
			for _, hit := range bare.FindAllString(line, -1) {
				t.Errorf("%s:%d  %s names only the station's token. Both surfaces draw this, and the desktop "+
					"never loads operator.css — write var(--os-x, var(--shared-x)).", f, i+1, hit)
			}
		}
	}
}

// TestBothSurfacesDeclareTheGlyphFilesTokens pins that operator.css and
// processes-desktop.css each declare every --os-* token composer-glyphs.css
// reads. The glyph file is the one drawing of the swap modes, not edited per
// surface, so it reads each token with a literal fallback and the surfaces
// declare the names: a literal fallback is one theme's answer, not a
// declaration.
//
// Scar: processes-desktop.css declared none, so the desktop drew every
// swap-mode glyph in the dark fallback, near-white on a white row in the light
// theme, and the shots missed it while they ran in headless Chrome's default.
func TestBothSurfacesDeclareTheGlyphFilesTokens(t *testing.T) {
	t.Parallel()
	glyphs := filepath.Join("static", "operator-station", "composer-glyphs.css")
	body, err := os.ReadFile(glyphs)
	if err != nil {
		t.Fatalf("read %s: %v", glyphs, err)
	}
	wanted := map[string]bool{}
	for _, m := range cssVarRe.FindAllStringSubmatch(string(body), -1) {
		if strings.HasPrefix(m[1], "--os-") {
			wanted[m[1]] = true
		}
	}
	if len(wanted) == 0 {
		t.Fatalf("%s names no --os-* token — this test would pass vacuously", glyphs)
	}
	for _, surface := range []string{
		filepath.Join("static", "operator-station", "operator.css"),
		filepath.Join("static", "css", "processes-desktop.css"),
	} {
		sheet, err := os.ReadFile(surface)
		if err != nil {
			t.Fatalf("read %s: %v", surface, err)
		}
		declared := map[string]bool{}
		for _, m := range cssDeclRe.FindAllStringSubmatch(string(sheet), -1) {
			declared[m[1]] = true
		}
		missing := make([]string, 0, len(wanted))
		for tok := range wanted {
			if !declared[tok] {
				missing = append(missing, tok)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			t.Errorf("%s loads composer-glyphs.css and declares none of %v.\n"+
				"  The glyph file's literal fallbacks are the DARK values, so this surface draws the "+
				"glyphs in a colour chosen for the other one.", surface, missing)
		}
	}
}

// TestNoCSSVarChainIsEntirelyUndeclared pins that no var() chain in the CSS
// and templates this repo ships has every branch undeclared: CSS drops such a
// declaration in silence at computed-value time, the property inherits, and
// the page looks plausible. A chain with one declared branch, or a literal
// fallback, resolves and passes; which surface loads which file is
// TestSharedRendererNamesBothSurfacesTokens's. knownDead is the old debt.
//
// Scar: a process's RUNNING word drew in body text, not green, from
// `color: var(--status-ok, var(--ok))`; neither token ever existed, and that
// stylesheet held sixteen such chains.
func TestNoCSSVarChainIsEntirelyUndeclared(t *testing.T) {
	t.Parallel()
	files := cssFiles(t)
	declared := map[string]bool{}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, m := range cssDeclRe.FindAllStringSubmatch(string(body), -1) {
			declared[m[1]] = true
		}
		// A property a page sets at runtime (style.setProperty, as the board
		// grid's columns are) is declared too, or the scan reads it as dead.
		for _, m := range cssSetPropRe.FindAllStringSubmatch(string(body), -1) {
			declared[m[1]] = true
		}
	}
	if len(declared) < 50 {
		t.Fatalf("only %d custom properties found across %d files — the declaration scanner has drifted and this test is a no-op", len(declared), len(files))
	}

	var dead []string
	for _, f := range files {
		if strings.EqualFold(filepath.Ext(f), ".js") {
			continue // JS is read for setProperty only; a var() inside it is a string
		}
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			if !strings.Contains(line, "var(") {
				continue
			}
			for _, chain := range chainsOf(line) {
				live := false
				for _, name := range chain {
					if declared[name] {
						live = true
						break
					}
				}
				if live {
					continue
				}
				if _, ok := knownDead[chain[len(chain)-1]]; ok {
					continue
				}
				dead = append(dead, fmt.Sprintf("%s:%d  var(%s) — no branch is declared anywhere", f, i+1, strings.Join(chain, ", ")))
			}
		}
	}
	sort.Strings(dead)
	if len(dead) > 0 {
		t.Errorf("%d var() chain(s) resolve to nothing. CSS drops the whole declaration in silence, so the page looks plausible and the rule does not apply.\n%s",
			len(dead), strings.Join(dead, "\n"))
	}
}
