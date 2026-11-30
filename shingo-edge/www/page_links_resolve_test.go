package www

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"shingoedge/internal/testdb"
)

// page_links_resolve_test.go — every page URL the front-end navigates to is a
// route the router has. The scan is over the source (static/**/*.js and
// templates/**/*.html), not a served page as static_assets_served_test.go
// reads: a link built by concatenation in JS is in nobody's HTML. It asks
// chi's Match, not a GET, because a GET cannot tell "no such route" from "no
// such station".

// pageLinkRe reads navigation targets out of source: href=, action= (a form
// can 404 as a link can), window.open(, location.href/assign/replace and
// window.location =. The capture stops at a quote, so a JS concatenation
// yields its literal prefix ("/operator/station/"). The trailing \s* sits
// outside the alternation so every form tolerates a space after = (the
// "location.href member" case of TestPageLinkRe_ReadsEveryNavigationForm).
var pageLinkRe = regexp.MustCompile(
	`(?:href=|action=|window\.open\(|location\.(?:href|assign|replace)\s*[=(]|window\.location\s*=)\s*["']?(/[^"'` + "`" + `\s>]*)`)

// TestPageLinkRe_ReadsEveryNavigationForm pins the scan itself on fixed
// input, because the route test cannot: the tree's window.location and
// action= targets are also reached by an href elsewhere, so every form after
// href= could stop matching and the route check stay green. The data-action
// negative holds the leading-slash capture that keeps data-action="handler"
// (which contains `action="`) out of the scan.
func TestPageLinkRe_ReadsEveryNavigationForm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		form string
		src  string
		want string
	}{
		{"href double-quoted", `<a href="/orders">`, "/orders"},
		{"href single-quoted", `<a href='/orders'>`, "/orders"},
		{"href JS concatenation", `'<a href="/operator/station/' + st.id + '">'`, "/operator/station/"},
		{"form action", `<form method="post" action="/login">`, "/login"},
		{"window.location assignment", `window.location = '/orders';`, "/orders"},
		{"window.location no spaces", `window.location='/orders';`, "/orders"},
		{"location.href member", `location.href = "/production";`, "/production"},
		{"location.assign", `location.assign('/config');`, "/config"},
		{"location.replace", `location.replace('/login');`, "/login"},
		{"window.open", `window.open('/diagnostics');`, "/diagnostics"},
	} {
		t.Run(tc.form, func(t *testing.T) {
			m := pageLinkRe.FindStringSubmatch(tc.src)
			if m == nil {
				t.Fatalf("%s: no match in %q — this navigation form is invisible to the scan", tc.form, tc.src)
			}
			if got := normalizeLinkPath(m[1]); got != tc.want {
				t.Errorf("%s: got %q, want %q", tc.form, got, tc.want)
			}
		})
	}

	// data-action handler names are not paths and must not be scanned as one.
	for _, src := range []string{
		`<button data-action="cancelProcessChangeover">`,
		`<select data-action-change="navigateToProcess">`,
	} {
		if m := pageLinkRe.FindStringSubmatch(src); m != nil {
			t.Errorf("data-action false positive: %q captured %q", src, m[1])
		}
	}
}

// TestPageLinks_EveryLinkTheFrontEndNamesHasARoute: every navigation target
// pageLinkRe finds in the source is a route chi matches.
//
// Scar: processes-desktop.js built each station row's Open link as
// /operator?station=<id>, a route that never existed (the display is
// /operator/station/{id}); every row answered 404 at Hopkinsville, and the
// page rendered clean. It was the second such link: a scan of served HTML
// cannot see a link built in JS.
func TestPageLinks_EveryLinkTheFrontEndNamesHasARoute(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, router := realFlowRouter(t, db)

	found := map[string][]string{} // normalized path -> source files naming it
	for _, root := range []string{"static", "templates"} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".js") && !strings.HasSuffix(name, ".html") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range pageLinkRe.FindAllStringSubmatch(string(src), -1) {
				p := normalizeLinkPath(m[1])
				if p == "" {
					continue
				}
				if src := filepath.ToSlash(path); !slices.Contains(found[p], src) {
					found[p] = append(found[p], src)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	if len(found) == 0 {
		t.Fatal("no page links found at all — either the tree moved or the pattern has drifted, " +
			"and this test would pass on both")
	}

	paths := make([]string, 0, len(found))
	for p := range found {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		if routeExists(router, p) {
			continue
		}
		t.Errorf("%s is linked from %s but no route answers it — the link 404s for whoever clicks it",
			p, strings.Join(found[p], ", "))
	}
	if !t.Failed() {
		t.Logf("%d distinct page links, all routed", len(paths))
	}
}

// normalizeLinkPath reduces a captured target to something chi can be asked
// about, and returns "" for the ones this test does not own.
func normalizeLinkPath(raw string) string {
	p := raw
	// A Go template beyond this point is conditional markup as often as it is a
	// path segment ("/processes{{if .X}}?…"), so the literal prefix is the only
	// part that can be checked without guessing which.
	if i := strings.Index(p, "{{"); i >= 0 {
		p = p[:i]
	}
	// chi matches on path; the query string is not part of the route.
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if i := strings.IndexByte(p, '#'); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimRight(p, "+ ")
	// Protocol-relative ("//host/…") is an external target, not a route here.
	if strings.HasPrefix(p, "//") {
		return ""
	}
	// Assets are static_assets_served_test.go's, and it checks more than routing.
	if strings.HasPrefix(p, "/static/") {
		return ""
	}
	if p == "" || p[0] != '/' {
		return ""
	}
	return p
}

// routeExists asks whether any registered route answers this path. A captured
// prefix is tried with a placeholder segment too: concatenation
// ("/operator/station/" + id) and template truncation both leave a prefix whose
// real route takes a parameter, and neither is a finding.
func routeExists(router *chi.Mux, p string) bool {
	candidates := []string{p}
	if strings.HasSuffix(p, "/") {
		candidates = append(candidates, p+"1")
	} else {
		candidates = append(candidates, p+"/1")
	}
	for _, c := range candidates {
		if router.Match(chi.NewRouteContext(), "GET", c) {
			return true
		}
	}
	return false
}
