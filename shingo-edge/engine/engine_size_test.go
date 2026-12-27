package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// engineFields and engineMethods are what Engine has, in every file of this
// package but the tests. They go down only.
const (
	engineFields  = 95
	engineMethods = 809
)

// TestEngine_FieldsAndMethodsGoDownOnly: new state and new behaviour go in a
// package of their own, handed what they need where Engine is wired, as logship,
// corelink and corecopy are. Fewer than the counts above fails too, so that what
// came out cannot come back unseen.
func TestEngine_FieldsAndMethodsGoDownOnly(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	testutil.MustNoErr(t, err, "list the package's files")
	fields, methods := 0, 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		testutil.MustNoErr(t, err, "parse "+name)
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv != nil && isEngine(d.Recv.List[0].Type) {
					methods++
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if ts, ok := s.(*ast.TypeSpec); ok && isEngine(ts.Name) {
						fields += ts.Type.(*ast.StructType).Fields.NumFields()
					}
				}
			}
		}
	}
	for _, c := range []struct {
		what      string
		got, held int
		where     string
	}{
		{"fields", fields, engineFields, "engineFields"},
		{"methods", methods, engineMethods, "engineMethods"},
	} {
		switch {
		case c.got > c.held:
			t.Errorf("Engine has %d %s, %d more than it may: put what you added in a package of its own, with a struct that is handed what it needs where Engine is wired (corelink is one; newCoreLink wires it)", c.got, c.what, c.got-c.held)
		case c.got < c.held:
			t.Errorf("Engine has %d %s, %d fewer than it had: set %s to %d, so they cannot come back", c.got, c.what, c.held-c.got, c.where, c.got)
		}
	}
}

// isEngine reports whether e names Engine, or a pointer to it.
func isEngine(e ast.Expr) bool {
	if p, ok := e.(*ast.StarExpr); ok {
		e = p.X
	}
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "Engine"
}
