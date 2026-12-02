package claimrules

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The import paths a row could be written through: this package, and the
// Edge's alias of it, whose own files may name an answer bare.
const (
	homeImport   = "shingo/shared/claimrules"
	aliasImport  = "shingoedge/domain/flowspec"
	homeDir      = "shared/claimrules"
	aliasPkgPath = "shingo-edge/domain/flowspec"
)

// answers are the four answers a row binds a field to.
var answers = map[string]bool{"Required": true, "Used": true, "Unused": true, "Forbidden": true}

// TestRowsAreBoundOnlyHere: the per-type field rules have one definition site,
// this package (docs/shared-layer-promotion.md's one-definition-site guard).
// Outside it, no production Go file in any of the five modules binds one of
// the four answers into a map, by an index assignment (row[f] =
// flowspec.Forbidden) or a map literal ({f: claimrules.Required}), through
// this package or the Edge's alias of it (shingo-edge domain/flowspec, where
// an answer may be named bare): that is the shape a second table takes.
// Reading an answer (row[f] == Required) and naming one in a struct
// (domain.SteadyViolation{Need: ...}) are not rows.
//
// Scar: the answer was once written six times in three languages (the Edge's
// validator and store, the changeover planner's field list, the admin page's
// lists), and they disagreed: a claim with no destination saved clean and the
// planner refused it at ALN_001 after the operator had pressed START.
func TestRowsAreBoundOnlyHere(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	var found []string
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".gate", "node_modules", "testdata":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, homeDir+"/") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		bare := strings.HasPrefix(rel, aliasPkgPath+"/")
		if !bare && !bytes.Contains(src, []byte(strconv.Quote(homeImport))) &&
			!bytes.Contains(src, []byte(strconv.Quote(aliasImport))) {
			return nil
		}
		scanned++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		found = append(found, rowsBound(fset, rel, file, bare)...)
		return nil
	})
	testutil.MustNoErr(t, err, "")
	// A walk that read no file outside the home asked nothing: the Edge's
	// alias alone imports this package.
	if scanned == 0 {
		t.Fatalf("no file outside %s was read: the walk from %s found neither %s nor an importer", homeDir, root, aliasPkgPath)
	}
	if len(found) > 0 {
		t.Errorf("a claim field's answer for a swap type is bound outside %s in %d place(s):\n  %s\n\n"+
			"State the rule in %s's rows (steadyRows, or Steady for a role's entry) and read it where it is "+
			"needed. A row written anywhere else is a second table beside the one the save rules' readers "+
			"ask, and the two could part with nothing to say so.",
			homeDir, len(found), strings.Join(found, "\n  "), homeDir)
	}
}

// rowsBound lists each place file binds an answer into a map: an index
// assignment or a map literal's value, the answer named through this package
// or the alias (bare too, when the file is the alias's own).
func rowsBound(fset *token.FileSet, rel string, file *ast.File, bare bool) []string {
	names := map[string]bool{}
	for _, imp := range file.Imports {
		p := strings.Trim(imp.Path.Value, "\"`") // the parser gives an import path quoted
		if p != homeImport && p != aliasImport {
			continue
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = true
	}
	isAnswer := func(e ast.Expr) bool {
		switch v := e.(type) {
		case *ast.SelectorExpr:
			x, ok := v.X.(*ast.Ident)
			return ok && names[x.Name] && answers[v.Sel.Name]
		case *ast.Ident:
			return bare && answers[v.Name]
		}
		return false
	}
	var out []string
	at := func(n ast.Node, what string) {
		out = append(out, rel+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+" "+what)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			if len(v.Lhs) != len(v.Rhs) {
				return true
			}
			for i, l := range v.Lhs {
				if _, ok := l.(*ast.IndexExpr); ok && isAnswer(v.Rhs[i]) {
					at(v, "an index assignment of an answer")
				}
			}
		case *ast.CompositeLit:
			if _, ok := v.Type.(*ast.MapType); !ok {
				return true
			}
			for _, e := range v.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok && isAnswer(kv.Value) {
					at(kv, "a map literal of an answer")
				}
			}
		}
		return true
	})
	return out
}

// TestRowsAreBoundOnlyHere_FindsTheShapes: the guard's reader, over a file
// that binds a row each way and reads one, so a guard that can find nothing
// does not pass for one that found nothing.
func TestRowsAreBoundOnlyHere_FindsTheShapes(t *testing.T) {
	t.Parallel()
	src := `package x

import (
	"shingoedge/domain/flowspec"
	cr "shingo/shared/claimrules"
)

func f(row map[flowspec.Field]flowspec.Need) bool {
	row[flowspec.PairedCoreNode] = flowspec.Forbidden
	row[flowspec.AutoPush], row[flowspec.RefillBy] = cr.Used, cr.Unused
	_ = map[flowspec.Field]flowspec.Need{flowspec.KeyRoute: cr.Required}
	_ = struct{ Need flowspec.Need }{Need: flowspec.Required}
	return row[flowspec.InboundSource] == flowspec.Required
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "x.go", src, 0)
	testutil.MustNoErr(t, err, "")
	got := rowsBound(fset, "x.go", file, false)
	if len(got) != 4 {
		t.Errorf("found %d row binding(s), want 4 (one index assignment, two in a multiple assignment, one map "+
			"literal; neither the struct nor the comparison):\n  %s", len(got), strings.Join(got, "\n  "))
	}
}

// repoRoot is the directory holding go.work, the five modules' root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	testutil.MustNoErr(t, err, "")
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.work above the test's directory: the guard cannot find the five modules")
		}
		dir = parent
	}
}
