// Package clockglobals audits page templates for the globals shared/clock.js
// needs before it renders a time: a full page whose scripts reach a clock
// function inlines window.PLANT_TZ and window.SHINGO_CLOCK. Without them
// clock.js does not fail; it falls back to the viewer's zone and clock, and
// every timestamp renders plausibly and wrongly. The audit lives in shared/
// because clock.js ships from here to both trees: one rule, run by Core's and
// the Edge's www tests.
//
// PIN: TestEveryClockPageCarriesGlobals
package clockglobals

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"shingo/shared"
)

// ClockFuncs are the clock.js exports that silently fall back when the globals
// are absent. Importing any of them makes a page subject to the rule.
var ClockFuncs = []string{
	"formatClock", "serverNow", "formatTime", "timeAgo", "formatDuration", "syncServerClock",
}

var (
	// anyFromRe follows the module graph: every `from '...'`, named or not.
	anyFromRe = regexp.MustCompile(`from\s+['"]([^'"]+)['"]`)
	// namedImportRe reads the names a module takes, which decide whether the
	// clock is in play (takesClockFunc).
	namedImportRe = regexp.MustCompile(`import\s*\{([^}]*)\}\s*from\s*['"]([^'"]+)['"]`)
	// srcRe reads a classic tag's URL, written plain or as the template's
	// {{assetURL "…"}}; inlineEntryRe reads a module entry, which is an
	// inline import after the page's import map, never a src.
	srcRe         = regexp.MustCompile(`<script[^>]*\ssrc="(?:\{\{\s*assetURL\s+"([^"]+)"\s*\}\}|([^"{]+))"`)
	inlineEntryRe = regexp.MustCompile(`(?s)<script\s+type="module"\s*>\s*import\s*['"]([^'"]+)['"]`)
)

// Result is one page that needs the globals and does not carry them.
type Result struct {
	Page   string
	Script string
}

// resolver maps a served URL path to the file behind it.
type resolver func(url string) (string, bool)

// newResolver splits /static/shared/* from /static/* the same way each tree's
// router serves them: the former comes from this module's embed, the latter
// from the caller's.
func newResolver(static fs.FS) resolver {
	return func(url string) (string, bool) {
		clean := strings.SplitN(url, "?", 2)[0]
		switch {
		case strings.HasPrefix(clean, "/static/shared/"):
			b, err := fs.ReadFile(shared.Files, strings.TrimPrefix(clean, "/static/shared/"))
			return string(b), err == nil
		case strings.HasPrefix(clean, "/static/"):
			b, err := fs.ReadFile(static, strings.TrimPrefix(clean, "/static/"))
			return string(b), err == nil
		}
		return "", false
	}
}

// resolveSpec turns an import specifier into a served path, relative to the
// file that imported it.
func resolveSpec(fromURL, spec string) string {
	if strings.HasPrefix(spec, "/") {
		return spec
	}
	dir := fromURL[:strings.LastIndex(fromURL, "/")+1]
	return dir + strings.TrimPrefix(spec, "./")
}

// takesClockFunc reports whether this source imports a clock function from
// shared/clock.js. It reads the import list: the `from '...'` tail alone
// cannot see the names, so a detector built on it would match nothing and
// every page would pass.
func takesClockFunc(src, fromURL string) bool {
	for _, m := range namedImportRe.FindAllStringSubmatch(src, -1) {
		if !strings.HasSuffix(resolveSpec(fromURL, m[2]), "/shared/clock.js") {
			continue
		}
		names := strings.FieldsFunc(m[1], func(r rune) bool {
			return r == ',' || unicode.IsSpace(r)
		})
		for _, name := range names {
			if slices.Contains(ClockFuncs, name) {
				return true
			}
		}
	}
	return false
}

// reachesClock walks a script and everything it imports, since a page's entry
// may reach a clock function only through a module it imports.
func reachesClock(res resolver, url string, seen map[string]bool) bool {
	clean := strings.SplitN(url, "?", 2)[0]
	if seen[clean] {
		return false
	}
	seen[clean] = true
	src, ok := res(clean)
	if !ok {
		return false
	}
	if takesClockFunc(src, clean) {
		return true
	}
	for _, m := range anyFromRe.FindAllStringSubmatch(src, -1) {
		if reachesClock(res, resolveSpec(clean, m[1]), seen) {
			return true
		}
	}
	return false
}

// carries reports whether a page body spells one of the accepted inclusions.
func carries(body string, markers []string) bool {
	for _, c := range markers {
		if strings.Contains(body, c) {
			return true
		}
	}
	return false
}

// Audit walks every full page in templates, follows the scripts it loads
// (including their transitive imports), and reports the pages that reach a
// clock function without carrying the globals.
//
// carriers are the substrings that count as carrying them; each tree spells
// its inclusion its own way. It returns the findings and the number of pages
// subject to the rule, which the caller should assert is non-zero: a resolver
// that matches nothing would let every page pass.
func Audit(templates, static fs.FS, carriers []string) ([]Result, int, error) {
	res := newResolver(static)
	pages, err := fs.Glob(templates, "templates/*.html")
	if err != nil {
		return nil, 0, fmt.Errorf("glob templates: %w", err)
	}

	var out []Result
	var subject int
	for _, page := range pages {
		raw, err := fs.ReadFile(templates, page)
		if err != nil {
			return nil, 0, fmt.Errorf("read %s: %w", page, err)
		}
		body := string(raw)

		// Only a FULL page owns a <head>. A fragment rendered inside one
		// inherits whatever that page carries.
		if !strings.Contains(body, "<html") {
			continue
		}

		var entries []string
		for _, m := range srcRe.FindAllStringSubmatch(body, -1) {
			entries = append(entries, m[1]+m[2])
		}
		for _, m := range inlineEntryRe.FindAllStringSubmatch(body, -1) {
			entries = append(entries, m[1])
		}
		var hit string
		for _, e := range entries {
			if reachesClock(res, e, map[string]bool{}) {
				hit = e
				break
			}
		}
		if hit == "" {
			continue
		}
		subject++
		if !carries(body, carriers) {
			out = append(out, Result{Page: page, Script: hit})
		}
	}
	return out, subject, nil
}

// Explain is the failure message both trees print, so the reason the rule
// exists travels with the failure rather than living only here.
func Explain(r Result) string {
	return fmt.Sprintf(
		"%s loads %s, which reads the plant clock, but the page carries no clock globals.\n"+
			"  Add {{template \"clock-globals\" .}} to its <head>.\n"+
			"  Without it shared/clock.js does not fail — it falls back to the VIEWER's timezone\n"+
			"  and the VIEWER's clock, so every timestamp on this page renders plausibly and\n"+
			"  wrongly. That is exactly how five pages shipped unnoticed.",
		r.Page, r.Script)
}
