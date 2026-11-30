package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"regexp"
	"strings"
	"sync"

	"shingo/shared/scripts/internal/docindex"
)

// --- comment-references ----------------------------------------------------
//
// A comment in a tracked .go, .js or .html file cites a symbol, never a line:
// any name.ext:NNN in one (docindex.LineCites, the pattern -docs reads) is a
// finding, whether or not that line exists. A line number drifts with every
// edit above it and nothing fails when it does; one that still resolves names
// whatever moved there. Read: Go comments as go/scanner yields them,
// JavaScript comments as jsComments finds them, and all of an HTML file. Go
// and JavaScript strings are not read: test data spells tool output as
// file:line. node_modules and vendor are not read.

// mayCite reports whether data holds a ".ext:N" anywhere, the cheap test that
// spares a file the lexer.
func mayCite(data []byte) bool {
	for i := 0; i+1 < len(data); i++ {
		k := bytes.IndexByte(data[i:], ':')
		if k < 0 {
			return false
		}
		i += k
		if i+1 >= len(data) || data[i+1] < '0' || data[i+1] > '9' {
			continue
		}
		j := i - 1
		for j >= 0 && i-j <= 5 && (data[j] >= 'a' && data[j] <= 'z' || data[j] >= '0' && data[j] <= '9') {
			j--
		}
		if j >= 0 && data[j] == '.' && i-j >= 3 {
			return true
		}
	}
	return false
}

// commentEnd is the end of the // or /* comment that starts at src[i].
func commentEnd(src []byte, i int) int {
	if src[i+1] == '*' {
		if k := bytes.Index(src[i+2:], []byte("*/")); k >= 0 {
			return i + 2 + k + 2
		}
		return len(src)
	}
	if k := bytes.IndexByte(src[i:], '\n'); k >= 0 {
		return i + k
	}
	return len(src)
}

// goComments is the byte span of every comment in a Go file.
func goComments(src []byte) [][2]int {
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(tf, src, func(token.Position, string) {}, scanner.ScanComments)
	var out [][2]int
	for {
		pos, tok, _ := s.Scan()
		if tok == token.EOF {
			return out
		}
		if tok == token.COMMENT {
			o := tf.Offset(pos)
			out = append(out, [2]int{o, commentEnd(src, o)})
		}
	}
}

// jsRegexAfter are the words after which a / starts a regular expression.
var jsRegexAfter = map[string]bool{"return": true, "typeof": true, "instanceof": true, "in": true, "of": true,
	"new": true, "delete": true, "void": true, "throw": true, "case": true, "do": true, "else": true,
	"yield": true, "await": true}

func jsWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// jsComments is the byte span of every comment in a JavaScript file. It is a
// lexer, not a parser: it skips strings and template literals (their ${}
// holes are code) and tells a regular expression from a division by the
// token before the slash.
func jsComments(src []byte) [][2]int {
	var out [][2]int
	var holes []int // the brace depth each open ${ closes at
	depth, i, n, regexOK := 0, 0, len(src), true
	template := func() { // from inside a template literal to its end or its next hole
		for i < n {
			switch {
			case src[i] == '\\':
				i++
			case src[i] == '`':
				i, regexOK = i+1, false
				return
			case src[i] == '$' && i+1 < n && src[i+1] == '{':
				holes = append(holes, depth)
				i, depth, regexOK = i+2, depth+1, true
				return
			}
			i++
		}
	}
	for i < n {
		c := src[i]
		switch {
		case c == '/' && i+1 < n && (src[i+1] == '/' || src[i+1] == '*'):
			e := commentEnd(src, i)
			out, i = append(out, [2]int{i, e}), e
		case c == '/' && regexOK:
			class := false
			for i++; i < n && src[i] != '\n'; i++ {
				if src[i] == '\\' {
					i++
				} else if src[i] == '[' || src[i] == ']' {
					class = src[i] == '['
				} else if src[i] == '/' && !class {
					break
				}
			}
			i, regexOK = i+1, false
		case c == '\'' || c == '"':
			for i++; i < n && src[i] != c && src[i] != '\n'; i++ {
				if src[i] == '\\' {
					i++
				}
			}
			i, regexOK = i+1, false
		case c == '`':
			i++
			template()
		case c == '{':
			i, depth, regexOK = i+1, depth+1, true
		case c == '}':
			i, depth, regexOK = i+1, depth-1, false
			if len(holes) > 0 && depth == holes[len(holes)-1] {
				holes = holes[:len(holes)-1]
				template()
			}
		case jsWordByte(c):
			j := i
			for j < n && jsWordByte(src[j]) {
				j++
			}
			i, regexOK = j, jsRegexAfter[string(src[i:j])]
		case c == ')' || c == ']':
			i, regexOK = i+1, false
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		default:
			i, regexOK = i+1, true
		}
	}
	return out
}

func commentReferences(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		p := "/" + f.path
		if f.data == nil || strings.Contains(p, "/node_modules/") || strings.Contains(p, "/vendor/") {
			continue
		}
		var spans [][2]int
		switch path.Ext(f.path) {
		case ".go":
			if mayCite(f.data) {
				spans = goComments(f.data)
			}
		case ".js":
			if mayCite(f.data) {
				spans = jsComments(f.data)
			}
		case ".html":
			spans = [][2]int{{0, len(f.data)}}
		default:
			continue
		}
		line, at := 1, 0
		for _, sp := range spans {
			line += bytes.Count(f.data[at:sp[0]], []byte{'\n'})
			for k, l := range strings.Split(string(f.data[sp[0]:sp[1]]), "\n") {
				seen := map[string]bool{}
				for _, c := range docindex.LineCites(l) {
					if !seen[c] {
						seen[c] = true
						fs = append(fs, Finding{File: f.path, Line: line + k,
							Why: fmt.Sprintf("cites %s -- cite the symbol that holds the claim, with its file, not a line", c)})
					}
				}
			}
			line, at = line+bytes.Count(f.data[sp[0]:sp[1]], []byte{'\n'}), sp[1]
		}
	}
	return result{fs, "no file:line citation in a .go, .js or .html comment"}
}

// --- expiry ----------------------------------------------------------------
//
// A scar may name its expiry as a symbol, in a Go comment of the five modules:
// EXPIRY: then "when", the symbol, "is gone" (the symbol may be backticked and
// the phrase may wrap). The run fails when nothing in the five modules declares
// that symbol any more, so the scar is retired in the same edit that deletes the
// symbol (docs/ground-rules.md: correct the scar in the same edit that changes the
// behaviour). No date-based expiry: a date fails the gate for a reason outside
// the diff.
//
// A SYMBOL is Name, pkg.Name, Type.Member, pkg.Type.Member or (*Type).Member,
// with an optional trailing (). Declared means, build tags ignored and test
// files included: Name is declared at top level, as a method, field or
// interface method anywhere; pkg.Name is a top-level declaration of a package
// of that name; Type.Member is a method, field or interface method of a type of
// that name. testdata and vendor trees are not read: Go builds neither.
//
// An EXPIRY line in any other form is prose, and is not read.
const ident = `[A-Za-z_][A-Za-z0-9_]*`

var expiryRe = regexp.MustCompile("EXPIRY:\\s*when\\s+`?((?:\\(\\*?" + ident + "(?:\\." + ident + ")?\\)|\\*?" + ident + ")(?:\\." +
	ident + "){0,2}(?:\\(\\))?)`?\\s+is\\s+gone\\b")

// pin is one EXPIRY-by-symbol marker.
type pin struct {
	file   string
	line   int
	symbol string
}

// decls is what the five modules declare.
type decls struct {
	any     map[string]bool            // every declared name
	top     map[string]map[string]bool // package name -> its top-level names
	members map[string]map[string]bool // type name -> its methods and fields
}

func (d *decls) add(m map[string]map[string]bool, k, name string) {
	if m[k] == nil {
		m[k] = map[string]bool{}
	}
	m[k][name] = true
	d.any[name] = true
}

// declares reports whether sym is declared, by the forms above.
func (d *decls) declares(sym string) bool {
	sym = strings.TrimSuffix(sym, "()")
	if strings.HasPrefix(sym, "(") { // (*T).M
		inner, rest, _ := strings.Cut(sym[1:], ")")
		sym = strings.TrimPrefix(inner, "*") + rest
	}
	parts := strings.Split(strings.TrimPrefix(sym, "*"), ".")
	switch len(parts) {
	case 1:
		return d.any[parts[0]]
	case 2:
		return d.top[parts[0]][parts[1]] || d.members[parts[0]][parts[1]]
	case 3:
		return d.top[parts[0]][parts[1]] && d.members[parts[1]][parts[2]]
	}
	return false
}

// typeName is the base name of a receiver or embedded type, or of a call's
// function (the identifier, or the selector's name, under any type arguments).
func typeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return typeName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.IndexExpr:
		return typeName(x.X)
	case *ast.IndexListExpr:
		return typeName(x.X)
	}
	return ""
}

// addFields records a struct's fields or an interface's methods as members of
// the type named owner; an embedded one is named by its type.
func (d *decls) addFields(owner string, fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, fd := range fl.List {
		if len(fd.Names) == 0 {
			if n := typeName(fd.Type); n != "" {
				d.add(d.members, owner, n)
			}
		}
		for _, n := range fd.Names {
			d.add(d.members, owner, n.Name)
		}
	}
}

// addFile records one parsed file's declarations.
func (d *decls) addFile(f *ast.File) {
	pkg := f.Name.Name
	for _, decl := range f.Decls {
		switch x := decl.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil || len(x.Recv.List) == 0 {
				d.add(d.top, pkg, x.Name.Name)
			} else {
				d.add(d.members, typeName(x.Recv.List[0].Type), x.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range x.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					d.add(d.top, pkg, s.Name.Name)
					switch tt := s.Type.(type) {
					case *ast.StructType:
						d.addFields(s.Name.Name, tt.Fields)
					case *ast.InterfaceType:
						d.addFields(s.Name.Name, tt.Methods)
					}
				case *ast.ValueSpec:
					for _, n := range s.Names {
						d.add(d.top, pkg, n.Name)
					}
				}
			}
		}
	}
}

// inModule reports whether a repo path lies in one of the five modules.
func inModule(p string) bool {
	top, _, _ := strings.Cut(p, "/")
	for _, m := range Modules {
		if top == m {
			return true
		}
	}
	return false
}

// moduleGo lists the tracked .go files of the five modules that Go builds:
// none under a testdata or vendor directory.
func moduleGo(t *tree) []*file {
	var out []*file
	for _, f := range t.files {
		p := "/" + f.path
		if f.data != nil && strings.HasSuffix(f.path, ".go") && inModule(f.path) &&
			!strings.Contains(p, "/testdata/") && !strings.Contains(p, "/vendor/") {
			out = append(out, f)
		}
	}
	return out
}

// pinsIn returns the EXPIRY-by-symbol pins in one file's comments, reading
// each comment group as one text so a wrapped phrase is read whole.
func pinsIn(f *file) ([]pin, error) {
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, f.path, f.data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []pin
	for _, g := range af.Comments {
		var texts []string
		var lines []int
		for _, c := range g.List {
			start := fset.Position(c.Slash).Line
			for i, l := range strings.Split(c.Text, "\n") {
				texts = append(texts, strings.TrimPrefix(strings.TrimPrefix(l, "//"), "/*"))
				lines = append(lines, start+i)
			}
		}
		text := strings.Join(texts, "\n")
		for _, m := range expiryRe.FindAllStringSubmatchIndex(text, -1) {
			out = append(out, pin{f.path, lines[strings.Count(text[:m[0]], "\n")], text[m[2]:m[3]]})
		}
	}
	return out, nil
}

// parseAll parses files in parallel and calls each with every parsed file and
// its file set, under one lock. It returns the files that do not parse.
func parseAll(files []*file, each func(*file, *ast.File, *token.FileSet)) []Finding {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		bad []Finding
		sem = make(chan struct{}, 16)
	)
	for _, f := range files {
		wg.Add(1)
		sem <- struct{}{}
		go func(f *file) {
			defer func() { <-sem; wg.Done() }()
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, f.path, f.data, parser.SkipObjectResolution)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				bad = append(bad, Finding{File: f.path, Why: "does not parse, so what it declares is unknown: " + err.Error()})
				return
			}
			each(f, af, fset)
		}(f)
	}
	wg.Wait()
	return bad
}

func expiry(t *tree) result {
	files := moduleGo(t)
	var pins []pin
	var fs []Finding
	for _, f := range files {
		if !bytes.Contains(f.data, []byte("EXPIRY:")) {
			continue
		}
		p, err := pinsIn(f)
		if err != nil {
			fs = append(fs, Finding{File: f.path, Why: "does not parse, so its EXPIRY pins cannot be read: " + err.Error()})
		}
		pins = append(pins, p...)
	}
	if len(pins) > 0 { // the declarations are read only when a pin needs them
		d := &decls{any: map[string]bool{}, top: map[string]map[string]bool{}, members: map[string]map[string]bool{}}
		fs = append(fs, parseAll(files, func(_ *file, af *ast.File, _ *token.FileSet) { d.addFile(af) })...)
		for _, p := range pins {
			if !d.declares(p.symbol) {
				fs = append(fs, Finding{File: p.file, Line: p.line,
					Why: fmt.Sprintf("EXPIRY names %s, which nothing in the five modules declares now: the pin has expired", p.symbol)})
			}
		}
	}
	return result{fs, fmt.Sprintf("%d EXPIRY-by-symbol pins, each symbol still declared", len(pins))}
}
