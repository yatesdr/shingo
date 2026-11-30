package www

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// classic_script_globals_test.go — two classic scripts on one page share one
// global scope: the second to declare a top-level const or let throws on
// evaluation, before the line that sets its window global, and a redeclared
// top-level function silently replaces the first. The scan reads column-0
// declarations, where this repo writes every top-level name, so it needs no
// tokenizer and avoids string, comment and regex traps; a minified vendor
// file such as htmx (an IIFE) yields nothing, rightly.

var (
	classicTag   = regexp.MustCompile(`<script\s+src="\{\{\s*assetURL\s+"(/static/[^"?]+)"`) // the tag is {{assetURL "…"}}
	moduleTag    = regexp.MustCompile(`<script\s+type="module"`)
	templateCall = regexp.MustCompile(`{{template "(\w+)" \.}}`)
	topLevelDecl = regexp.MustCompile(`(?m)^(?:const|let|class|function)\s+([A-Za-z_$][\w$]*)`)
)

// scriptsOn returns the classic /static scripts a template puts on a page, in
// load order, following one level of {{template "x" .}} so header.html's tags
// count as being on every page that draws it.
func scriptsOn(t *testing.T, name string, depth int) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("templates", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := templateCall.FindStringSubmatch(line); m != nil && depth > 0 {
			if _, err := os.Stat(filepath.Join("templates", m[1]+".html")); err == nil {
				out = append(out, scriptsOn(t, m[1]+".html", depth-1)...)
			}
			continue
		}
		if moduleTag.MatchString(line) {
			continue
		}
		if m := classicTag.FindStringSubmatch(line); m != nil {
			out = append(out, strings.TrimPrefix(m[1], "/static/"))
		}
	}
	return out
}

// TestClassicScriptsDoNotCollideOnAPageGlobal: no two classic scripts on one
// page declare the same top-level name.
//
// Scar: processes.html loaded composer-model.js and desktop-bodies.js, both
// ending `const api = {...}`, so the second threw before it set
// window.DesktopBodies. The page rendered; every write button on Processes
// threw, and the shots harness, which never clicks, photographed it happily.
func TestClassicScriptsDoNotCollideOnAPageGlobal(t *testing.T) {
	t.Parallel()
	pages, err := filepath.Glob(filepath.Join("templates", "*.html"))
	testutil.MustNoErr(t, err, "glob templates")
	// What each file declares at its top level, read once.
	declares := map[string][]string{}
	declaredBy := func(rel string) []string {
		if got, ok := declares[rel]; ok {
			return got
		}
		raw, err := os.ReadFile(filepath.Join("static", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("a template names /static/%s and the tree has no such file: %v", rel, err)
		}
		var names []string
		for _, m := range topLevelDecl.FindAllStringSubmatch(string(raw), -1) {
			names = append(names, m[1])
		}
		declares[rel] = names
		return names
	}

	checked := 0
	for _, page := range pages {
		name := filepath.Base(page)
		if name == "header.html" || name == "footer.html" {
			continue // counted through the pages that draw them
		}
		scripts := scriptsOn(t, name, 2)
		if len(scripts) < 2 {
			continue
		}
		checked++
		owner := map[string]string{}
		for _, rel := range scripts {
			for _, decl := range declaredBy(rel) {
				if first, clash := owner[decl]; clash && first != rel {
					t.Errorf("%s loads %s and %s, and both declare %q at the top level.\n"+
						"  Classic scripts share ONE global lexical scope: the second file throws on\n"+
						"  evaluation (const/let/class) or silently replaces the first (function), and\n"+
						"  everything after that line in it never runs. Put the declaration inside a\n"+
						"  function scope, or load the file as a module.",
						name, first, rel, decl)
					continue
				}
				owner[decl] = rel
			}
		}
		names := make([]string, 0, len(owner))
		for n := range owner {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Logf("%s: %d classic scripts, %d top-level names, no collision", name, len(scripts), len(names))
	}
	if checked == 0 {
		t.Fatal("no page was found loading two classic scripts — the scan found nothing to check, " +
			"which means the tag pattern has drifted, not that the risk is gone")
	}
}
