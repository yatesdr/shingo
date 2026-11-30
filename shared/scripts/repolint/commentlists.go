package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The lists beside the comment rules. comment-scope.txt names the directories
// held to every rule, comment-long.txt the blocks ruled past the cap, and
// comment-backlog.txt the counts the files new since the base start from.
const (
	scopeFile   = "shared/scripts/repolint/comment-scope.txt"
	longFile    = "shared/scripts/repolint/comment-long.txt"
	backlogFile = "shared/scripts/repolint/comment-backlog.txt"
	backlogCmd  = "go run ./scripts/repolint -root .. -backlog (from shared/)"
)

// backlogRules are the rules a backlog line can name; scars has no backlog.
var backlogRules = []string{ruleLength, ruleDates, ruleRefs, rulePlace, rulePins}

// backlogHeader heads the backlog file that -backlog writes.
const backlogHeader = `# comment-backlog: what the files the comment rules hold carried when the
# rules came in, per rule. Read by the repolint's comment rules
# (commentlists.go). A file named here holds exactly its line's count of the
# rule's findings: more fails at the file, fewer fails here until the line is
# lowered. A held file named nowhere is held at 0. A file at the base outside
# comment-scope.txt is held to its count there for dates and outside
# references, and a line here may raise that; it is held to nothing else.
#
# The lines only fall: a line above the list's copy at the base (or its first
# commit, while the base has none) fails. -backlog rewrites the list to what
# the files hold now, from shared/: go run ./scripts/repolint -root .. -backlog
#
#   <file> <rule> <count>
`

// need is one rule's count in one file, and the count that holds it before
// the backlog: 0 for a held file, the base's count for a ratcheted rule.
type need struct {
	file, rule   string
	count, floor int
	applies      bool
	held, scoped bool
	hits         []hit
}

// commentState is the comment rules' answer over one tree. needs is nil when
// the rules could not run.
type commentState struct {
	res      map[string]result
	needs    map[string]*need // "<file> <rule>"
	longUsed map[string]bool  // comment-long.txt keys a block over the cap used
	moot     int              // backlog lines the base already allows
	refNote  string           // which copy the backlog is held to
}

// commentResult is one comment rule's result, the scan run once per tree.
func commentResult(t *tree, rule string) result {
	t.commentOnce.Do(func() { t.comments = judgeComments(t) })
	return t.comments.res[rule]
}

// commentFiles are the Go files of the five modules that Go builds, and the
// JavaScript files outside node_modules and vendor.
func commentFiles(t *tree) (goFiles, jsFiles []*file) {
	goFiles = moduleGo(t)
	for _, f := range t.files {
		p := "/" + f.path
		if f.data != nil && strings.HasSuffix(f.path, ".js") && inModule(f.path) &&
			!strings.Contains(p, "/node_modules/") && !strings.Contains(p, "/vendor/") {
			jsFiles = append(jsFiles, f)
		}
	}
	return goFiles, jsFiles
}

// scanFiles scans every file in parallel, a held one for every rule. It
// returns the files that do not parse as findings.
func scanFiles(goFiles, jsFiles []*file, held map[string]bool) (map[string]*scan, []Finding) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		bad   []Finding
		scans = map[string]*scan{}
		sem   = make(chan struct{}, 16)
	)
	run := func(f *file, js bool) {
		defer func() { <-sem; wg.Done() }()
		var s *scan
		var err error
		if js {
			s = scanJS(f.path, f.data)
		} else {
			s, err = scanGo(f.path, f.data, held[f.path])
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			bad = append(bad, Finding{File: f.path, Why: "does not parse, so its comments cannot be read: " + err.Error()})
			return
		}
		scans[f.path] = s
	}
	for _, f := range goFiles {
		wg.Add(1)
		sem <- struct{}{}
		go run(f, false)
	}
	for _, f := range jsFiles {
		wg.Add(1)
		sem <- struct{}{}
		go run(f, true)
	}
	wg.Wait()
	return scans, bad
}

// scope is comment-scope.txt: a directory, or dir/... for it and every
// directory under it.
type scope struct {
	exact, tree map[string]int // directory -> its line
}

func (s scope) holds(p string) bool {
	d := path.Dir(p)
	if _, ok := s.exact[d]; ok {
		return true
	}
	for t := range s.tree {
		if d == t || strings.HasPrefix(d, t+"/") {
			return true
		}
	}
	return false
}

// parseScope reads a scope list's lines.
func parseScope(data []byte) (scope, []Finding) {
	s := scope{exact: map[string]int{}, tree: map[string]int{}}
	var bad []Finding
	eachLine(data, func(n int, line []byte) {
		l := strings.TrimSpace(string(line))
		if l == "" || strings.HasPrefix(l, "#") {
			return
		}
		if strings.ContainsAny(l, " \t") {
			bad = append(bad, Finding{File: scopeFile, Line: n, Why: "is not one directory, or dir/..."})
			return
		}
		if d, ok := strings.CutSuffix(l, "/..."); ok {
			s.tree[d] = n
		} else {
			s.exact[strings.TrimSuffix(l, "/")] = n
		}
	})
	return s, bad
}

// fileData is a tracked file's content, and whether the tree has it.
func fileData(t *tree, p string) ([]byte, bool) {
	t.pathOnce.Do(func() {
		t.byPath = map[string]*file{}
		for _, f := range t.files {
			t.byPath[f.path] = f
		}
	})
	if f := t.byPath[p]; f != nil {
		return f.data, f.data != nil
	}
	return nil, false
}

// readScope reads comment-scope.txt, holds each line to a directory that has
// a Go file, and holds the list to its earlier copy: a directory never leaves.
func readScope(t *tree, files []*file) (scope, []Finding) {
	data, ok := fileData(t, scopeFile)
	if !ok {
		return scope{}, []Finding{{File: scopeFile, Why: "the list is not in the tree, so no directory is held to every rule"}}
	}
	s, bad := parseScope(data)
	for d, n := range s.exact {
		if !anyFile(files, func(dir string) bool { return dir == d }) {
			bad = append(bad, Finding{File: scopeFile, Line: n, Why: d + " holds no Go or JavaScript file the rules read"})
		}
	}
	for d, n := range s.tree {
		if !anyFile(files, func(dir string) bool { return dir == d || strings.HasPrefix(dir, d+"/") }) {
			bad = append(bad, Finding{File: scopeFile, Line: n, Why: d + "/... holds no Go or JavaScript file the rules read"})
		}
	}
	ref, from, ok, err := listReference(t, scopeFile)
	switch {
	case err != nil:
		bad = append(bad, Finding{File: scopeFile, Why: "cannot read its earlier copy: " + err.Error()})
	case ok:
		old, _ := parseScope(ref)
		for _, m := range []map[string]int{old.exact, old.tree} {
			for d := range m {
				if _, a := s.exact[d]; !a {
					if _, b := s.tree[d]; !b {
						bad = append(bad, Finding{File: scopeFile, Why: d + " is in " + from + " and gone now: a directory never leaves the scope"})
					}
				}
			}
		}
	}
	return s, bad
}

// anyFile reports whether a file's directory satisfies in.
func anyFile(files []*file, in func(dir string) bool) bool {
	for _, f := range files {
		if in(path.Dir(f.path)) {
			return true
		}
	}
	return false
}

// readLong reads comment-long.txt: file, symbol, reason.
func readLong(t *tree) (map[string]int, []Finding) {
	data, ok := fileData(t, longFile)
	if !ok {
		return nil, []Finding{{File: longFile, Why: "the list is not in the tree, so no block is ruled past the cap"}}
	}
	long := map[string]int{}
	var bad []Finding
	eachLine(data, func(n int, line []byte) {
		l := strings.TrimSpace(string(line))
		if l == "" || strings.HasPrefix(l, "#") {
			return
		}
		w := strings.Fields(l)
		if len(w) < 3 {
			bad = append(bad, Finding{File: longFile, Line: n, Why: "is not `<file> <symbol> <reason>`"})
			return
		}
		long[w[0]+" "+w[1]] = n
	})
	return long, bad
}

// backlogEntry is one line of the backlog.
type backlogEntry struct {
	line, count int
}

// parseBacklog reads backlog lines, keyed "<file> <rule>".
func parseBacklog(data []byte) (map[string]backlogEntry, []Finding) {
	out := map[string]backlogEntry{}
	var bad []Finding
	known := map[string]bool{}
	for _, r := range backlogRules {
		known[r] = true
	}
	eachLine(data, func(n int, line []byte) {
		l := strings.TrimSpace(string(line))
		if l == "" || strings.HasPrefix(l, "#") {
			return
		}
		w := strings.Fields(l)
		c := 0
		if len(w) == 3 {
			c, _ = strconv.Atoi(w[2])
		}
		switch key := ""; {
		case len(w) != 3 || c <= 0:
			bad = append(bad, Finding{File: backlogFile, Line: n, Why: "is not `<file> <rule> <count>` with a count above 0"})
		case !known[w[1]]:
			bad = append(bad, Finding{File: backlogFile, Line: n, Why: w[1] + " is no rule the backlog holds: " + strings.Join(backlogRules, ", ")})
		default:
			key = w[0] + " " + w[1]
			if e, dup := out[key]; dup {
				bad = append(bad, Finding{File: backlogFile, Line: n, Why: fmt.Sprintf("names %s again (first on line %d)", key, e.line)})
				return
			}
			out[key] = backlogEntry{n, c}
		}
	})
	return out, bad
}

// judgeComments scans every file once and decides, per rule, what is held.
func judgeComments(t *tree) *commentState {
	st := &commentState{res: map[string]result{}}
	add := func(rule string, fs ...Finding) {
		r := st.res[rule]
		r.findings = append(r.findings, fs...)
		st.res[rule] = r
	}
	goFiles, jsFiles := commentFiles(t)
	if _, err := t.hist.name(); err != nil {
		scans, _ := scanFiles(goFiles, jsFiles, nil)
		st.res[ruleScars] = scarsResult(t, scans)
		for _, r := range backlogRules {
			add(r, Finding{Why: "no base to hold the files to: " + err.Error()})
		}
		return st
	}
	all := append(append([]*file{}, goFiles...), jsFiles...)
	sc, sfs := readScope(t, all)
	add(ruleLength, sfs...)
	held := map[string]bool{}
	for _, f := range all {
		o, _ := t.hist.oid(f.path)
		held[f.path] = sc.holds(f.path) || o == ""
	}
	scans, bad := scanFiles(goFiles, jsFiles, held)
	add(ruleLength, bad...)
	st.res[ruleScars] = scarsResult(t, scans)
	long, lfs := readLong(t)
	add(ruleLength, lfs...)
	var bl map[string]backlogEntry
	if data, ok := fileData(t, backlogFile); ok {
		var bfs []Finding
		bl, bfs = parseBacklog(data)
		add(ruleLength, bfs...)
	} else {
		add(ruleLength, Finding{File: backlogFile, Why: "the backlog is not in the tree, so every held file is held at 0 and the list's growth is unchecked"})
	}

	atBase, err := baseOf(t, scans, held, bl)
	if err != nil {
		for _, r := range backlogRules {
			add(r, Finding{Why: "no base to hold the files to: " + err.Error()})
		}
		return st
	}
	st.decide(scans, sc, held, long, atBase)
	st.report(bl)
	st.holdBacklog(t, bl, add)
	for key, n := range long {
		if !st.longUsed[key] {
			add(ruleLength, Finding{File: longFile, Line: n, Why: key + ": no comment there is past the cap now, so the line goes"})
		}
	}
	st.okLines(bl, long)
	return st
}

// baseCopy is a file's copy at the base: absent (new since the base), the
// same as the tree's, or different, with its content.
type baseCopy struct {
	present, same bool
	data          []byte
}

// baseOf reads the base's copy of each file outside the held set that has a
// ratcheted finding or a backlog line; a file not asked is not in the map.
func baseOf(t *tree, scans map[string]*scan, held map[string]bool, bl map[string]backlogEntry) (map[string]*baseCopy, error) {
	ask := map[string]bool{}
	for p, s := range scans {
		for r := range ratcheted {
			if len(s.hits[r]) > 0 && !held[p] {
				ask[p] = true
			}
		}
	}
	for k := range bl {
		f, _, _ := strings.Cut(k, " ")
		ask[f] = true
	}
	out := map[string]*baseCopy{}
	var fetch []string
	for p := range ask {
		o, err := t.hist.oid(p)
		if err != nil {
			return nil, err
		}
		data, _ := fileData(t, p)
		c := &baseCopy{present: o != "", same: o != "" && blobID(data) == o}
		if c.present && !c.same {
			fetch = append(fetch, o)
		}
		out[p] = c
	}
	got, err := t.hist.blobs(fetch)
	if err != nil {
		return nil, err
	}
	for p, c := range out {
		if c.present && !c.same {
			o, _ := t.hist.oid(p)
			c.data = got[o]
		}
	}
	return out, nil
}

// decide fills the needs: every rule's count in every file it can hold.
func (st *commentState) decide(scans map[string]*scan, sc scope, heldSet map[string]bool, long map[string]int, atBase map[string]*baseCopy) {
	baseScans := scanBases(scans, atBase)
	st.needs, st.longUsed = map[string]*need{}, map[string]bool{}
	for p, s := range scans {
		scoped, held := sc.holds(p), heldSet[p]
		_, asked := atBase[p]
		for _, r := range backlogRules {
			var hs []hit
			for _, h := range s.hits[r] {
				if key := p + " " + h.symbol; r == ruleLength && long[key] > 0 {
					st.longUsed[key] = true
					continue
				}
				hs = append(hs, h)
			}
			n := &need{file: p, rule: r, held: held, scoped: scoped, hits: hs,
				applies: held || ratcheted[r]}
			for _, h := range hs {
				n.count += h.weight
			}
			if !held && ratcheted[r] && baseScans[p] != nil {
				n.floor = baseScans[p].count(r)
			}
			if n.count > 0 || asked {
				st.needs[p+" "+r] = n
			}
		}
	}
}

// scanBases scans the base's copy of each file asked, reusing the tree's scan
// where the copies are the same.
func scanBases(scans map[string]*scan, atBase map[string]*baseCopy) map[string]*scan {
	out := map[string]*scan{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for p, c := range atBase {
		switch {
		case !c.present || scans[p] == nil:
			continue
		case c.same:
			mu.Lock()
			out[p] = scans[p]
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(p string, base []byte) {
			defer func() { <-sem; wg.Done() }()
			var s *scan
			if strings.HasSuffix(p, ".js") {
				s = scanJS(p, base)
			} else if bs, err := scanGo(p, base, false); err == nil {
				s = bs
			} else {
				s = &scan{} // the base's copy does not parse: it allows nothing
			}
			mu.Lock()
			out[p] = s
			mu.Unlock()
		}(p, c.data)
	}
	wg.Wait()
	return out
}

// allow is what holds a need: its floor, or a backlog line above it.
func allow(n *need, bl map[string]backlogEntry) int {
	if e, ok := bl[n.file+" "+n.rule]; ok && e.count > n.floor && !n.scoped {
		return e.count
	}
	return n.floor
}

// report turns each need over what holds it into findings at its hits.
func (st *commentState) report(bl map[string]backlogEntry) {
	for _, n := range st.sortedNeeds() {
		a := allow(n, bl)
		if !n.applies || n.count <= a {
			continue
		}
		suffix := ""
		switch {
		case !n.held:
			suffix = fmt.Sprintf(" (%d in this file, %d at the base: the count only falls)", n.count, a)
		case a > 0:
			suffix = fmt.Sprintf(" (%d in this file; comment-backlog.txt allows %d)", n.count, a)
		}
		r := st.res[n.rule]
		for _, h := range n.hits {
			r.findings = append(r.findings, Finding{File: n.file, Line: h.line, Why: h.why + suffix})
		}
		st.res[n.rule] = r
	}
}

func (st *commentState) sortedNeeds() []*need {
	out := make([]*need, 0, len(st.needs))
	for _, n := range st.needs {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].file+" "+out[i].rule < out[j].file+" "+out[j].rule })
	return out
}

// holdBacklog holds each backlog line to the file's count now, and the list
// to its earlier copy: a line may fall or go, never rise or arrive.
func (st *commentState) holdBacklog(t *tree, bl map[string]backlogEntry, add func(string, ...Finding)) {
	ref, from, hasRef, err := listReference(t, backlogFile)
	if err != nil {
		add(ruleLength, Finding{File: backlogFile, Why: "cannot read its earlier copy: " + err.Error()})
	}
	old := map[string]backlogEntry{}
	st.refNote = "no earlier copy to hold it to"
	if hasRef {
		old, _ = parseBacklog(ref)
		st.refNote = "held to " + from
	}
	for key, e := range bl {
		file, rule, _ := strings.Cut(key, " ")
		at := func(why string) { add(rule, Finding{File: backlogFile, Line: e.line, Why: key + ": " + why}) }
		if o, ok := old[key]; hasRef && e.count > o.count {
			why := fmt.Sprintf("raised from %d since %s: the backlog only shrinks", o.count, from)
			if !ok {
				why = "new since " + from + ": the backlog only shrinks"
			}
			at(why)
		}
		n := st.needs[key]
		switch {
		case !tracked(t, file):
			at("no tracked file of that name: the line goes")
		case n == nil:
			at("the file has none now: the line goes; " + backlogCmd + " rewrites the list")
		case n.scoped:
			at("its directory is in comment-scope.txt, which holds it at 0: the line goes and the file is fixed")
		case !n.applies || e.count <= n.floor:
			st.moot++ // the base allows as much: the file reached the base
		case n.count < e.count:
			want := max(n.count, n.floor)
			do := fmt.Sprintf("lower it to %d", want)
			if want == n.floor {
				do = "the line goes"
			}
			at(fmt.Sprintf("lists %d and the file has %d now: %s; %s rewrites the list", e.count, n.count, do, backlogCmd))
		}
	}
}

// tracked reports whether p is a tracked path of the tree.
func tracked(t *tree, p string) bool {
	_, ok := fileData(t, p)
	return ok
}

// okLines writes each comment rule's line for a clean run.
func (st *commentState) okLines(bl map[string]backlogEntry, long map[string]int) {
	held := map[string]bool{}
	newHeld, scopedHeld := 0, 0
	backlogged := map[string]int{}
	for _, n := range st.needs {
		if n.held && !held[n.file] {
			held[n.file] = true
			if n.scoped {
				scopedHeld++
			} else {
				newHeld++
			}
		}
		if e, ok := bl[n.file+" "+n.rule]; ok && n.applies && e.count > n.floor {
			backlogged[n.rule]++
		}
	}
	for _, r := range backlogRules {
		res := st.res[r]
		res.ok = fmt.Sprintf("%d held files with a finding of a comment rule (%d new since the base, %d in comment-scope.txt); %d held to a backlog count",
			len(held), newHeld, scopedHeld, backlogged[r])
		if ratcheted[r] {
			res.ok += "; every other file to its count at the base"
		}
		if r == ruleLength {
			res.ok += fmt.Sprintf("; backlog %d lines (%d moot, %s); %d comment-long.txt entries", len(bl), st.moot, st.refNote, len(long))
		}
		st.res[r] = res
	}
}

// writeBacklog rewrites the backlog to what the held files hold now. The
// gate then holds the new list to its earlier copy.
func writeBacklog(t *tree, w func(string, ...any)) error {
	commentResult(t, ruleLength)
	st := t.comments
	if st.needs == nil {
		return fmt.Errorf("the comment rules could not run: %v", st.res[ruleLength].findings)
	}
	var b strings.Builder
	b.WriteString(backlogHeader)
	per := map[string]int{}
	for _, n := range st.sortedNeeds() {
		if n.applies && !n.scoped && n.count > n.floor {
			fmt.Fprintf(&b, "%s %s %d\n", n.file, n.rule, n.count)
			per[n.rule]++
		}
	}
	for _, r := range backlogRules {
		w("%-22s %d lines\n", r, per[r])
	}
	return os.WriteFile(filepath.Join(t.root, filepath.FromSlash(backlogFile)), []byte(b.String()), 0o644)
}
