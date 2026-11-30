package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"regexp"
	"sort"
	"strings"
)

// The comment rules read docs/ground-rules.md's "Comments and scars". This file
// says what each finds in one file; commentlists.go says which files each holds.
const (
	ruleLength = "comment-length"
	ruleDates  = "comment-dates"
	ruleRefs   = "comment-outside-refs"
	rulePlace  = "doc-placement"
	rulePins   = "pin-claims"
	ruleScars  = "scars"
)

// ratcheted are the rules held tree-wide, a file at the base to the count it
// had there; the others hold only the files commentlists.go names.
var ratcheted = map[string]bool{ruleDates: true, ruleRefs: true}

// Caps on a comment's counted lines, outside and inside a function body.
const (
	capOutside = 10
	capInside  = 5
	scarLines  = 6 // a Scar: story paragraph, and a docs/scars.md entry
)

var (
	// textRe finds, in one pass, a date (a year and month, with or without the
	// day) and what a reader of the repo cannot open. A sha is a hex word with
	// a digit and a letter; Go's reference date shows a layout, and is not read.
	textRe = regexp.MustCompile(`\b(19|20)\d\d-(0[1-9]|1[0-2])(-(0[1-9]|[12]\d|3[01]))?\b|` +
		`§|\b[Bb]rief [A-Z][0-9]?\b|\b[Rr]ound[- ]?[0-9]+\b|\b[Rr]ulings?\b|\b[Dd]ockets?\b|\bR[0-9]{2,3}\b|` +
		`\b(BRIEF|PROMPT|PLAN|DESIGN|REVIEW|SYNTH|FINDINGS|REPORT|STOPS|DECISIONS|RULINGS|HANDOFF|EVIDENCE|INCIDENT|RUNBOOK|NOTES|SKETCH|POSTMORTEM|LANE-RULES|LEAD-NOTES)-[A-Za-z0-9]|` +
		`\b[0-9a-f]{7,40}\b`)
	dateOnly = regexp.MustCompile(`^(19|20)\d\d-\d\d(-\d\d)?$`)
	shaOnly  = regexp.MustCompile(`^[0-9a-f]+$`)
	goRef    = map[string]bool{"2006-01-02": true, "2006-01": true}
	// textCue is a byte every textRe match holds one of, or a word it holds.
	textCue = []string{"rief", "uling", "ocket"}

	generatedRe = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

	// pinMarkRe is a pin testcite reads; badPinRe is one it does not.
	pinMarkRe = regexp.MustCompile(`PIN:\s*(Test|Fuzz|Benchmark)[A-Z]`)
	badPinRe  = regexp.MustCompile(`\b(Pin|pin):`)
	// claimRe is "pinned" or "pins" said of a test, not of a part or a home.
	claimRe = regexp.MustCompile(`\b[Pp]inned(\s+(by|against|in|at|on|there|here)\b|[.;:,)]|$)|\b(test|tests|golden|goldens|guard|vectors|it|that|which|this|Test\w+)\s+pins\b`)

	scarIDRe    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+$`)
	directiveRe = regexp.MustCompile(`^//(line |extern |export |nolint|[a-z0-9]+:[a-z0-9]|\s*\+build )`)
	identRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// hit is one thing a comment rule found. weight is what it adds to the file's
// count: lines past the cap for comment-length, 1 for the others.
type hit struct {
	line   int
	why    string
	weight int
	symbol string // the declaration a comment-length hit sits on or in
}

// scan is what the comment rules found in one file, and its scar cites.
type scan struct {
	hits  map[string][]hit
	cites []scarCite
}

// scarCite is one `Scar: <id>` line.
type scarCite struct {
	file, id string
	line     int
}

func (s *scan) add(rule string, h hit) {
	if s.hits == nil {
		s.hits = map[string][]hit{}
	}
	s.hits[rule] = append(s.hits[rule], h)
}

// count is a rule's total weight in the file.
func (s *scan) count(rule string) int {
	n := 0
	for _, h := range s.hits[rule] {
		n += h.weight
	}
	return n
}

// cline is one physical line of a comment: its number, and its text after the
// marker (// or the /* */ framing).
type cline struct {
	n         int
	text      string
	directive bool
}

// textRules adds the dates and outside references in one comment line.
func (s *scan) textRules(n int, text string) {
	if !strings.ContainsAny(text, "0123456789-§") && !containsAny(text, textCue) {
		return
	}
	for _, m := range textRe.FindAllStringIndex(text, -1) {
		w := text[m[0]:m[1]]
		switch {
		case dateOnly.MatchString(w):
			if !goRef[w] {
				s.add(ruleDates, hit{line: n, weight: 1, why: "a date (" + w + ") in a comment"})
			}
		case shaOnly.MatchString(w) && !(strings.ContainsAny(w, "0123456789") && strings.ContainsAny(w, "abcdef")):
		default:
			s.add(ruleRefs, hit{line: n, weight: 1, why: "`" + w + "` names what a reader of the repo cannot open"})
		}
	}
}

// containsAny reports whether s holds one of the words.
func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// goFile is one parsed Go file and what the rules need to know of its
// declarations.
type goFile struct {
	path   string
	fset   *token.FileSet
	af     *ast.File
	test   bool
	held   bool // every rule reads it, not the tree-wide ones alone
	bodies []body
	docSym map[*ast.CommentGroup]string // a group that documents a declaration -> its symbol
	isDoc  map[*ast.CommentGroup]bool   // a doc on a top-level declaration or a spec
	names  map[string]bool              // every name declared at top level, methods included
}

// body is one function body; test says the function is a top-level test.
type body struct {
	from, to token.Pos
	symbol   string
	test     bool
}

// scanGo reads one Go file's comments. A generated file has none to read. A
// file the rules do not hold is read for the tree-wide rules alone.
func scanGo(path string, src []byte, held bool) (*scan, error) {
	if !held && !bytes.Contains(src, []byte("Scar:")) {
		return scanGoText(path, src), nil
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	s := &scan{}
	if ast.IsGenerated(af) {
		return s, nil
	}
	g := &goFile{path: path, fset: fset, af: af, test: strings.HasSuffix(path, "_test.go"), held: held,
		docSym: map[*ast.CommentGroup]string{}, isDoc: map[*ast.CommentGroup]bool{}, names: map[string]bool{}}
	g.index()
	for _, cg := range af.Comments {
		g.group(s, cg)
	}
	if held {
		g.placement(s)
	}
	return s, nil
}

// scanGoText reads an unheld Go file's comments as tokens, for the tree-wide
// text rules: no tree is built. A generated file says so before its package.
func scanGoText(path string, src []byte) *scan {
	s := &scan{}
	f := token.NewFileSet().AddFile(path, -1, len(src))
	var sc scanner.Scanner
	sc.Init(f, src, nil, scanner.ScanComments)
	seenCode := false
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			return s
		}
		if tok != token.COMMENT {
			seenCode = true
			continue
		}
		if !seenCode && generatedRe.MatchString(strings.TrimRight(lit, "\r")) {
			return &scan{}
		}
		n := f.Line(pos)
		body := lit[2:]
		if strings.HasPrefix(lit, "/*") {
			body = strings.TrimSuffix(body, "*/")
		}
		for i, l := range strings.Split(body, "\n") {
			s.textRules(n+i, strings.TrimRight(l, "\r"))
		}
	}
}

// funcSymbol is Name, or Type.Name for a method.
func funcSymbol(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		return typeName(fd.Recv.List[0].Type) + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// specNames are the names one spec declares.
func specNames(sp ast.Spec) []string {
	switch s := sp.(type) {
	case *ast.TypeSpec:
		return []string{s.Name.Name}
	case *ast.ValueSpec:
		var out []string
		for _, n := range s.Names {
			out = append(out, n.Name)
		}
		return out
	}
	return nil
}

// index records the file's bodies, docs and declared names.
func (g *goFile) index() {
	for _, d := range g.af.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			sym := funcSymbol(x)
			g.names[x.Name.Name] = true
			if x.Doc != nil {
				g.docSym[x.Doc], g.isDoc[x.Doc] = sym, true
			}
			if x.Body != nil {
				isTest := g.test && x.Recv == nil && isTestFunc(x.Name.Name)
				g.bodies = append(g.bodies, body{x.Body.Lbrace, x.Body.Rbrace, sym, isTest})
			}
		case *ast.GenDecl:
			for i, sp := range x.Specs {
				ns := specNames(sp)
				for _, n := range ns {
					g.names[n] = true
				}
				if len(ns) == 0 {
					continue
				}
				if i == 0 && x.Doc != nil {
					g.docSym[x.Doc], g.isDoc[x.Doc] = ns[0], true
				}
				g.specDocs(sp, ns[0])
			}
		}
	}
}

// specDocs records a spec's own doc and line comment, and its fields'.
func (g *goFile) specDocs(sp ast.Spec, name string) {
	var doc, line *ast.CommentGroup
	switch s := sp.(type) {
	case *ast.TypeSpec:
		doc, line = s.Doc, s.Comment
		ast.Inspect(s.Type, func(n ast.Node) bool {
			if f, ok := n.(*ast.Field); ok {
				sym := name
				if len(f.Names) > 0 {
					sym = name + "." + f.Names[0].Name
				}
				for _, c := range []*ast.CommentGroup{f.Doc, f.Comment} {
					if c != nil {
						g.docSym[c] = sym
					}
				}
			}
			return true
		})
	case *ast.ValueSpec:
		doc, line = s.Doc, s.Comment
	}
	if doc != nil {
		g.docSym[doc], g.isDoc[doc] = name, true
	}
	if line != nil {
		g.docSym[line] = name
	}
}

// isTestFunc is a name go test runs: Test, Fuzz, Benchmark or Example.
func isTestFunc(n string) bool {
	for _, p := range []string{"Test", "Fuzz", "Benchmark", "Example"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// in is the body a comment group sits in, or nil.
func (g *goFile) in(cg *ast.CommentGroup) *body {
	for i := range g.bodies {
		if cg.Pos() > g.bodies[i].from && cg.End() < g.bodies[i].to {
			return &g.bodies[i]
		}
	}
	return nil
}

// symbolOf names a comment group's declaration: the one it documents or sits
// in, else the next one after it; "package" for the package doc.
func (g *goFile) symbolOf(cg *ast.CommentGroup) string {
	if s, ok := g.docSym[cg]; ok {
		return s
	}
	if b := g.in(cg); b != nil {
		return b.symbol
	}
	if cg == g.af.Doc {
		return "package"
	}
	for _, d := range g.af.Decls {
		if d.End() < cg.Pos() {
			continue
		}
		switch x := d.(type) {
		case *ast.FuncDecl:
			return funcSymbol(x)
		case *ast.GenDecl:
			for _, sp := range x.Specs {
				if ns := specNames(sp); len(ns) > 0 && (sp.End() >= cg.Pos() || sp == x.Specs[len(x.Specs)-1]) {
					return ns[0]
				}
			}
			return x.Tok.String()
		}
	}
	return "-"
}

// lines splits a group into its physical lines.
func (g *goFile) lines(cg *ast.CommentGroup) []cline {
	var out []cline
	for _, c := range cg.List {
		n := g.fset.Position(c.Slash).Line
		if strings.HasPrefix(c.Text, "//") {
			out = append(out, cline{n, strings.TrimRight(c.Text[2:], "\r"), directiveRe.MatchString(c.Text)})
			continue
		}
		body := strings.TrimSuffix(strings.TrimPrefix(c.Text, "/*"), "*/")
		for i, l := range strings.Split(body, "\n") {
			out = append(out, cline{n + i, strings.TrimRight(l, "\r"), false})
		}
	}
	return out
}

// group runs every per-comment rule over one group.
func (g *goFile) group(s *scan, cg *ast.CommentGroup) {
	ls := g.lines(cg)
	for _, l := range ls {
		s.textRules(l.n, l.text)
		if g.held && badPinRe.MatchString(l.text) {
			s.add(rulePins, hit{line: l.n, weight: 1, why: "`Pin:` or `pin:` is not read as a pin: testcite reads `PIN:`"})
		}
	}
	story := g.scars(s, cg, ls)
	if g.held {
		g.length(s, cg, ls, story)
		g.claims(s, cg, ls)
	}
}

// paragraphs splits lines at blank comment lines; each is a [from, to) range.
func paragraphs(ls []cline) [][2]int {
	var out [][2]int
	from := -1
	for i, l := range ls {
		blank := strings.TrimSpace(l.text) == ""
		switch {
		case !blank && from < 0:
			from = i
		case blank && from >= 0:
			out = append(out, [2]int{from, i})
			from = -1
		}
	}
	if from >= 0 {
		out = append(out, [2]int{from, len(ls)})
	}
	return out
}

// indented is a code block, table, formula or list line as gofmt sets one: a
// tab, or three spaces, after the marker.
func indented(text string) bool {
	return strings.HasPrefix(text, "\t") || strings.HasPrefix(text, "   ")
}

// length counts a group's lines against its cap. Not counted: directives,
// indented lines, a line holding PIN: and the rest of its paragraph, a
// Deprecated: paragraph, and story (a test doc's one Scar: paragraph).
func (g *goFile) length(s *scan, cg *ast.CommentGroup, ls []cline, story [2]int) {
	skip := make([]bool, len(ls))
	for i := story[0]; i < story[1]; i++ {
		skip[i] = true
	}
	for _, p := range paragraphs(ls) {
		dep := strings.HasPrefix(strings.TrimSpace(ls[p[0]].text), "Deprecated:")
		pin := false
		for i := p[0]; i < p[1]; i++ {
			pin = pin || strings.Contains(ls[i].text, "PIN:")
			skip[i] = skip[i] || dep || pin
		}
	}
	n := 0
	for i, l := range ls {
		if !skip[i] && !l.directive && !indented(l.text) {
			n++
		}
	}
	limit, where := capOutside, "outside"
	if g.in(cg) != nil {
		limit, where = capInside, "inside"
	}
	if n > limit {
		sym := g.symbolOf(cg)
		s.add(ruleLength, hit{line: ls[0].n, weight: n - limit, symbol: sym,
			why: fmt.Sprintf("%d comment lines on %s, past the cap of %d %s a function body", n, sym, limit, where)})
	}
}

// claims finds "pinned" said of a test in a group that names no PIN: test.
// A test's own doc and body are exempt: there the test is the pin.
func (g *goFile) claims(s *scan, cg *ast.CommentGroup, ls []cline) {
	if b := g.in(cg); b != nil && b.test {
		return
	}
	if g.test && g.isDoc[cg] && isTestFunc(g.docSym[cg]) {
		return
	}
	var text strings.Builder
	var starts []int
	for _, l := range ls {
		starts = append(starts, text.Len())
		text.WriteString(strings.TrimSpace(l.text) + " ")
	}
	joined := strings.TrimSpace(text.String())
	if pinMarkRe.MatchString(joined) {
		return
	}
	for _, m := range claimRe.FindAllStringIndex(joined, -1) {
		i := sort.SearchInts(starts, m[0]+1) - 1
		s.add(rulePins, hit{line: ls[i].n, weight: 1,
			why: "`" + strings.TrimSpace(joined[m[0]:m[1]]) + "` claims a pin and the comment names no `PIN: Test...`"})
	}
}

// scars reads the group's Scar: lines. A cite is a line that is exactly
// `Scar: <id>`; a story is a paragraph that opens with Scar: and prose, in a
// test file's doc. It returns the one story's range.
func (g *goFile) scars(s *scan, cg *ast.CommentGroup, ls []cline) [2]int {
	opens := map[int]int{} // a paragraph's first line -> its end
	for _, p := range paragraphs(ls) {
		opens[p[0]] = p[1]
	}
	var story [2]int
	stories := 0
	for i, l := range ls {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l.text), "Scar:")
		if !ok {
			continue
		}
		end, first := opens[i]
		id := strings.TrimSpace(rest)
		switch {
		case scarIDRe.MatchString(id):
			s.cites = append(s.cites, scarCite{g.path, id, l.n})
		case !g.test || !g.isDoc[cg] || !first:
			s.add(ruleScars, hit{line: l.n, weight: 1,
				why: "a `Scar:` line that is not `Scar: <id>`: a story is one paragraph in the doc of the test that pins it"})
		case stories > 0:
			s.add(ruleScars, hit{line: l.n, weight: 1, why: "a second `Scar:` paragraph in one doc"})
		case end-i > scarLines:
			s.add(ruleScars, hit{line: l.n, weight: 1,
				why: fmt.Sprintf("a `Scar:` paragraph of %d lines, past %d", end-i, scarLines)})
			stories++
		default:
			story = [2]int{i, end}
			stories++
		}
	}
	return story
}

// placement finds a doc whose first word is another declaration of the file.
// A parenthesized group's doc is a phrase, not a name, and is not read; nor
// is the doc of a blank name, which states what the line asserts.
func (g *goFile) placement(s *scan) {
	check := func(doc *ast.CommentGroup, own []string, sym string) {
		if doc == nil || sym == "_" {
			return
		}
		w := firstWord(doc.Text())
		if !identRe.MatchString(w) || !g.names[w] {
			return
		}
		for _, o := range own {
			if o == w {
				return
			}
		}
		s.add(rulePlace, hit{line: g.fset.Position(doc.Pos()).Line, weight: 1,
			why: "the doc on " + sym + " begins with " + w + ", which this file declares too"})
	}
	for _, d := range g.af.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			check(x.Doc, []string{x.Name.Name}, funcSymbol(x))
		case *ast.GenDecl:
			var all []string
			for _, sp := range x.Specs {
				ns := specNames(sp)
				all = append(all, ns...)
				switch y := sp.(type) {
				case *ast.TypeSpec:
					check(y.Doc, ns, ns[0])
				case *ast.ValueSpec:
					check(y.Doc, ns, ns[0])
				}
			}
			if len(all) > 0 && !x.Lparen.IsValid() {
				check(x.Doc, all, all[0])
			}
		}
	}
}

// firstWord is a doc's first word as a name: the part after a dot, without
// a pointer, a possessive or trailing punctuation.
func firstWord(text string) string {
	fs := strings.Fields(text)
	if len(fs) == 0 {
		return ""
	}
	w := strings.TrimLeft(fs[0], "(*")
	w = strings.TrimSuffix(strings.TrimRight(w, ".,:;)"), "'s")
	if i := strings.LastIndexByte(w, '.'); i >= 0 {
		w = w[i+1:]
	}
	return strings.TrimRight(w, ")")
}

// scanJS reads a JavaScript file's full-line comments: // lines and the lines
// of a /* */ block. A comment after code on its line is not read.
func scanJS(path string, src []byte) *scan {
	s := &scan{}
	inBlock := false
	eachLine(src, func(n int, raw []byte) {
		l := strings.TrimSpace(string(raw))
		text, isComment := "", inBlock
		switch {
		case inBlock:
			text = l
			inBlock = !strings.Contains(l, "*/")
		case strings.HasPrefix(l, "//"):
			text, isComment = l[2:], true
		case strings.HasPrefix(l, "/*"):
			text, isComment = l[2:], true
			inBlock = !strings.Contains(l[2:], "*/")
		}
		if !isComment {
			return
		}
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text), "*"), "*/"))
		s.textRules(n, text)
		if id, ok := strings.CutPrefix(text, "Scar:"); ok && scarIDRe.MatchString(strings.TrimSpace(id)) {
			s.cites = append(s.cites, scarCite{path, strings.TrimSpace(id), n})
		}
	})
	return s
}
