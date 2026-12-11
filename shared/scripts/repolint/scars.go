package main

import (
	"fmt"
	"sort"
	"strings"
)

// scarsPage is the one record page under docs/: the incidents no test holds yet.
const scarsPage = "docs/scars.md"

// scarEntry is one `### <id>` entry of the scars page.
type scarEntry struct {
	line, lines int
	pinned      bool // it names its PIN: test or says it owes one
}

// readScars reads the page's entries; a heading inside a fenced block is the
// page showing the form, not an entry.
func readScars(data []byte) (map[string]*scarEntry, []Finding) {
	out := map[string]*scarEntry{}
	var bad []Finding
	var cur *scarEntry
	fenced := false
	eachLine(data, func(n int, raw []byte) {
		l := strings.TrimSpace(string(raw))
		if strings.HasPrefix(l, "```") {
			fenced = !fenced
			return
		}
		switch {
		case fenced:
		case strings.HasPrefix(l, "#"):
			cur = nil
			id, ok := strings.CutPrefix(l, "### ")
			if !ok {
				return
			}
			id = strings.TrimSpace(id)
			switch {
			case !scarIDRe.MatchString(id):
				bad = append(bad, Finding{File: scarsPage, Line: n, Why: "`" + id + "` is no scar id: lowercase words joined by hyphens, at least two"})
			case out[id] != nil:
				bad = append(bad, Finding{File: scarsPage, Line: n, Why: fmt.Sprintf("%s again (first on line %d)", id, out[id].line)})
			default:
				cur = &scarEntry{line: n}
				out[id] = cur
			}
		case cur != nil && l != "":
			cur.lines++
			cur.pinned = cur.pinned || pinMarkRe.MatchString(l) || strings.Contains(l, "Owes a test:")
		}
	})
	return out, bad
}

// scarsResult holds every cite to an entry and every entry to its form and
// to a cite, tree-wide: the form is new, so nothing predates it.
func scarsResult(t *tree, scans map[string]*scan) result {
	var fs []Finding
	for p, s := range scans {
		for _, h := range s.hits[ruleScars] {
			fs = append(fs, Finding{File: p, Line: h.line, Why: h.why})
		}
	}
	data, ok := fileData(t, scarsPage)
	if !ok {
		return result{append(fs, Finding{File: scarsPage, Why: "the scars page is not in the tree, so no cite can resolve"}), ""}
	}
	entries, bad := readScars(data)
	fs = append(fs, bad...)
	cited := map[string]bool{}
	var cites []scarCite
	for _, s := range scans {
		cites = append(cites, s.cites...)
	}
	sort.Slice(cites, func(i, j int) bool {
		return cites[i].file < cites[j].file || cites[i].file == cites[j].file && cites[i].line < cites[j].line
	})
	for _, c := range cites {
		cited[c.id] = true
		if entries[c.id] == nil {
			fs = append(fs, Finding{File: c.file, Line: c.line, Why: "Scar: " + c.id + " names no `### " + c.id + "` entry in " + scarsPage})
		}
	}
	for id, e := range entries {
		switch {
		case e.lines > scarLines:
			fs = append(fs, Finding{File: scarsPage, Line: e.line, Why: fmt.Sprintf("%s is %d lines, past %d", id, e.lines, scarLines)})
		case !e.pinned:
			fs = append(fs, Finding{File: scarsPage, Line: e.line, Why: id + " names no `PIN: Test...` and does not say `Owes a test:`"})
		}
		if !cited[id] {
			fs = append(fs, Finding{File: scarsPage, Line: e.line, Why: id + " is cited by no `Scar: " + id + "` line in the code, so nothing reads it"})
		}
	}
	return result{fs, fmt.Sprintf("%d entries in %s, each in form and cited; %d cites, each resolved", len(entries), scarsPage, len(cites))}
}
