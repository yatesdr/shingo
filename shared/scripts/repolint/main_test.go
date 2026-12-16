package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// Every probe below that a rule must fire on is ASSEMBLED at run time, so this
// file passes the rules it tests: the repolint reads it like every other
// tracked file.

func dq(a, b, c, d int) string  { return fmt.Sprintf("%d.%d.%d.%d", a, b, c, d) }
func marker(c string) string    { return strings.Repeat(c, 7) }
func lines(ls ...string) string { return strings.Join(ls, "\n") + "\n" }

// treeOf is an in-memory tree of path, content pairs, every file a
// text-attributed lf file with no diff attribute.
func treeOf(pairs ...string) *tree {
	t := &tree{root: ".", hist: &memHistory{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		t.files = append(t.files, &file{path: pairs[i], eol: "lf", text: "set", diff: "unspecified", data: []byte(pairs[i+1])})
	}
	sort.Slice(t.files, func(i, j int) bool { return t.files[i].path < t.files[j].path })
	return t
}

// withHist gives a tree a history to compare with.
func withHist(t *tree, h *memHistory) *tree {
	t.hist = h
	return t
}

// with sets one file's attributes.
func with(t *tree, path, eol, text, diff string) *tree {
	for _, f := range t.files {
		if f.path == path {
			f.eol, f.text, f.diff = eol, text, diff
		}
	}
	return t
}

func wheres(fs []Finding) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, f.where())
	}
	sort.Strings(out)
	return out
}

func ruleNamed(name string) (rule, bool) {
	for _, r := range rules {
		if r.name == name {
			return r, true
		}
	}
	return rule{}, false
}

// ruleCase is one tree a rule runs over and the findings it must report.
type ruleCase struct {
	rule, name string
	tree       func(t *testing.T) *tree
	want       []string // where() of each finding, sorted
}

func fixed(tr *tree) func(*testing.T) *tree { return func(*testing.T) *tree { return tr } }

func plantCases() []ruleCase {
	// The guard's own probes: each bad line fires once, no good line fires.
	bad := []string{dq(10, 0, 0, 5), dq(10, 255, 1, 9), dq(172, 16, 0, 1), dq(172, 31, 255, 254),
		dq(192, 168, 0, 1), dq(192, 168, 2, 30), "url http://" + dq(10, 1, 2, 3) + ":8080/x",
		dq(192, 168, 1, 7) + " then " + dq(10, 9, 9, 9)}
	good := []string{dq(192, 168, 1, 76), dq(192, 0, 2, 1), dq(198, 51, 100, 7), dq(203, 0, 113, 9),
		dq(172, 15, 0, 1), dq(172, 32, 0, 1), dq(127, 0, 0, 1), dq(110, 1, 2, 3),
		"v1." + dq(10, 0, 0, 1), dq(10, 1, 2, 3) + ".4", dq(10, 1, 2, 300)}
	var want []string
	for i := range bad {
		want = append(want, fmt.Sprintf("bad.txt:%d", i+1))
	}
	return []ruleCase{
		{"plant-addresses", "the guard's probes", fixed(treeOf("bad.txt", lines(bad...), "good.txt", lines(good...))), want},
		{"plant-addresses", "two on one line, one per address", fixed(treeOf("a.md", dq(10, 0, 0, 1)+", "+dq(172, 20, 0, 1)+".\n")),
			[]string{"a.md:1", "a.md:1"}},
		{"plant-addresses", "binary files are skipped, as git grep -I skips them", fixed(with(treeOf(
			"blob.dat", "\x00"+dq(10, 0, 0, 5)+"\n", "pic.png", dq(10, 0, 0, 5)+"\n"), "pic.png", "-text", "unset", "unset")), []string{}},
	}
}

func syntheticCases() []ruleCase {
	fire := []string{
		fmt.Sprintf("%s-%s.%s", "74577", "6SA0A", "06"), // shape
		fmt.Sprintf("%s-%s.%s", "40421", "RVJ56", "37"),
		fmt.Sprintf(`%s-%s\.%s`, "76683", "6TA0A", "06"),            // shape, dot escaped as in a JS regex
		fmt.Sprintf("'%s-%s-%s%s'", "PART", "74577", "6SA0A", "06"), // no-dot
		fmt.Sprintf("%s-%s%s", "40421", "RVJ56", "37"),
		fmt.Sprintf("%s-%s.%s", "PART1", "6SA0A", "06"), // prefix
		fmt.Sprintf("%s-%s.%s", "SNF2", "6SA0A", "06"),
		fmt.Sprintf(`%s-%s\.%s`, "X", "6TA0A", "06"),
		fmt.Sprintf("MES_%s_Line_2.Prod_Counter_01", "P42"), // struct
		fmt.Sprintf("MES_%s_X", "P7"),
	}
	quiet := []string{"20060102-150405", "SYN-PART07A.06", "SYN-A-P007", "PLN_01", "Press B4", "SYN-PART02B.06",
		"MES_Press_A1", "MES_400Ton.Prod_Counter_01", "MES_OtherLine_Process", "MES_PX_1"}
	var want []string
	for i := range fire {
		want = append(want, fmt.Sprintf("fire.go:%d", i+1))
	}
	return []ruleCase{
		{"synthetic-part-numbers", "the guard's probes", fixed(treeOf("fire.go", lines(fire...), "quiet.go", lines(quiet...))), want},
		{"synthetic-part-numbers", "binary files are read; png, jpg and pdf are not", fixed(treeOf(
			"blob.bin", "\x00\n"+fire[0]+"\n", "a.png", fire[0], "a.jpg", fire[0], "a.pdf", fire[0])), []string{"blob.bin:2"}},
	}
}

func swapCases() []ruleCase {
	goTree := treeOf(
		"shingo-core/x/a.go", lines(
			`if m == "two_robot" {`,
			`// a comment naming "two_robot" is exempt`,
			`x := "simple" // a trailing comment is not`,
			`u := "http://h/" + "sequential" // the guard drops any line with a URL`,
			`m = "two_robot_press_index"`),
		"shingo-core/x/a_test.go", `m := "two_robot"`+"\n",
		"protocol/swap_mode.go", `SwapModeTwoRobot SwapMode = "two_robot"`+"\n",
		"shared/x.go", `m := "two_robot"`+"\n",
		"integration/y.go", `m := "manual_swap"`+"\n")
	jsTree := treeOf(
		"shingo-edge/www/static/operator-station/operator-modal.js", "if (m === 'two_robot') {}\n",
		"shingo-edge/www/static/operator-station/composer-model.js", "const m = 'two_robot';\n",
		"shingo-edge/www/static/operator-station/operator-render.js", "if (m === 'manual_swap') {}\n",
		"shingo-core/www/static/pages/other.js", "if (m === \"manual_swap\") {}\nconst s = `sequential`;\n",
		"shingo-core/www/static/pages/test-orders.js", "const m = 'simple';\n",
		"shingo-core/www/static/x.test.js", "const m = 'simple';\n",
		"shingo-core/node_modules/lib/a.js", "const m = 'simple';\n",
		"shared/www/a.js", "const m = 'simple';\n")
	return []ruleCase{
		{"swap-mode-literals", "Go", fixed(goTree), []string{"integration/y.go:1", "shingo-core/x/a.go:1", "shingo-core/x/a.go:3", "shingo-core/x/a.go:5"}},
		{"swap-mode-literals", "JavaScript", fixed(jsTree), []string{"shingo-core/www/static/pages/other.js:1",
			"shingo-core/www/static/pages/other.js:2", "shingo-edge/www/static/operator-station/operator-modal.js:1"}},
	}
}

func conflictCases() []ruleCase {
	text := lines(marker("<")+" HEAD", marker("|")+" base", marker("="), marker(">")+" theirs", marker("<"),
		strings.Repeat("=", 8), marker("<")+"x", " "+marker("="), marker("=")+"\r")
	return []ruleCase{
		{"conflict-markers", "marker lines", fixed(treeOf("CHANGELOG.md", text)),
			[]string{"CHANGELOG.md:1", "CHANGELOG.md:2", "CHANGELOG.md:3", "CHANGELOG.md:4", "CHANGELOG.md:5"}},
		{"conflict-markers", "binary files are skipped", fixed(with(treeOf("blob.dat", "\x00\n"+marker("=")+"\n",
			"a.ico", marker("=")+"\n"), "a.ico", "-text", "unset", "unset")), []string{}},
	}
}

func textFileCases() []ruleCase {
	tr := treeOf("bad.go", "", "favicon.ico", "", "x.txt", "", "ok.go", "")
	with(tr, "bad.go", "-text", "set", "unspecified")
	with(tr, "favicon.ico", "-text", "unset", "unset")
	with(tr, "x.txt", "-text", "auto", "unspecified") // text=auto is not "set"
	return []ruleCase{{"text-files", "a text-attributed file indexed -text", fixed(tr), []string{"bad.go"}}}
}

func pathCaseCases() []ruleCase {
	return []ruleCase{
		{"path-case", "two files, two directories, a file and a directory", fixed(treeOf(
			"docs/README.md", "", "docs/Readme.md", "", // the second in index order is named
			"Web/a.js", "", "web/b.js", "", // two directories that are one on Windows
			"NOTES", "", "notes/x.md", "", // a file and a directory
			"ok/a.md", "", "ok/b.md", "")),
			[]string{"docs/Readme.md", "notes", "web"}},
		{"path-case", "names that differ by more than case", fixed(treeOf(
			"a/b.go", "", "a/c.go", "", "A.md", "", "a.go", "")), []string{}},
	}
}

func commentRefCases() []ruleCase {
	goTree := treeOf(
		"shingo-core/dispatch/compound.go", strings.Repeat("x\n", 100),
		"shingo-core/c.go", lines(
			"// compound.go:90 names a line that exists",
			"// nosuch.go:1 names a file that does not",
			"\t// dispatch/compound.go:60-64, an indented range",
			"x := 1 // compound.go:7,9, a trailing comment",
			"/* a block comment",
			"   cites docs/x.md:12 */",
			"var y = 1 /* q.sql:3 */ // z.yml:4",
			"// shingo-core/dispatch/compound.go:100 and compound.go:100, two on a line",
			`var s = "compound.go:90 in a string is data"`,
			"var r = `",
			"// compound.go:90 in a raw string is data",
			"`",
			"// TestX, compound.go's Name, foo.go:bar and 10:30 cite no line"),
		"scripts/tool.go", "// tool.go:1 outside the five modules\n",
		"docs/notes.md", "compound.go:90 in a doc is -docs' to read\n",
		"shingo-core/w/x.txt", "// compound.go:90 in a text file\n")
	jsTree := treeOf(
		"shingo-edge/www/static/a.js", lines(
			"// a.js:1 in a line comment",
			"const s = 'b.js:2 // in a string';",
			"const t = `c.js:3 ${f(/* d.js:4 */ 1)} e.js:5`;",
			`const r = /f.js:6\/\/x/; // g.js:7`,
			"x = a / b; // h.css:8",
			"/*",
			" * i.html:9",
			" */",
			"test('j.js:10 in a title is a string', () => {});",
			"const u = 'http://host/k.js:11';",
			`const v = "l.js:12 \" // still a string";`),
		"shingo-core/www/templates/p.html", lines(
			"<!-- a.html:1 in a comment -->",
			"{{/* b.go:2 in a template comment */}}",
			"<script>const s = 'c.js:3';</script>",
			"<p>d.js:4 in copy</p>"),
		"shingo-core/www/node_modules/lib/x.js", "// a.js:1 in a dependency\n")
	return []ruleCase{
		{"comment-references", "every cite in a Go comment fires, resolvable or not; strings do not", fixed(goTree),
			[]string{"scripts/tool.go:1", "shingo-core/c.go:1", "shingo-core/c.go:2", "shingo-core/c.go:3", "shingo-core/c.go:4",
				"shingo-core/c.go:6", "shingo-core/c.go:7", "shingo-core/c.go:7", "shingo-core/c.go:8", "shingo-core/c.go:8"}},
		{"comment-references", "JavaScript comments, and all of an HTML file", fixed(jsTree),
			[]string{"shingo-core/www/templates/p.html:1", "shingo-core/www/templates/p.html:2", "shingo-core/www/templates/p.html:3",
				"shingo-core/www/templates/p.html:4", "shingo-edge/www/static/a.js:1", "shingo-edge/www/static/a.js:3",
				"shingo-edge/www/static/a.js:4", "shingo-edge/www/static/a.js:5", "shingo-edge/www/static/a.js:7"}},
	}
}

// TestCommentReferences_NamesTheFix: the finding says what to write instead.
func TestCommentReferences_NamesTheFix(t *testing.T) {
	res := commentReferences(treeOf("shingo-core/c.go", "// compound.go:90\n"))
	if len(res.findings) != 1 || !strings.Contains(res.findings[0].Why, "cite the symbol") {
		t.Fatalf("want one finding that says to cite the symbol, got %v", res.findings)
	}
}

func expiryCases() []ruleCase {
	decl := "package x\n\ntype Engine struct{ inner int }\n\nfunc (e *Engine) flip() {}\n\nfunc Free() {}\n\ntype Doer interface{ Do() }\n"
	pins := "package y\n\n" + lines(
		"// EXPIRY: when Free is gone",
		"// EXPIRY: when x.Free is gone",
		"// EXPIRY: when `Engine.flip` is gone",
		"// EXPIRY: when (*Engine).flip() is gone",
		"// EXPIRY: when x.Engine.inner is gone",
		"// EXPIRY: when Doer.Do is gone",
		"// EXPIRY: when",
		"// x.Free is gone, read across the wrap",
		"// EXPIRY: when Missing is gone",
		"// EXPIRY: when y.Free is gone",
		"// EXPIRY: when Engine.gone is gone",
		"// EXPIRY: when the docs change, which is prose",
		"var _ = 1")
	// testdata is not built, so what it declares does not keep a pin alive.
	stale := "package x\n\nfunc Missing() {}\n"
	alwaysDead := []string{"shingo-edge/y/pin.go:11", "shingo-edge/y/pin.go:12", "shingo-edge/y/pin.go:13"}
	return []ruleCase{
		{"expiry", "the symbol is declared: only the pins on undeclared ones fire",
			fixed(treeOf("shingo-core/x/a.go", decl, "shingo-edge/y/pin.go", pins, "shingo-core/x/testdata/t.go", stale)), alwaysDead},
		{"expiry", "the symbol is deleted: its pins fire in the same run",
			fixed(treeOf("shingo-core/x/a.go", strings.Replace(decl, "func Free() {}\n", "", 1), "shingo-edge/y/pin.go", pins)),
			append([]string{"shingo-edge/y/pin.go:3", "shingo-edge/y/pin.go:4", "shingo-edge/y/pin.go:9"}, alwaysDead...)},
	}
}

func serialCases() []ruleCase {
	scope := lines("# the scope file", "package app/eng", "package app/store",
		"unaudited app/eng TestOld", "unaudited app/eng TestOldNowParallel", "unaudited app/eng TestGone",
		"unaudited app/web TestElsewhere", "bogus line")
	mark := "// " + "serial: "
	eng := "package eng\n\nimport \"testing\"\n\n" + lines(
		"func TestNew(t *testing.T) {}", // 5: serial, unmarked, unlisted
		"",
		"// TestDoc says why in its doc comment's last line.",
		mark+"it sets the process clock",
		"func TestMarked(t *testing.T) {}",
		"",
		mark,
		"func TestNoReason(t *testing.T) {}", // 12
		"",
		mark+"stale",
		"func TestMarkedButParallel(t *testing.T) { t.Parallel() }", // 15
		"",
		mark+"a blank line breaks it",
		"",
		"func TestGap(t *testing.T) {}", // 19
		"",
		"func TestPar(tt *testing.T) {",
		"\ttt.Parallel()",
		"}",
		"",
		"func TestOnlySubtestsParallel(t *testing.T) {", // 25
		"\tt.Run(\"a\", func(t *testing.T) { t.Parallel() })",
		"}",
		"",
		"func TestOld(t *testing.T) {}",
		"",
		"func TestOldNowParallel(t *testing.T) { t.Parallel() }",
		"",
		"func TestMain(m *testing.M) {}",
		"func helper(t *testing.T)       {}",
		"func TestBench(b *testing.B)    {}",
		"type x struct{}",
		"func (x) TestMethod(t *testing.T) {}")
	return []ruleCase{
		{"serial-tests", "unmarked, unreasoned, contradicted, gapped and stale lines fire; marked, parallel and listed pass",
			fixed(treeOf(serialScopeFile, scope,
				"app/eng/a_test.go", eng,
				"app/eng/sub/b_test.go", "package sub\n\nimport \"testing\"\n\nfunc TestNotInScope(t *testing.T) {}\n",
				"app/web/c_test.go", "package web\n\nimport \"testing\"\n\nfunc TestElsewhere(t *testing.T) {}\n",
				"app/store/d_test.go", "package store\n\nimport \"testing\"\n\nfunc TestStoreSerial(t *testing.T) {}\n",
				"app/store/e.go", "package store\n\nimport \"testing\"\n\nfunc TestNotATestFile(t *testing.T) {}\n")),
			[]string{"app/eng/a_test.go:12", "app/eng/a_test.go:15", "app/eng/a_test.go:19", "app/eng/a_test.go:25",
				"app/eng/a_test.go:5", "app/store/d_test.go:5",
				serialScopeFile + ":5", serialScopeFile + ":6", serialScopeFile + ":7", serialScopeFile + ":8"}},
		{"serial-tests", "no scope file is a finding, not a pass", fixed(treeOf("app/eng/a_test.go", eng)),
			[]string{serialScopeFile}},
		{"serial-tests", "a line new since the list's first commit fires; a package that joins brings its own", fixed(withHist(treeOf(
			serialScopeFile, lines("package app/eng", "package app/web", "unaudited app/eng TestOld", "unaudited app/web TestElsewhere"),
			"app/eng/a_test.go", "package eng\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {}\n",
			"app/web/c_test.go", "package web\n\nimport \"testing\"\n\nfunc TestElsewhere(t *testing.T) {}\n"),
			&memHistory{added: map[string][2]string{serialScopeFile: {"c0ffee00", "package app/eng\n"}}})),
			[]string{serialScopeFile + ":3"}},
	}
}

func costCases() []ruleCase {
	mark := "// " + "cost:"
	list := lines("# the list",
		"over app/eng TestListed 12.5 it seeds a whole plant", // 2
		"over app/eng TestListedAndMarked 30.0 it walks the plant",
		"over app/eng TestGone 11.0 it was renamed",
		"over app/eng TestListed 12.5 named again", // 5
		"over app/eng TestNoReason 12.5",
		"over app/eng TestBadSeconds abc a reason",
		"over app/eng TestUnestablished 15.0 "+costUnestablished+": nothing in the test says", // 8
		"bogus line")
	eng := "package eng\n\nimport \"testing\"\n\n" + lines(
		"// TestMarked's doc comment says why, on any of its lines.", // 5
		mark+" it walks a plant",
		"func TestMarked(t *testing.T) {}",
		"",
		mark, // 9: no reason
		"func TestEmpty(t *testing.T) {}",
		"",
		mark+" a blank line breaks it", // 12
		"",
		"func TestGap(t *testing.T) {}",
		"",
		"// helper is not a test.",
		mark+" on a helper", // 17
		"func helper(t *testing.T) {}",
		"",
		"func TestBody(t *testing.T) {",
		"\t"+mark+" inside a body", // 21
		"}",
		"",
		mark+" its reason moved to the test", // 24
		"func TestListedAndMarked(t *testing.T) {}",
		"",
		"func TestListed(t *testing.T)        {}",
		"func TestUnestablished(t *testing.T) {}",
		"func TestBadSeconds(t *testing.T)    {}")
	return []ruleCase{
		{"test-costs", "misplaced and empty markers and bad, stale or superseded list lines fire; marked and listed tests pass",
			fixed(treeOf(costListFile, list, "app/eng/a_test.go", eng,
				"app/eng/b.go", "package eng\n\n"+mark+" not a test file\nfunc TestNotInATestFile() {}\n")),
			[]string{"app/eng/a_test.go:9", "app/eng/a_test.go:12", "app/eng/a_test.go:17", "app/eng/a_test.go:21",
				costListFile + ":3", costListFile + ":4", costListFile + ":5", costListFile + ":6", costListFile + ":7",
				costListFile + ":9"}},
		{"test-costs", "no list is a finding, not a pass", fixed(treeOf("app/eng/a_test.go", eng)),
			[]string{costListFile}},
		{"test-costs", "a line new since the base fires", fixed(withHist(treeOf(
			costListFile, lines("over app/eng TestListed 12.5 it seeds a plant", "over app/eng TestNew 11.0 a new test"),
			"app/eng/a_test.go", "package eng\n\nimport \"testing\"\n\nfunc TestListed(t *testing.T) {}\nfunc TestNew(t *testing.T) {}\n"),
			&memHistory{base: map[string]string{costListFile: "over app/eng TestListed 12.5 it seeds a plant\n"}})),
			[]string{costListFile + ":2"}},
	}
}

func busCases() []ruleCase {
	list := lines("# the list",
		"site shingo-core/engine/wiring.go:wireEventHandlers the engine's own reactions",
		"site shingo-edge/www/sse.go:SetupEngineListeners the web layer's own",
		"site shingo-edge/engine/sim_op.go:StartSimOperator the sim build's operator",
		"site shingo-core/engine/gone.go:wireGone it was renamed", // 5: no longer in the tree
		"site shingo-core/engine/wiring.go:wireEventHandlers named again",
		"site shingo-core/engine/x.go:noReason",
		"bogus line")
	core := "package engine\n\n" + lines(
		"func (e *Engine) wireEventHandlers() {",
		"\teventbus.SubscribeTyped(e.Events, func(evt Ev) { e.x() }, EventA)",
		"\te.Events.SubscribeTypes(e.h, EventB)",
		"}",
		"",
		"func (e *Engine) wireNew() {",
		"\tif e.on {",
		"\t\te.Events.Subscribe(func(evt Event) {})", // 10: the new site, named at its first subscription
		"\t}",
		"}")
	tr := treeOf(busSiteList, list,
		"shingo-core/engine/wiring.go", core,
		// The Kafka clients' Subscribe takes a topic and a handler.
		"shingo-core/messaging/client.go", "package messaging\n\nfunc (c *Client) restore() { c.Subscribe(topic, handler) }\n",
		"shingo-edge/www/sse.go", "package www\n\nfunc (h *EventHub) SetupEngineListeners(eng *engine.Engine) {\n\teng.Events.Subscribe(func(evt engine.Event) {})\n}\n",
		"shingo-edge/engine/sim_op.go", "//go:build sim\n\npackage engine\n\nfunc (e *Engine) StartSimOperator() { e.Events.SubscribeTypes(op.on, EventD) }\n",
		// Tests, testdata and the other modules are not read.
		"shingo-core/engine/a_test.go", "package engine\n\nfunc TestX(t *testing.T) { e.Events.SubscribeTypes(rec, EventA) }\n",
		"shingo-core/engine/testdata/b.go", "package b\n\nfunc f() { bus.SubscribeTypes(h, A) }\n",
		"protocol/eventbus/payload.go", "package eventbus\n\nfunc SubscribeTyped() { bus.SubscribeTypes(h, A) }\n")
	return []ruleCase{
		{"bus-subscriptions", "an unlisted site, and gone, doubled, unreasoned and unknown lines fire; listed sites, Kafka, tests and testdata pass",
			fixed(tr), []string{"shingo-core/engine/wiring.go:10",
				busSiteList + ":5", busSiteList + ":6", busSiteList + ":7", busSiteList + ":8"}},
		{"bus-subscriptions", "no list is a finding, not a pass", fixed(treeOf("shingo-core/engine/wiring.go", core)),
			[]string{busSiteList}},
	}
}

func goroutineCases() []ruleCase {
	list := lines("# the list",
		"scope shingo-core/engine",
		"scope shingo-core/dispatch",
		"go shingo-core/engine/wiring.go:wire 2 the e-mail sends", // the tree has 3: fires at the tree
		"AfterFunc shingo-core/engine/wiring.go:wire 1 the fault timer",
		"go shingo-core/engine/stop.go:stopBounded 1 Stop's own waiter",
		"go shingo-core/engine/gone.go:gone 1 it was renamed", // 7
		"go shingo-core/engine/stop.go:stopBounded 1 named again",
		"go shingo-core/engine/x.go:f two not a number",
		"scope shingo-core/engine extra",
		"go shingo-core/engine/y.go:g 1") // 11: no reason
	wiring := "package engine\n\n" + lines(
		"func (e *Engine) wire() {",
		"\te.sub(func() { go func() { e.n.Send() }() })", // 4
		"\te.sub(func() { go func() { e.n.Send() }() })",
		"\te.sub(func() { go e.n.Send() })",
		"\tt := time.AfterFunc(d, func() {})",
		"}")
	dispatch := "package eta\n\n" + lines(
		"func (d *D) redrive() {",
		"\tgo d.advance()", // 4: in a function the list does not name
		"}",
		"var t = clk.AfterFunc(d, f)") // 6: at package level
	tr := treeOf(goroutineList, list,
		"shingo-core/engine/wiring.go", wiring,
		"shingo-core/engine/stop.go", "package engine\n\nfunc (e *Engine) stopBounded() { go func() { e.wait() }() }\n",
		"shingo-core/dispatch/eta/loop.go", dispatch,
		// Tests, testdata and directories out of scope are not read.
		"shingo-core/engine/a_test.go", "package engine\n\nfunc TestX(t *testing.T) { go f() }\n",
		"shingo-core/engine/testdata/b.go", "package b\n\nfunc f() { go g() }\n",
		"shingo-core/www/c.go", "package www\n\nfunc f() { go g(); time.AfterFunc(d, h) }\n")
	return []ruleCase{
		{"bare-goroutines", "unlisted and over-count sites fire at the tree; gone, doubled, uncounted, unreasoned and misshapen lines fire at the list",
			fixed(tr), []string{"shingo-core/dispatch/eta/loop.go:4", "shingo-core/dispatch/eta/loop.go:6", "shingo-core/engine/wiring.go:4",
				goroutineList + ":7", goroutineList + ":8", goroutineList + ":9", goroutineList + ":10", goroutineList + ":11"}},
		{"bare-goroutines", "no scope line reads nothing, and says so", fixed(treeOf(goroutineList,
			"go shingo-core/engine/stop.go:stopBounded 1 Stop's own waiter\n", "shingo-core/engine/wiring.go", wiring)),
			[]string{goroutineList}},
		{"bare-goroutines", "no list is a finding, not a pass", fixed(treeOf("shingo-core/engine/wiring.go", wiring)),
			[]string{goroutineList}},
	}
}

func doorCases() []ruleCase {
	list := lines("# the list",
		"door shingo-core/store DB.Kept a fixture door, and why it stays",
		"door shingo-core/store DB.Used it had no caller", // 3: it has a product caller now
		"door shingo-core/store DB.Gone it was deleted",
		"door shingo-core/store DB.Kept named again",
		"door shingo-core/store DB.NoReason",
		"bogus")
	facade := "package store\n\n" + lines(
		"func (db *DB) Used() error       { return nil }",
		"func (db *DB) TestOnly() error   { return nil }", // 4
		"func (db *DB) Dead() error       { return nil }",
		"func (db *DB) Kept() error       { return nil }",
		"func (db *DB) Fixture() error    { return nil }", // 7: only a test-support package calls it
		"func (db *DB) Shadowed() error   { return nil }", // another type's method has the name: it reads as called
		"func (db *DB) unexported() error { return nil }",
		"func Helper()                    {}") // the facade's own funcs are not doors
	tr := treeOf(doorList, list,
		"shingo-core/go.mod", "module shingocore\n",
		"shingo-edge/go.mod", "module shingoedge\n",
		"shingo-core/store/orders.go", facade,
		"shingo-core/store/orders/orders.go", "package orders\n\n"+lines(
			"func Live()      {}",
			"func Lonely()    {}",
			"func OnlyTests() {}", // 5
			"func caller()    { Lonely() }"),
		"shingo-core/store/internal/helpers/h.go", "package helpers\n\nfunc Internal() {}\n",
		"shingo-core/messaging/m.go", "package messaging\n\nfunc (c *Client) Shadowed() {}\n",
		"shingo-core/dispatch/d.go", "package dispatch\n\nimport (\n\t\"shingocore/store\"\n\t\"shingocore/store/orders\"\n)\n\n"+
			"func run(db *store.DB, c *Client) { db.Used(); orders.Live(); c.Shadowed(); x.Cross() }\n",
		"shingo-core/dispatch/d_test.go", "package dispatch\n\nimport \"shingocore/store/orders\"\n\n"+
			"func TestX(t *testing.T) { db.TestOnly(); db.Shadowed(); orders.OnlyTests() }\n",
		"shingo-core/internal/testdb/t.go", "package testdb\n\nfunc F(db *store.DB) { db.Fixture() }\n",
		"integration/x/x_test.go", "package x\n\nfunc TestY(t *testing.T) { db.Kept() }\n",
		// A Core call of the name is no caller of the Edge's door.
		"shingo-edge/store/s.go", "package store\n\nfunc (db *DB) Cross() {}\n")
	return []ruleCase{
		{"test-only-doors", "unlisted test-only and dead doors fire, in both modules; listed, product-called, shadowed and internal ones pass; stale lines fire",
			fixed(tr), []string{"shingo-core/store/orders.go:4", "shingo-core/store/orders.go:5", "shingo-core/store/orders.go:7",
				"shingo-core/store/orders/orders.go:5", "shingo-edge/store/s.go:3",
				doorList + ":3", doorList + ":4", doorList + ":5", doorList + ":6", doorList + ":7"}},
		{"test-only-doors", "no list is a finding, not a pass", fixed(treeOf("shingo-core/store/orders.go", facade)),
			[]string{doorList}},
		{"test-only-doors", "an UNAUDITED line new since the base fires; a door kept on purpose may join with its reason", fixed(withHist(treeOf(
			doorList, lines("door shingo-core/store DB.Kept a fixture door, and why it stays",
				"door shingo-core/store DB.TestOnly UNAUDITED", "door shingo-core/store DB.Fixture the fixture door, kept on purpose"),
			"shingo-core/go.mod", "module shingocore\n",
			"shingo-core/store/orders.go", "package store\n\n"+lines(
				"func (db *DB) Kept() error     { return nil }",
				"func (db *DB) TestOnly() error { return nil }",
				"func (db *DB) Fixture() error  { return nil }"),
			"shingo-core/store/orders_test.go", "package store\n\nfunc TestX(t *testing.T) { db.Kept(); db.TestOnly(); db.Fixture() }\n"),
			&memHistory{base: map[string]string{doorList: "door shingo-core/store DB.Kept a fixture door, and why it stays\n"}})),
			[]string{doorList + ":2"}},
	}
}

func closedCases() []ruleCase {
	list := lines("# the list",
		"closed shingo-edge/store DB.Seat a facade writer",
		"closed shingo-edge/store/processes Stmt the statement under it",
		"closed shingo-core/service BinService.Arrive a method writer",
		"closed shingo-edge/store DB.Gone deleted", // 5: not declared
		"caller shingo-edge/store DB.Seat shingo-edge/engine/a_test.go 2",
		"caller shingo-edge/store DB.Seat shingo-edge/engine/b_test.go 3",    // 7: it has 1
		"caller shingo-edge/store DB.Nope shingo-edge/engine/a_test.go 1",    // 8: no such closed door
		"caller shingo-edge/store DB.Seat shingo-edge/engine/x_test.go many") // 9: no count
	tr := treeOf(closedList, list,
		"shingo-core/go.mod", "module shingocore\n",
		"shingo-edge/go.mod", "module shingoedge\n",
		// The facade's own call of its statement is no caller.
		"shingo-edge/store/s.go", "package store\n\nimport \"shingoedge/store/processes\"\n\nfunc (db *DB) Seat() error { return processes.Stmt() }\n",
		"shingo-edge/store/processes/p.go", "package processes\n\nfunc Stmt() error { return nil }\n",
		"shingo-edge/engine/a_test.go", "package engine\n\nfunc TestA(t *testing.T) { db.Seat(); db.Seat() }\n",
		"shingo-edge/engine/b_test.go", "package engine\n\nfunc TestB(t *testing.T) { db.Seat() }\n",
		"shingo-edge/engine/c_test.go", "package engine\n\nimport \"shingoedge/store/processes\"\n\nfunc TestC(t *testing.T) { processes.Stmt() }\n", // 5
		"shingo-edge/engine/e.go", "package engine\n\nfunc run() { db.Seat() }\n", // 3: a product call
		"shingo-core/service/bin.go", "package service\n\nfunc (s *BinService) Arrive() {}\n",
		// A method door is called by a selector on a value, not by pkg.Name.
		"shingo-core/service/bin_test.go", "package service\n\nimport \"shingocore/store/orders\"\n\nfunc TestS(t *testing.T) { orders.Arrive(); svc.Arrive() }\n")
	hist := func(base, now string, a int) *tree {
		calls := strings.Repeat("db.Seat(); ", a)
		return withHist(treeOf(closedList, now,
			"shingo-edge/go.mod", "module shingoedge\n",
			"shingo-edge/store/s.go", "package store\n\nfunc (db *DB) Seat() error { return nil }\n",
			"shingo-edge/engine/a_test.go", "package engine\n\nfunc TestA(t *testing.T) { "+calls+"}\n",
			"shingo-edge/engine/d_test.go", "package engine\n\nfunc TestD(t *testing.T) { db.Seat() }\n"),
			&memHistory{base: map[string]string{closedList: base}})
	}
	closedSeat := "closed shingo-edge/store DB.Seat a facade writer"
	return []ruleCase{
		{"closed-doors", "a product call, an unlisted caller, a count that is not exact, a gone door and a bad line fire; a facade over its statement and a pkg.Name selector do not",
			fixed(tr), []string{closedList + ":5", closedList + ":7", closedList + ":8", closedList + ":9",
				"shingo-edge/engine/e.go:3", "shingo-edge/engine/c_test.go:5", "shingo-core/service/bin_test.go:5"}},
		{"closed-doors", "no list is a finding, not a pass", fixed(treeOf("shingo-edge/store/s.go", "package store\n")),
			[]string{closedList}},
		{"closed-doors", "a caller line new since the base, or a count above the base's, fires", fixed(hist(
			lines(closedSeat, "caller shingo-edge/store DB.Seat shingo-edge/engine/a_test.go 2"),
			lines(closedSeat, "caller shingo-edge/store DB.Seat shingo-edge/engine/a_test.go 3",
				"caller shingo-edge/store DB.Seat shingo-edge/engine/d_test.go 1"), 3)),
			[]string{closedList + ":2", closedList + ":3"}},
		{"closed-doors", "a count lowered since the base passes", fixed(hist(
			lines(closedSeat, "caller shingo-edge/store DB.Seat shingo-edge/engine/a_test.go 2",
				"caller shingo-edge/store DB.Seat shingo-edge/engine/d_test.go 1"),
			lines(closedSeat, "caller shingo-edge/store DB.Seat shingo-edge/engine/a_test.go 1",
				"caller shingo-edge/store DB.Seat shingo-edge/engine/d_test.go 1"), 1)),
			nil},
	}
}

// jsTree writes path, content pairs under a temp root, as node reads them from
// disk. Without node it skips; the rule's own missing-node failure has its
// own test. PIN: TestJSParse_MissingNodeFails
func jsTree(pairs ...string) func(*testing.T) *tree {
	return func(t *testing.T) *tree {
		if _, err := exec.LookPath(nodeBin); err != nil {
			t.Skip("node is not on PATH")
		}
		tr := treeOf(pairs...)
		tr.root = t.TempDir()
		for _, f := range tr.files {
			p := filepath.Join(tr.root, filepath.FromSlash(f.path))
			testutil.MustNoErr(t, os.MkdirAll(filepath.Dir(p), 0o755), "")
			testutil.MustNoErr(t, os.WriteFile(p, f.data, 0o644), "")
		}
		return tr
	}
}

func jsCases() []ruleCase {
	return []ruleCase{{"js-parse", "a stray brace fails both grammars; module, classic and CommonJS files pass", jsTree(
		"bad.js", "export const a = 1;\n}\n",
		"esm.js", "import x from './y.js';\nexport default x;\nawait Promise.resolve();\n",
		"classic.js", "with (Math) { abs(-1); }\nvar o = 010;\n",
		"cjs.js", "return module.exports;\n",
		"bang.js", "#!/usr/bin/env node\nconsole.log(1);\n",
		"lib/node_modules/dep.js", "}\n"), []string{"bad.js:2"}},
		{"js-undeclared", "a name no scope declares fires; hoisting, patterns, page and browser globals, tests and vendor pass", jsTree(
			// A caller's parameter read in a function it was never passed to.
			"app/www/static/pages/bad.js", "export function open(el, opts) { load(el); }\nfunction load(el) {\n  return opts && el;\n}\nlater = 1;\n",
			"app/www/static/pages/ok.js", "import { a } from '/static/app.js';\n"+
				"window.pageFn = function() { return 1; };\n"+
				"export function f({ x, y: [z] = [] }, ...rest) {\n"+
				"  if (typeof notDefinedHere === 'undefined') pageFn();\n"+
				"  outer: for (const k of rest) { if (k) continue outer; }\n"+
				"  switch (x) { case 1: let w = z; return w + hoisted(); }\n"+
				"  try { a(); } catch ({ message }) { return message; }\n"+
				"  for (var i = 0; i < 1; i++) { var inLoop = i; }\n"+
				"  return arguments.length + inLoop + PAGE_DATA + document.title + new Map().size;\n"+
				"  function hoisted() { return 2; }\n"+
				"}\n"+
				"class C { static n = 1; #p = 2; m() { return C.n + this.#p; } }\n"+
				"export default (function named() { return named; });\n"+
				"export { C };\n",
			"app/www/templates/page.html", "<script>\n  var PAGE_DATA = {{.Data}};\n</script>\n<script type=\"module\">\n  var MODULE_ONLY = 1;\n</script>\n",
			"app/www/static/pages/uses-module-only.js", "export const v = MODULE_ONLY;\n",
			"app/www/static/pages/page.test.js", "require('fs'); injectedByTheHarness();\n",
			"app/www/static/vendor/lib.js", "vendorGlobal();\n",
			"lib/outside.js", "notAPageScript();\n"),
			[]string{"app/www/static/pages/bad.js:3", "app/www/static/pages/bad.js:5", "app/www/static/pages/uses-module-only.js:1"}},
		{"js-imports", "a name the module does not export, and a module that is no file, fire; every other form links", jsTree(
			// A helper deleted with an import of it left.
			"app/www/static/pages/a.js", "import { gone, kept } from './b.js';\n",
			"app/www/static/pages/b.js", "export function kept() {}\n",
			"app/www/static/pages/c.js", "import { el } from '/static/shared/dom.js';\n"+
				"import d from './d.js';\n"+
				"import * as ns from './b.js';\n"+
				"import { star, sx } from './re.js';\n"+
				"export { kept as k } from './b.js';\n"+
				"export { nope } from './b.js';\n"+
				"import './b.js';\n"+
				"export { el, d, ns, star, sx };\n",
			"shared/dom.js", "export function el() {}\n",
			"app/www/static/pages/d.js", "export default 1;\n",
			"app/www/static/pages/re.js", "export * from './star.js';\n",
			"app/www/static/pages/star.js", "export const star = 1, { sx } = {};\nexport default 2;\n",
			"app/www/static/pages/e.js", "import { a } from './nofile.js';\n",
			// A full URL is not ours; import() reads its names when it runs.
			"app/www/static/pages/f.js", "import { thing } from 'https://cdn.test/x.js';\nimport('./b.js').then(function(m) { return m.gone; });\n",
			"app/www/static/pages/f.test.js", "import { gone } from './b.js';\n",
			"app/www/static/vendor/v.js", "import { gone } from '../pages/b.js';\n",
			"app/www/static/pages/classic.js", "with (Math) { abs(-1); }\n",
			"app/www/static/pages/g.js", "import { x } from './classic.js';\n",
			"app/www/static/js/h.js", "import { kept } from '/static/pages/b.js';\nimport { gone } from '/static/pages/b.js';\n",
			// A default is not lent by export *.
			"app/www/static/pages/i.js", "import { default as two } from './re.js';\n"),
			[]string{"app/www/static/js/h.js:2", "app/www/static/pages/a.js:1", "app/www/static/pages/c.js:6",
				"app/www/static/pages/e.js:1", "app/www/static/pages/i.js:1"}},
	}
}

func allCases() []ruleCase {
	var cs []ruleCase
	for _, f := range []func() []ruleCase{busCases, commentRefCases, conflictCases, expiryCases, goroutineCases, jsCases, pathCaseCases,
		plantCases, serialCases, sliceCases, swapCases, syntheticCases, costCases, doorCases, closedCases, textFileCases, commentCases} {
		cs = append(cs, f()...)
	}
	return cs
}

// TestEveryRuleHasACaseThatFires is the liveness property of the runner, not of
// each rule: a pattern that matches nothing prints the same "ok" as a clean
// tree, so a rule with no case that must fire fails here.
func TestEveryRuleHasACaseThatFires(t *testing.T) {
	fires := map[string]bool{}
	for _, c := range allCases() {
		if _, ok := ruleNamed(c.rule); !ok {
			t.Errorf("case %q names no rule %q", c.name, c.rule)
		}
		fires[c.rule] = fires[c.rule] || len(c.want) > 0
	}
	for _, r := range rules {
		if !fires[r.name] {
			t.Errorf("rule %s has no case that must fire", r.name)
		}
	}
}

// TestRules runs every case of allCases through its rule and holds the rule's
// findings to exactly the case's want, so each rule is seen to fire and to
// stay quiet.
//
// Scar: a stray } left by a deletion in operator-release.js took every operator
// HMI at Hopkinsville dark: the station is one ES module graph, so one
// unparseable file stopped it linking while the server stayed healthy, and no
// Go test parsed JavaScript. js-parse's cases hold that rule.
func TestRules(t *testing.T) {
	for _, c := range allCases() {
		t.Run(c.rule+"/"+c.name, func(t *testing.T) {
			r, ok := ruleNamed(c.rule)
			if !ok {
				t.Fatalf("no rule is named %q, so nothing reports %q", c.rule, c.want)
			}
			res := r.check(c.tree(t))
			want := append([]string{}, c.want...)
			sort.Strings(want)
			if got := wheres(res.findings); !reflect.DeepEqual(got, want) {
				t.Errorf("findings at %q, want %q\n%v", got, want, res.findings)
			}
		})
	}
}

func TestJSParse_MissingNodeFails(t *testing.T) {
	defer func(n string) { nodeBin = n }(nodeBin)
	nodeBin = "node-that-is-not-installed"
	res := jsParse(treeOf("a.js", "export {};\n"))
	if len(res.findings) != 1 || !strings.Contains(res.findings[0].Why, "NOT verified") {
		t.Fatalf("a missing node must fail the run, got %v", res.findings)
	}
}

func TestJSUndeclared_MissingNodeFails(t *testing.T) {
	defer func(n string) { nodeBin = n }(nodeBin)
	nodeBin = "node-that-is-not-installed"
	res := jsUndeclared(treeOf("app/www/static/a.js", "export {};\n"))
	if len(res.findings) != 1 || !strings.Contains(res.findings[0].Why, "NOT checked") {
		t.Fatalf("a missing node must fail the run, got %v", res.findings)
	}
}

func TestJSImports_MissingNodeFails(t *testing.T) {
	defer func(n string) { nodeBin = n }(nodeBin)
	nodeBin = "node-that-is-not-installed"
	res := jsImports(treeOf("app/www/static/a.js", "export {};\n"))
	if len(res.findings) != 1 || !strings.Contains(res.findings[0].Why, "NOT checked") {
		t.Fatalf("a missing node must fail the run, got %v", res.findings)
	}
}

func TestJSParse_NamesTheLineAndTheToken(t *testing.T) {
	tr := jsTree("bad.js", "const a = 1;\nif (a) {\n}\n}\n")(t)
	res := jsParse(tr)
	if len(res.findings) != 1 || res.findings[0].Line != 4 || !strings.Contains(res.findings[0].Why, "SyntaxError") {
		t.Fatalf("want one finding at line 4 naming the SyntaxError, got %+v", res.findings)
	}
}

// gitRepo makes a repo under a temp dir from path, content pairs and stages
// every file, so the loader reads git's own answers.
func gitRepo(t *testing.T, pairs ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i+1 < len(pairs); i += 2 {
		p := filepath.Join(dir, filepath.FromSlash(pairs[i]))
		testutil.MustNoErr(t, os.MkdirAll(filepath.Dir(p), 0o755), "")
		testutil.MustNoErr(t, os.WriteFile(p, []byte(pairs[i+1]), 0o644), "")
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false", "-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// TestLoad_ReadsTheIndexAsGitDoes pins the loader against a real index: the
// eol class and the attributes come from git, binary detection is git grep's,
// and an untracked file is not read.
func TestLoad_ReadsTheIndexAsGitDoes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	dir := gitRepo(t,
		".gitattributes", "*.txt text\n*.png binary\n",
		"bad.txt", "a\x00b\n",
		"ok.txt", "fine\n",
		"pic.png", marker("=")+"\n",
		"blob.dat", "\x00\n"+marker("=")+"\n",
		"notes.md", marker("=")+"\n",
		"sub dir/odd name.md", marker("=")+"\n")
	testutil.MustNoErr(t, os.WriteFile(filepath.Join(dir, "untracked.md"), []byte(marker("=")+"\n"), 0o644), "")
	tr, err := load(dir)
	testutil.MustNoErr(t, err, "")
	if got := len(tr.files); got != 7 {
		t.Errorf("loaded %d tracked files, want 7", got)
	}
	for _, c := range []struct {
		rule string
		want []string
	}{
		{"text-files", []string{"bad.txt"}},
		{"conflict-markers", []string{"notes.md:1", "sub dir/odd name.md:1"}},
	} {
		r, _ := ruleNamed(c.rule)
		if got := wheres(r.check(tr).findings); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: findings at %q, want %q", c.rule, got, c.want)
		}
	}
}

func TestRun_GuardShapedOutput(t *testing.T) {
	tr := treeOf("CHANGELOG.md", marker("=")+"\n", "README.md", "clean\n")
	var buf bytes.Buffer
	if run(tr, "conflict-markers", &buf) {
		t.Fatal("a marker line must fail the run")
	}
	cm, _ := ruleNamed("conflict-markers")
	want := "FAIL conflict-markers  CHANGELOG.md:1  merge-conflict marker line\n     " + cm.hint + "\n"
	if buf.String() != want {
		t.Errorf("output %q, want %q", buf.String(), want)
	}
	buf.Reset()
	if !run(treeOf("README.md", "clean\n"), "conflict-markers", &buf) || buf.String() != "ok   conflict-markers (1 tracked files, no marker line)\n" {
		t.Errorf("clean output %q", buf.String())
	}
	buf.Reset()
	if run(tr, "no-such-rule", &buf) || !strings.HasPrefix(buf.String(), "FAIL repolint") {
		t.Errorf("an unknown rule must fail, got %q", buf.String())
	}
}

func TestReport_CapsTheFindingsShown(t *testing.T) {
	var fs []Finding
	for i := 1; i <= maxShown+5; i++ {
		fs = append(fs, Finding{File: "a.md", Line: i, Why: "x"})
	}
	var buf bytes.Buffer
	report(&buf, rule{name: "r", hint: "h"}, result{findings: fs})
	out := buf.String()
	if strings.Count(out, "\nFAIL r  a.md:")+1 != maxShown || !strings.Contains(out, "FAIL r  ...  and 5 more") {
		t.Errorf("want %d findings shown and the rest counted, got\n%s", maxShown, out)
	}
}
