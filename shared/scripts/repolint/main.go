// Command repolint runs the repo-wide text rules over the tracked tree in one
// process: one `git ls-files` listing, one `git check-attr` call, one read of
// each tracked file, and one node process for every .js file (three: js-imports',
// js-parse's and js-undeclared's).
//
// WHY ONE PROCESS. Each rule was a bash guard of its own (scripts/check-*.sh),
// and on Windows a guard's cost is its process spawns, not its walk: the three
// `git grep` guards took 35-41 s each inside the gate, and js-parse started
// bash, mktemp, cp and node for every one of 158 files. The rules are the same
// rules; what changed is that the tree is read once.
//
// THE RULES, each in its own function with its reason beside it:
//
//	bare-goroutines         a goroutine in Core's engine or dispatch that Stop does not wait for is listed with its reason
//	bus-subscriptions       every place that subscribes to an engine's event bus is listed with its reason
//	comment-dates           no date in a comment of a held file; elsewhere no more than the base had
//	comment-length          a held file's comment fits in 10 lines outside a function body and 5 inside
//	comment-outside-refs    no reference a reader of the repo cannot open (a working document, a sha), held as dates are
//	comment-references      a .go, .js or .html comment cites a symbol, never a file:line
//	conflict-markers        no merge-conflict marker line in a tracked text file
//	doc-placement           a held file's doc comment does not begin with another declaration's name
//	expiry                  an EXPIRY: when <symbol> is gone pin names a declared symbol
//	integration-slices      every integration test runs in exactly one of GitHub's slices, plain and race
//	js-imports              a served module imports only names its modules export, from files that exist
//	js-parse                every .js file parses as an ES module or as CommonJS
//	js-undeclared           a www/static page script reads only names something declares
//	path-case               no two tracked paths (files or their directories) differ only by case
//	pin-claims              a held file's comment that says a test pins it names the test after PIN:
//	plant-addresses         no private IPv4 address in a tracked text file
//	scars                   every Scar: <id> cite names a docs/scars.md entry, and every entry is cited and in form
//	serial-tests            in the packages it covers, a top-level test calls t.Parallel() or says why not
//	swap-mode-literals      no raw swap-mode string outside its constants and the surfaces that name modes
//	synthetic-part-numbers  no customer-shaped part number or plant PLC struct name
//	test-costs              a test over 10 s alone says why in its doc comment; the list of older ones only shrinks
//	test-only-doors         an exported store door that only tests call is listed with its reason; the list only shrinks
//	text-files              no text-attributed file indexed -text
//
// TRACKED FILES ONLY. The listing is `git ls-files`; content is read from the
// working tree, as `git grep` reads it. The guards that used `grep -R` or
// `find` (swap-mode literals, comment references, js-parse) also read untracked
// files; these rules do not, the same answer CI gets from a clean checkout.
//
// GUARD-SHAPED OUTPUT. One `ok   <rule> (...)` line per clean rule, in the
// order above, or `FAIL <rule>  file:line  why` per finding (at most 30 per
// rule) and one indented hint. Exit 1 on any finding, 2 when the tree cannot
// be read.
//
// LIVENESS. A pattern that matches nothing prints the same "ok" as a clean
// tree. Every rule has cases in main_test.go that must fire, assembled at run
// time so the test file passes its own rules; a rule without one fails that
// test.
//
// A new repo-wide rule is a rule here, not a new scripts/check-*.sh.
//
// HELD FILES. The comment rules hold a file new since the base (the merge
// base of HEAD and origin/main, or REPOLINT_BASE) or in a directory
// comment-scope.txt names; commentlists.go says the rest. -backlog rewrites
// comment-backlog.txt to the counts those files hold now.
//
// -docs runs comment-references over the in-scope markdown docs instead of Go
// comments, and nothing else (docs.go says what it reads); the doc-citation
// gate, scripts/check-doc-citations.sh, runs it.
//
// Usage: go run ./scripts/repolint [-root DIR] [-rule NAME | -docs | -backlog]
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Modules are the five Go modules.
var Modules = []string{"protocol", "shared", "shingo-core", "shingo-edge", "integration"}

// maxShown caps the findings printed per rule; the count of the rest is
// printed in their place.
const maxShown = 30

// file is one tracked path.
type file struct {
	path string // slash-separated, from the repo root
	eol  string // the index copy's eol class (`git ls-files --eol`): lf, crlf, mixed, none, -text
	text string // the text attribute as `git check-attr` prints it: set, unset, unspecified, or a value
	diff string // the diff attribute, likewise
	data []byte // the working-tree content; nil for a symlink, a submodule, or a file not on disk
}

// tree is the tracked files of one checkout, sorted by path, and the history
// the base-reading rules compare it with.
type tree struct {
	root  string
	files []*file
	hist  history

	commentOnce sync.Once
	comments    *commentState
	pathOnce    sync.Once
	byPath      map[string]*file
}

// Finding is one thing a rule reports.
type Finding struct {
	File   string // "" when the finding is about the run, not a file
	Line   int    // 0 when it is about the whole file
	Why    string
	Detail string // printed indented under the finding, when not ""
}

func (f Finding) where() string {
	switch {
	case f.File == "":
		return "-"
	case f.Line == 0:
		return f.File
	}
	return fmt.Sprintf("%s:%d", f.File, f.Line)
}

// result is what one rule returns: its findings, and the parenthetical of its
// ok line for when there are none.
type result struct {
	findings []Finding
	ok       string
}

// rule is one check over the tree.
type rule struct {
	name  string
	hint  string
	check func(*tree) result
}

// rules are run in parallel and printed in this order.
var rules = []rule{
	{"bare-goroutines", "Run it on the engine's tracked group (e.loops.spawn), which Stop waits for; dispatch keeps no goroutine of its own and hands the work to the engine (docket B4). If Stop must not wait for it (it waits on a mail server, say), add `go|AfterFunc <file>:<func> <count> <reason>` to shared/scripts/repolint/bare-goroutines.txt.", bareGoroutines},
	{"bus-subscriptions", "A subscription's place is its delivery order. Subscribe inside a listed site (the engine registers its own reactions in wireEventHandlers), or add `site <file>:<func> <reason>` to shared/scripts/repolint/bus-subscriptions.txt; on Core the new site also takes its rows in coreBusSites (shingo-core/engine/subscriber_census_test.go) where it runs. Moving a subscription needs the owner's word first (AGENTS.md).", busSubscriptions},
	{ruleDates, "Say what is true now: history goes in the commit message. An example date is Go's reference date, 2006-01-02. A file at the base may hold no more than it held there.", byRule(ruleDates)},
	{ruleLength, "Say it in 10 lines outside a function body and 5 inside: a story goes to the test that pins it (one Scar: paragraph of at most 6 lines in its doc) or to docs/scars.md, a design fact to its docs/ page. Indented lines, a PIN: paragraph, a Deprecated: paragraph and directives are not counted. A block the lead rules earns its length goes in comment-long.txt: file, symbol, reason.", byRule(ruleLength)},
	{ruleRefs, "State the rule the brief, round, ruling or docket made, in the code's own terms: a working document, a section sign or a commit sha is nothing a reader of the repo can open. A file at the base may hold no more than it held there.", byRule(ruleRefs)},
	{"comment-references", "Cite the SYMBOL that holds the claim (its function, type, const, test or CSS rule) with its file, not the line: a line number drifts with every edit above it, and nothing fails when it does.", commentReferences},
	{"conflict-markers", "Resolve the merge: a marker line that is not Go source builds and ships silently.", conflictMarkers},
	{rulePlace, "A doc comment sits on the declaration it names: move it there, and give this one its own, opening with its name.", byRule(rulePlace)},
	{"expiry", "Retire the pin in the edit that deletes its symbol: rewrite or delete the scar, and say so.", expiry},
	{"integration-slices", "Change SLICE_A / SLICE_B or the slice arms in .github/workflows/integration.yml so each integration test is named by exactly one slice; c is the -skip of the others.", integrationSlices},
	{"js-parse", "A module that does not parse takes its whole import graph down with it.", jsParse},
	{"js-imports", "Export the name from the module the import names, or drop the import. A module that imports a name nobody exports takes its whole page down before a line runs.", jsImports},
	{"js-undeclared", "Declare it, pass it, or import it. A page global goes on window or in the template's inline script; a browser global the rule does not know goes in KNOWN in jsundeclared.js.", jsUndeclared},
	{"path-case", "Rename one of the pair: Windows holds them as one path and the Linux side and CI as two, so the two sides would gate different trees.", pathCase},
	{rulePins, "Name the test after `PIN:` (testcite resolves it), or say \"should\". `Pin:` and `pin:` are not read.", byRule(rulePins)},
	{"plant-addresses", "Use TEST-NET (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24); 192.168.1.0/24 is reserved for doc examples. To derive a fixture from a capture, see shared/scripts/anonymiserobotsstatus.", plantAddresses},
	{ruleScars, "A scar cite is one comment line, `Scar: <id>`, naming a `### <id>` entry in docs/scars.md; an entry is at most 6 lines, is cited, and names its `PIN:` test or says `Owes a test:`. A story a test pins is one `Scar:` paragraph of at most 6 lines in that test's doc.", byRule(ruleScars)},
	{"serial-tests", "Call t.Parallel(), or put `// serial: <what it shares>` on the line above its func. serial-tests.txt says which packages are read.", serialTests},
	{"swap-mode-literals", "Go: use the typed constant from protocol/swap_mode.go. JavaScript: key the gate on the order graph or a property the server declares (releases_as_pair).", swapModeLiterals},
	{"synthetic-part-numbers", "Use a synthetic code (SYN-A-P007, SYN-PART07A.06) or struct (MES_Press_A1).", syntheticPartNumbers},
	{"test-costs", "Write `// cost: <what needs the time, and what a cheaper tier cannot assert>` in the test's doc comment, where the gate reads it. test-costs.txt lists the tests that were over the line at the rule's start, and only shrinks.", testCosts},
	{"test-only-doors", "Delete the door and move its tests to the seam the product uses (AGENTS.md's table; an order's status is dispatch.LifecycleService), or to a testdb fixture that says why. A door kept for tests goes in shared/scripts/repolint/test-only-doors.txt with the reason it stays.", testOnlyDoors},
	{"text-files", "Fix the file content (often an editor round-trip), then re-add it.", textFiles},
}

// byRule is a comment rule's check: one scan answers all of them.
func byRule(name string) func(*tree) result {
	return func(t *tree) result { return commentResult(t, name) }
}

// git runs git in root and returns its stdout.
func git(root string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// listIndex parses `git ls-files -s --eol -z`: one record per path, holding
// "<mode> <oid> <stage>\t<eolinfo>\t<path>". Only regular files are read
// (`git grep` greps nothing else); every path is listed.
func listIndex(out []byte) (files []*file, regular map[string]bool, err error) {
	seen := map[string]bool{}
	regular = map[string]bool{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		head, rest, ok := strings.Cut(string(rec), "\t")
		eolinfo, path, ok2 := strings.Cut(rest, "\t")
		if !ok || !ok2 {
			return nil, nil, fmt.Errorf("git ls-files: unexpected record %q", rec)
		}
		if seen[path] { // an unmerged path has one record per stage
			continue
		}
		seen[path] = true
		mode, _, _ := strings.Cut(head, " ")
		regular[path] = mode == "100644" || mode == "100755"
		eol, _, _ := strings.Cut(eolinfo, " ")
		files = append(files, &file{path: path, eol: strings.TrimPrefix(eol, "i/")})
	}
	return files, regular, nil
}

// readAttrs fills each file's diff and text attributes from one
// `git check-attr -z --stdin` call, whose output is path, attribute, value
// triples.
func readAttrs(root string, files []*file) error {
	var in bytes.Buffer
	byPath := map[string]*file{}
	for _, f := range files {
		in.WriteString(f.path)
		in.WriteByte(0)
		byPath[f.path] = f
	}
	out, err := git(root, in.Bytes(), "check-attr", "-z", "--stdin", "diff", "text")
	if err != nil {
		return err
	}
	fields := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	if len(fields)%3 != 0 {
		return errors.New("git check-attr: output is not path/attribute/value triples")
	}
	for i := 0; i+2 < len(fields); i += 3 {
		f := byPath[string(fields[i])]
		if f == nil {
			continue
		}
		switch string(fields[i+1]) {
		case "diff":
			f.diff = string(fields[i+2])
		case "text":
			f.text = string(fields[i+2])
		}
	}
	return nil
}

// load lists the tracked files under root, their attributes, and the
// working-tree content of every regular file.
func load(root string) (*tree, error) {
	out, err := git(root, nil, "ls-files", "-s", "--eol", "-z")
	if err != nil {
		return nil, err
	}
	files, regular, err := listIndex(out)
	if err != nil {
		return nil, err
	}
	if err := readAttrs(root, files); err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for _, f := range files {
		if !regular[f.path] {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(f *file) {
			defer func() { <-sem; wg.Done() }()
			// A tracked file missing from the working tree is skipped, as
			// `git grep` skips it.
			f.data, _ = os.ReadFile(filepath.Join(root, filepath.FromSlash(f.path)))
		}(f)
	}
	wg.Wait()
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return &tree{root: root, files: files, hist: newHistory(root)}, nil
}

// binary is `git grep -I`'s test: the diff attribute decides when it is set
// (`binary` unsets it), and otherwise a NUL in the first 8000 bytes.
func (f *file) binary() bool {
	switch f.diff {
	case "unset":
		return true
	case "set":
		return false
	}
	head := f.data
	if len(head) > 8000 {
		head = head[:8000]
	}
	return bytes.IndexByte(head, 0) >= 0
}

// eachLine calls fn with every line of data and its 1-based number, the way
// `git grep -n` numbers them: split on \n, a \r kept.
func eachLine(data []byte, fn func(n int, line []byte)) {
	for n := 1; len(data) > 0; n++ {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			fn(n, data)
			return
		}
		fn(n, data[:i])
		data = data[i+1:]
	}
}

// run runs the rules (one, when only is not "") over t and prints them in
// order. It reports whether every rule was clean.
func run(t *tree, only string, w io.Writer) bool {
	var picked []rule
	for _, r := range rules {
		if only == "" || r.name == only {
			picked = append(picked, r)
		}
	}
	if len(picked) == 0 {
		fmt.Fprintf(w, "FAIL repolint  -  no rule is named %q\n", only)
		return false
	}
	results := make([]result, len(picked))
	var wg sync.WaitGroup
	for i, r := range picked {
		wg.Add(1)
		go func(i int, r rule) {
			defer wg.Done()
			results[i] = r.check(t)
		}(i, r)
	}
	wg.Wait()
	clean := true
	for i, r := range picked {
		if !report(w, r, results[i]) {
			clean = false
		}
	}
	return clean
}

// report prints one rule's result, at most maxShown findings, and reports
// whether it was clean.
func report(w io.Writer, r rule, res result) bool { return reportN(w, r, res, maxShown) }

// reportN is report with its own cap; 0 prints every finding.
func reportN(w io.Writer, r rule, res result, limit int) bool {
	if len(res.findings) == 0 {
		fmt.Fprintf(w, "ok   %s (%s)\n", r.name, res.ok)
		return true
	}
	fs := res.findings
	sort.SliceStable(fs, func(i, j int) bool {
		if fs[i].File != fs[j].File {
			return fs[i].File < fs[j].File
		}
		return fs[i].Line < fs[j].Line
	})
	for i, f := range fs {
		if limit > 0 && i == limit {
			fmt.Fprintf(w, "FAIL %s  ...  and %d more\n", r.name, len(fs)-limit)
			break
		}
		fmt.Fprintf(w, "FAIL %s  %s  %s\n", r.name, f.where(), f.Why)
		if f.Detail != "" {
			for _, l := range strings.Split(strings.TrimRight(f.Detail, "\n"), "\n") {
				fmt.Fprintf(w, "         %s\n", l)
			}
		}
	}
	fmt.Fprintf(w, "     %s\n", r.hint)
	return false
}

func main() {
	root := flag.String("root", ".", "the repo root")
	only := flag.String("rule", "", "run only the rule of this name")
	docs := flag.Bool("docs", false, "read the in-scope docs instead of Go comments: comment-references only")
	backlog := flag.Bool("backlog", false, "rewrite comment-backlog.txt to the counts the held files hold now")
	flag.Parse()
	t, err := load(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "repolint:", err)
		os.Exit(2)
	}
	if *backlog {
		if err := writeBacklog(t, func(f string, a ...any) { fmt.Printf(f, a...) }); err != nil {
			fmt.Fprintln(os.Stderr, "repolint:", err)
			os.Exit(2)
		}
		return
	}
	clean := false
	if *docs {
		clean = runDocs(t, os.Stdout)
	} else {
		clean = run(t, *only, os.Stdout)
	}
	if !clean {
		os.Exit(1)
	}
}
