package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// --- test-only-doors ---------------------------------------------------------
//
// An exported store door (a DB method or top-level func of a store package,
// internal/ excepted) that only tests call is named in doorList with the reason
// it stays, or it goes: a state reached through a door no product path uses is
// one no plant can have. A _test.go file, a test-support package
// (doorTestSupport) and integration are tests. Receiver types are not
// resolved, so a facade door whose name another declaration shares never
// fires. A stale or bad line, and a new doorUnaudited one, fire too.
//
//	door shingo-core/store DB.FailOrderAtomic <why a door only tests call stays>
const doorList = "shared/scripts/repolint/test-only-doors.txt"

// doorUnaudited starts a listed reason that says no more than that only tests
// call the door.
const doorUnaudited = "UNAUDITED"

// doorStores are the store packages whose doors are read, one per module.
var doorStores = []string{"shingo-core/store", "shingo-edge/store"}

// doorTestSupport are the non-test packages that serve tests only: a reference
// from one is a test's.
var doorTestSupport = []string{
	"shingo-core/internal/testdb/", "shingo-core/testharness/",
	"shingo-edge/internal/testdb/", "shingo-edge/testharness/",
}

// storeDoor is one exported door and who references it.
type storeDoor struct {
	dir, name  string // name is "DB.Method" for the facade, "Func" for a package func
	file       string
	line       int
	prod, test int
	pos        token.Pos // the declaration's name, which is no reference
	refs       []doorRef // every reference, for closed-doors
}

// doorRef is one reference to a door: where it is, the declaration it is in
// ("<dir> <T.Method | Func>", "" for none) and whether it is a package-qualified
// selector (pkg.Name), which names no method.
type doorRef struct {
	file   string
	line   int
	in     string
	viaPkg bool
	test   bool
}

// parsedGo is one parsed file with its file set.
type parsedGo struct {
	f    *file
	af   *ast.File
	fset *token.FileSet
}

// doorIndex is the store doors, looked up the two ways a reference names one,
// and every function name the modules declare. methods are the other types'
// methods a caller indexes as doors (closed-doors: "<dir> T.Method").
type doorIndex struct {
	doors    map[string]*storeDoor   // "<dir> <name>"
	facade   map[string][]*storeDoor // "<module> <Method>"
	methods  map[string][]*storeDoor // "<module> <Method>", any receiver but DB
	pkgFunc  map[string]*storeDoor   // "<dir> <Func>"
	declared map[string]int          // "<module> <name>" -> declarations
}

func testOnlyDoors(t *tree) result {
	shape := map[string]listShape{"door": {2, true}}
	listed, fs, found := readList(t, doorList, shape)
	if !found {
		return result{findings: fs}
	}
	fs = append(fs, newUnauditedDoors(t, listed, shape)...)
	all, bad := parseDoorFiles(t)
	ix := indexDoors(all, nil)
	modPath := goModulePaths(t)
	for _, p := range all {
		ix.countReferences(p, modPath)
	}
	return ix.check(listed, append(fs, bad...))
}

// goModulePaths maps each module's path, as an import spells it, to its
// directory, so an import names a directory.
func goModulePaths(t *tree) map[string]string {
	modPath := map[string]string{}
	for _, f := range t.files {
		if dir, ok := strings.CutSuffix(f.path, "/go.mod"); ok && f.data != nil && !strings.Contains(dir, "/") {
			for _, l := range strings.Split(string(f.data), "\n") {
				if p, ok := strings.CutPrefix(strings.TrimSpace(l), "module "); ok {
					modPath[strings.TrimSpace(p)] = dir
				}
			}
		}
	}
	return modPath
}

// parseDoorFiles parses the .go files of the store modules and integration, in
// path order.
func parseDoorFiles(t *tree) ([]parsedGo, []Finding) {
	var files []*file
	for _, f := range moduleGo(t) {
		top, _, _ := strings.Cut(f.path, "/")
		if top == "shingo-core" || top == "shingo-edge" || top == "integration" {
			files = append(files, f)
		}
	}
	var all []parsedGo
	bad := parseAll(files, func(f *file, af *ast.File, fset *token.FileSet) {
		all = append(all, parsedGo{f, af, fset})
	})
	sort.Slice(all, func(i, j int) bool { return all[i].f.path < all[j].f.path })
	return all, bad
}

// indexDoors finds the doors, and the methods named "<dir> T.Method", and
// counts every function name declared.
func indexDoors(all []parsedGo, methods map[string]bool) *doorIndex {
	ix := &doorIndex{doors: map[string]*storeDoor{}, facade: map[string][]*storeDoor{},
		methods: map[string][]*storeDoor{}, pkgFunc: map[string]*storeDoor{}, declared: map[string]int{}}
	for _, p := range all {
		mod, _, _ := strings.Cut(p.f.path, "/")
		dir := path.Dir(p.f.path)
		isTest := strings.HasSuffix(p.f.path, "_test.go")
		for _, d := range p.af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ix.declared[mod+" "+fd.Name.Name]++
			if isTest || !fd.Name.IsExported() {
				continue
			}
			var sd *storeDoor
			switch {
			case methods[dir+" "+declName(fd)] && fd.Recv != nil:
				sd = &storeDoor{dir: dir, name: declName(fd)}
				ix.methods[mod+" "+fd.Name.Name] = append(ix.methods[mod+" "+fd.Name.Name], sd)
			case slices.Contains(doorStores, dir) && fd.Recv != nil && len(fd.Recv.List) == 1 && typeName(fd.Recv.List[0].Type) == "DB":
				sd = &storeDoor{dir: dir, name: "DB." + fd.Name.Name}
				ix.facade[mod+" "+fd.Name.Name] = append(ix.facade[mod+" "+fd.Name.Name], sd)
			case fd.Recv == nil && hasPrefixAny(dir, storePrefixes()) && !strings.Contains(dir+"/", "/internal/"):
				sd = &storeDoor{dir: dir, name: fd.Name.Name}
				ix.pkgFunc[dir+" "+fd.Name.Name] = sd
			default:
				continue
			}
			sd.file, sd.line, sd.pos = p.f.path, p.fset.Position(fd.Name.Pos()).Line, fd.Name.Pos()
			ix.doors[sd.dir+" "+sd.name] = sd
		}
	}
	return ix
}

// countReferences counts, against each door it names, every reference in
// one file: a test's or a product's by where the file is.
func (ix *doorIndex) countReferences(p parsedGo, modPath map[string]string) {
	mod, _, _ := strings.Cut(p.f.path, "/")
	mods := []string{mod}
	if mod == "integration" {
		mods = []string{"shingo-core", "shingo-edge"}
	}
	test := mod == "integration" || strings.HasSuffix(p.f.path, "_test.go") || hasPrefixAny(p.f.path, doorTestSupport)
	dir := path.Dir(p.f.path)
	var in string // the declaration being walked
	count := func(d *storeDoor, at token.Pos, viaPkg bool) {
		if test {
			d.test++
		} else {
			d.prod++
		}
		d.refs = append(d.refs, doorRef{file: p.f.path, line: p.fset.Position(at).Line, in: in, viaPkg: viaPkg, test: test})
	}
	imports := map[string]string{} // local name -> directory
	for _, im := range p.af.Imports {
		ip, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		for prefix, dir := range modPath {
			if rest, ok := strings.CutPrefix(ip, prefix+"/"); ok {
				name := path.Base(ip)
				if im.Name != nil {
					name = im.Name.Name
				}
				imports[name] = dir + "/" + rest
			}
		}
	}
	// A selector's name is counted as a selector; its X is walked again, and
	// any other identifier is a bare name (its own declaration excepted).
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			id, isIdent := x.X.(*ast.Ident)
			viaPkg := isIdent && imports[id.Name] != ""
			for _, m := range mods {
				for _, d := range ix.facade[m+" "+x.Sel.Name] {
					count(d, x.Sel.Pos(), viaPkg)
				}
				if !viaPkg {
					for _, d := range ix.methods[m+" "+x.Sel.Name] {
						count(d, x.Sel.Pos(), false)
					}
				}
			}
			if isIdent {
				if d := ix.pkgFunc[imports[id.Name]+" "+x.Sel.Name]; d != nil {
					count(d, x.Sel.Pos(), true)
				}
			}
			ast.Inspect(x.X, visit)
			return false
		case *ast.Ident:
			if d := ix.pkgFunc[dir+" "+x.Name]; d != nil && !(p.f.path == d.file && x.Pos() == d.pos) {
				count(d, x.Pos(), false)
			}
		}
		return true
	}
	ast.Inspect(p.af.Name, visit)
	for _, d := range p.af.Decls {
		in = ""
		if fd, ok := d.(*ast.FuncDecl); ok {
			in = dir + " " + declName(fd)
		}
		ast.Inspect(d, visit)
	}
}

// declName is a function's name as a door list spells it: "T.Method" or
// "Func".
func declName(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) == 1 {
		return typeName(fd.Recv.List[0].Type) + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// newUnauditedDoors finds the doorUnaudited lines the list's earlier copy
// lacks: only the doors test-only at the rule's start carry the mark.
func newUnauditedDoors(t *tree, listed []listEntry, shape map[string]listShape) []Finding {
	ref, from, ok, err := listReference(t, doorList)
	if err != nil {
		return []Finding{{File: doorList, Why: "cannot read its earlier copy: " + err.Error()}}
	}
	if !ok {
		return nil
	}
	old, _ := parseList(doorList, ref, shape)
	was := map[string]bool{}
	for _, e := range old {
		was[e.place[0]+" "+e.place[1]] = true
	}
	var fs []Finding
	for _, e := range listed {
		key := e.place[0] + " " + e.place[1]
		if !was[key] && (e.reason == doorUnaudited || strings.HasPrefix(e.reason, doorUnaudited+":")) {
			fs = append(fs, Finding{File: doorList, Line: e.line,
				Why: "door " + key + " is new since " + from + " and " + doorUnaudited + ": a door written for a test is not added here"})
		}
	}
	return fs
}

// check holds the counted doors to the list.
func (ix *doorIndex) check(listed []listEntry, fs []Finding) result {
	seen := map[string]int{}
	var unaudited int
	for _, e := range listed {
		key := e.place[0] + " " + e.place[1]
		if first, dup := seen[key]; dup {
			fs = append(fs, Finding{File: doorList, Line: e.line, Why: fmt.Sprintf("names %s again (first on line %d)", key, first)})
			continue
		}
		seen[key] = e.line
		if e.reason == doorUnaudited || strings.HasPrefix(e.reason, doorUnaudited+":") {
			unaudited++
		}
		switch d := ix.doors[key]; {
		case d == nil:
			fs = append(fs, Finding{File: doorList, Line: e.line, Why: "door " + key + ": no exported store door of that name is declared, so the line goes"})
		case d.prod > 0:
			fs = append(fs, Finding{File: doorList, Line: e.line,
				Why: fmt.Sprintf("door %s: %d product reference(s) now, so the line goes", key, d.prod)})
		}
	}
	var shared, testOnly int
	for key, d := range ix.doors {
		mod, _, _ := strings.Cut(d.dir, "/")
		if method, ok := strings.CutPrefix(d.name, "DB."); ok && ix.declared[mod+" "+method] > 1 {
			shared++ // a package func's references resolve through imports, so only the facade's can be shared
		}
		if d.prod > 0 {
			continue
		}
		testOnly++
		if seen[key] > 0 {
			continue
		}
		why := fmt.Sprintf("%s has no caller outside tests (%d test reference(s))", d.name, d.test)
		if d.test == 0 {
			why = d.name + " has no caller at all"
		}
		fs = append(fs, Finding{File: d.file, Line: d.line, Why: why})
	}
	return result{fs, fmt.Sprintf("%d exported store doors, %d called by tests only, each listed (%d of them %s); %d facade doors share a name another declaration in their module has, so a call of it cannot be told from the door's",
		len(ix.doors), testOnly, unaudited, doorUnaudited, shared)}
}

// storePrefixes are the directories under each store package.
func storePrefixes() []string {
	out := make([]string, len(doorStores))
	for i, s := range doorStores {
		out[i] = s + "/"
	}
	return out
}

// --- closed-doors ------------------------------------------------------------
//
// A closed door is a test-only writer the repo is leaving: it writes a state
// through no door the product uses. closedList names each one and every file
// that still calls it, with how many times; no other file may, a product file
// never, and a count is exact. The list only shrinks: a caller line new since
// the base, or a count above the base's, fires. A reference inside a closed
// door's own declaration (a facade over its statement) is no caller, and a DB
// facade door is not called by pkg.Name, which names a function.
//
//	closed shingo-edge/store DB.SetProcessNodeRuntime <why it is closed>
//	caller shingo-edge/store DB.SetProcessNodeRuntime shingo-edge/engine/x_test.go 3
const closedList = "shared/scripts/repolint/closed-doors.txt"

func closedDoors(t *tree) result {
	shape := map[string]listShape{"closed": {2, true}, "caller": {3, true}}
	listed, fs, found := readList(t, closedList, shape)
	if !found {
		return result{findings: fs}
	}
	closed, methods := map[string]int{}, map[string]bool{}
	for _, e := range listed {
		if e.kind == "closed" {
			key := e.place[0] + " " + e.place[1]
			closed[key] = e.line
			if !strings.HasPrefix(e.place[1], "DB.") && strings.Contains(e.place[1], ".") {
				methods[key] = true
			}
		}
	}
	calls, first, called := closedCalls(t, closed, methods)
	fs = append(fs, called...)
	base := closedBase(t, shape)
	var sites int
	listedCaller := map[string]bool{}
	for _, e := range listed {
		if e.kind != "caller" {
			continue
		}
		door := e.place[0] + " " + e.place[1]
		k := door + " " + e.place[2]
		listedCaller[k] = true
		n, err := strconv.Atoi(e.reason)
		switch {
		case err != nil:
			fs = append(fs, Finding{File: closedList, Line: e.line, Why: "a caller line ends in its count of references, not " + strconv.Quote(e.reason)})
			continue
		case closed[door] == 0:
			fs = append(fs, Finding{File: closedList, Line: e.line, Why: "names no closed door: " + door})
			continue
		case calls[k] != n:
			fs = append(fs, Finding{File: closedList, Line: e.line,
				Why: fmt.Sprintf("%s references %s %d time(s), not %d: write the count it has (0: delete the line)", e.place[2], door, calls[k], n)})
		}
		if was, ok := base.calls[k]; base.ok && (!ok || n > was) {
			fs = append(fs, Finding{File: closedList, Line: e.line,
				Why: fmt.Sprintf("%s's count of %s is above %s's (%d): a closed door takes no new caller; build the state through the doors", e.place[2], door, base.from, was)})
		}
		sites += n
	}
	files := map[string]bool{}
	for k, n := range calls {
		files[first[k].file] = true
		if !listedCaller[k] && n > 0 {
			r := first[k]
			fs = append(fs, Finding{File: r.file, Line: r.line, Why: "calls closed door " + strings.TrimSuffix(k, " "+r.file) + ", which takes no new caller"})
		}
	}
	return result{fs, fmt.Sprintf("%d closed doors; %d references left in %d test files, the list only shrinking", len(closed), sites, len(files))}
}

// closedCalls counts each test file's references to each closed door
// ("<dir> <name> <file>"), with the first of them, and finds a product
// reference or a closed door that is not declared.
func closedCalls(t *tree, closed map[string]int, methods map[string]bool) (calls map[string]int, first map[string]doorRef, fs []Finding) {
	all, bad := parseDoorFiles(t)
	ix := indexDoors(all, methods)
	modPath := goModulePaths(t)
	for _, p := range all {
		ix.countReferences(p, modPath)
	}
	fs = bad
	calls, first = map[string]int{}, map[string]doorRef{}
	for key, line := range closed {
		d := ix.doors[key]
		if d == nil {
			fs = append(fs, Finding{File: closedList, Line: line, Why: "door " + key + " is not declared: delete its closed and caller lines"})
			continue
		}
		for _, r := range d.refs {
			if _, inClosed := closed[r.in]; inClosed || (r.viaPkg && strings.HasPrefix(d.name, "DB.")) {
				continue
			}
			if !r.test {
				fs = append(fs, Finding{File: r.file, Line: r.line, Why: "a product file calls closed door " + key})
				continue
			}
			k := key + " " + r.file
			if calls[k] == 0 {
				first[k] = r
			}
			calls[k]++
		}
	}
	return calls, first, fs
}

// closedBaseCounts is closedList's earlier copy: each caller line's count.
type closedBaseCounts struct {
	calls map[string]int
	from  string
	ok    bool
}

// closedBase reads closedList as the base had it; ok false when there is no
// earlier copy (the list's own first commit has nothing to shrink from).
func closedBase(t *tree, shape map[string]listShape) closedBaseCounts {
	ref, from, ok, err := listReference(t, closedList)
	b := closedBaseCounts{calls: map[string]int{}, from: from, ok: ok && err == nil}
	if !b.ok {
		return b
	}
	old, _ := parseList(closedList, ref, shape)
	for _, e := range old {
		if n, err := strconv.Atoi(e.reason); e.kind == "caller" && err == nil {
			b.calls[e.place[0]+" "+e.place[1]+" "+e.place[2]] = n
		}
	}
	return b
}
