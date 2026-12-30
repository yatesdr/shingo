package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// engineFields is what Engine has, and engineFuncs every function and method in
// this package's files but the tests. They go down only.
const (
	engineFields = 95
	engineFuncs  = 1554
)

// TestEngine_FieldsAndFunctionsGoDownOnly: new state and new behaviour go in a
// package of their own, handed what they need where Engine is wired, as logship,
// corelink and corecopy are. A method made a function counts as it did. Fewer
// than the counts above fails too, so that what came out cannot come back unseen.
func TestEngine_FieldsAndFunctionsGoDownOnly(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	testutil.MustNoErr(t, err, "list the package's files")
	fields, source := 0, ""
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		text, err := os.ReadFile(name)
		testutil.MustNoErr(t, err, "read "+name)
		source += string(text) + "\n"
		file, err := parser.ParseFile(token.NewFileSet(), name, text, 0)
		testutil.MustNoErr(t, err, "parse "+name)
		ast.Inspect(file, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == "Engine" {
				fields = ts.Type.(*ast.StructType).Fields.NumFields()
			}
			return true
		})
	}
	funcs := funcNames(source)
	const goesElsewhere = "put what you added in a package of its own, with a struct that is handed what it needs where Engine is wired (corelink is one; newCoreLink wires it)"
	switch n := len(funcs); {
	case n > engineFuncs:
		t.Errorf("the package has %d functions, %d more than it may: %s. Added since the count was set: %s",
			n, n-engineFuncs, goesElsewhere, funcsAdded(funcs))
	case n < engineFuncs:
		t.Errorf("the package has %d functions, %d fewer than it had: set engineFuncs to %d, so they cannot come back", n, engineFuncs-n, n)
	}
	switch {
	case fields > engineFields:
		t.Errorf("Engine has %d fields, %d more than it may: %s", fields, fields-engineFields, goesElsewhere)
	case fields < engineFields:
		t.Errorf("Engine has %d fields, %d fewer than it had: set engineFields to %d, so they cannot come back", fields, engineFields-fields, fields)
	}
}

// funcLine is a function's first line as gofmt writes it: its receiver's type
// and its name.
var funcLine = regexp.MustCompile(`(?m)^func (?:\(\w* ?\*?(\w+)[^)]*\) )?(\w+)`)

// funcNames is each function declared in source, a method under its receiver.
func funcNames(source string) (names []string) {
	for _, m := range funcLine.FindAllStringSubmatch(source, -1) {
		names = append(names, strings.TrimPrefix(m[1]+"."+m[2], "."))
	}
	return names
}

// funcsAdded names the functions of now that the package did not have at the
// commit that last set engineFuncs, as git tells it.
func funcsAdded(now []string) string {
	git := func(args ...string) string {
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			return ""
		}
		return string(out)
	}
	set := strings.TrimSpace(git("log", "-1", "--format=%H", "-G", "engineFuncs += ", "--", "engine_size_test.go"))
	had := funcNames(git("grep", "-h", "^func ", set, "--", ":(glob)*.go", ":!*_test.go"))
	if set == "" || len(had) == 0 {
		return "git does not say here"
	}
	added := slices.DeleteFunc(slices.Clone(now), func(name string) bool { return slices.Contains(had, name) })
	return strings.Join(added, ", ")
}
