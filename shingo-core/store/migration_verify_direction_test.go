package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestMigrationVerifyPredicatesAssertAbsenceWithTheAbsenceHelpers is the lint
// behind the ColumnAbsent / TableAbsent / IndexAbsent family. The Exists helpers return false on a query error; negated in a verify, a
// check that could not run reports the post-condition as holding, and the
// migration is recorded applied unchecked. The absence helpers return false on
// error, so a failed check re-runs an idempotent DROP. Scoped to verify
// predicates (keyed on the schema.Querier parameter): in a migration body the
// negated Exists is a guard on doing the work, where its direction is the safe
// one. It reads migrations.go and every migration_v*.go, a verify declared as a
// function (v185Verify) as well as a literal.
func TestMigrationVerifyPredicatesAssertAbsenceWithTheAbsenceHelpers(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	paths, err := filepath.Glob("migration_v*.go")
	testutil.MustNoErr(t, err, "")
	paths = append([]string{"migrations.go"}, paths...)
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		files = append(files, f)
	}
	predicates := 0

	banned := map[string]string{
		"ColumnExists": "schema.ColumnAbsent",
		"TableExists":  "schema.TableAbsent",
		"IndexExists":  "schema.IndexAbsent",
	}

	var findings []string
	check := func(body *ast.BlockStmt) {
		predicates++
		ast.Inspect(body, func(inner ast.Node) bool {
			unary, ok := inner.(*ast.UnaryExpr)
			if !ok || unary.Op != token.NOT {
				return true
			}
			call, ok := unary.X.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "schema" {
				return true
			}
			if want, bad := banned[sel.Sel.Name]; bad {
				findings = append(findings, fset.Position(unary.Pos()).String()+
					" !schema."+sel.Sel.Name+"(...) — use "+want+"(...)")
			}
			return true
		})
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch fn := n.(type) {
			case *ast.FuncLit:
				if takesQuerier(fn.Type) {
					check(fn.Body)
				}
			case *ast.FuncDecl:
				if fn.Body != nil && takesQuerier(fn.Type) {
					check(fn.Body)
				}
			}
			return true
		})
	}
	if predicates == 0 {
		t.Fatalf("read no verify predicate in %v: the lint has nothing to check, so its silence would mean nothing", paths)
	}

	if len(findings) > 0 {
		t.Errorf("%d verify predicate(s) assert an absence by negating an Exists helper. "+
			"On a query failure those report the post-condition as holding, so the migration "+
			"is recorded as applied without having checked anything:\n  %s",
			len(findings), strings.Join(findings, "\n  "))
	}
}

// takesQuerier reports whether a func literal is a migration verify predicate,
// i.e. its single parameter is a schema.Querier.
func takesQuerier(ft *ast.FuncType) bool {
	if ft.Params == nil || len(ft.Params.List) != 1 {
		return false
	}
	sel, ok := ft.Params.List[0].Type.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "schema" && sel.Sel.Name == "Querier"
}
