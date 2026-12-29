package messaging

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// TestKafkaWriterSetsRequiredAcks pins that every kafkago.Writer
// literal in the package, the durable writer to Core and the ephemeral one
// alike, sets RequiredAcks (newDurableWriter says why), and BatchTimeout to
// writerBatchTimeout, which is under kafka-go's one-second default (it says
// why). It reads the source, as shingo-core's messaging guard of the same
// name does: a composite literal is the shape that lost each field once.
func TestKafkaWriterSetsRequiredAcks(t *testing.T) {
	t.Parallel()
	if writerBatchTimeout >= time.Second {
		t.Errorf("writerBatchTimeout = %v, want under kafka-go's 1s default: a synchronous Publish waits it out", writerBatchTimeout)
	}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read package dir")

	found := 0
	for _, entry := range entries {
		path := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Writer" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != "kafkago" {
				return true
			}
			found++
			set := map[string]ast.Expr{}
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok {
						set[key.Name] = kv.Value
					}
				}
			}
			if _, ok := set["RequiredAcks"]; !ok {
				t.Errorf("%s:%d: kafkago.Writer literal does not set RequiredAcks: "+
					"it will publish at RequireNone and the drainer will treat "+
					"broker rejections as successful sends",
					path, fset.Position(lit.Pos()).Line)
			}
			bt, hasBT := set["BatchTimeout"]
			switch id, ok := bt.(*ast.Ident); {
			case !hasBT:
				t.Errorf("%s:%d: kafkago.Writer literal does not set BatchTimeout: "+
					"kafka-go's 1s default holds every synchronous Publish a second; "+
					"set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line)
			case !ok || id.Name != "writerBatchTimeout":
				t.Errorf("%s:%d: kafkago.Writer literal sets BatchTimeout to %s, not the "+
					"bound checked above; set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line, types.ExprString(bt))
			}
			return true
		})
	}

	if found == 0 {
		t.Fatal("no kafkago.Writer composite literal found: the writers moved or " +
			"changed shape; re-point this guard rather than deleting it")
	}
}
