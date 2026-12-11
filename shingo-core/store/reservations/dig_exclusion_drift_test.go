package reservations_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// home is the one file allowed to spell the dig-exclusion comparison.
const home = "store/reservations/dig_exclusion.go"

// sqlOwnerExclusion matches an order-id NOT-EQUALS against a bind parameter
// inside a SQL string — the signature of somebody writing the dig exclusion out
// by hand instead of interpolating DigExclusionSQL.
//
// Not-equals only, deliberately. `order_id = $1` is the ordinary owner-scoped
// read (ReleaseLane, ReleaseLanesByOwner, the mouth upsert) and appears all over
// this package legitimately. It is the NEGATION that is this predicate: "every
// dig hold except the asker's".
var sqlOwnerExclusion = regexp.MustCompile(`order_id\s*(<>|!=)\s*\$`)

// mouthContext narrows the guard to the dig lock. Two other owner exemptions
// are correct where they are and exclude different facts:
// nodes.FindStoreSlotInLaneExcluding (resource_kind='slot', one arm; its 0
// sentinel is what reservations.Anyone is) and store.stealSoftHolds
// (resource_kind='bin', three arms: self, parent, siblings). Collapsing the
// three would decide that a slot hold, a bin hold and a dig keep out the same
// set, a design question this guard does not answer.
var mouthContext = regexp.MustCompile(`'mouth'`)

// TestDigExclusionHasExactlyOneSQLSpelling pins that no production SQL writes
// the dig-exclusion comparison by hand (the reachability guard's twin,
// store/internal/helpers/lane_reachability_drift_test.go). Expected count zero:
// the one spelling is DigExclusionSQL's format string, which names no column.
//
// Scar: the question had three answers in three subsystems (admission exempted
// the asker and its compound parent, the sourcing scan nobody, dig planning
// never asked), and an expose dig's own lock hid the bin it had just uncovered
// from the parent it was run for, arresting the plant.
func TestDigExclusionHasExactlyOneSQLSpelling(t *testing.T) {
	t.Parallel()
	var found []string
	walkProduction(t, func(rel string, file *ast.File, fset *token.FileSet) {
		if rel == home {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				val = lit.Value
			}
			if sqlOwnerExclusion.MatchString(val) && mouthContext.MatchString(val) {
				found = append(found, rel+":"+strconv.Itoa(fset.Position(lit.Pos()).Line))
			}
			return true
		})
	})
	if len(found) != 0 {
		t.Fatalf("the dig-exclusion comparison must not be spelled at a query; found %d:\n  %s\n\n"+
			"Interpolate reservations.DigExclusionSQL and bind DigAsker.Args() instead. Every "+
			"hand-written copy is a second definition of who a dig keeps out, and the three that "+
			"existed before disagreed about whether the dig's OWNER was kept out — which is what "+
			"stopped the ring on 2026-08-10. See %s.",
			len(found), strings.Join(found, "\n  "), home)
	}
}

// exemptDigOwnerFiles names the production files whose locked_by comparison
// is a different question from the dig's, so the name-based walk may pass
// them: the bin's lock shares the locked_by column with the lane's dig, but
// its actor is a string ("hold", a person) where the dig's is an order id.
var exemptDigOwnerFiles = map[string]string{
	"messaging/bins_feed.go": "the bin hold's marker: the BIN lock's actor compared against the hold's name, not a lane dig's owner - the tile's countdown reads it (protocol.NodeBinsRow.LockedAt)",
}

// TestDigOwnerComparisonHasExactlyOneSpelling is the Go-side half: it scans
// expressions, since the SQL guard cannot see a Go comparison of a dig owner
// against an order id outside ExcludedBy (dispatch.ownsDig was once such a
// second spelling). Comparisons against the zero literal are exempt: "is there a
// dig on this lane at all" (LaneLock.IsLocked, LockedBy, ExcludedBy's early
// return) has no asker in it.
func TestDigOwnerComparisonHasExactlyOneSpelling(t *testing.T) {
	t.Parallel()
	var found []string
	walkProduction(t, func(rel string, file *ast.File, fset *token.FileSet) {
		if rel == home || exemptDigOwnerFiles[rel] != "" {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			be, ok := n.(*ast.BinaryExpr)
			if !ok || (be.Op != token.EQL && be.Op != token.NEQ) {
				return true
			}
			if !namesADigOwner(be.X) && !namesADigOwner(be.Y) {
				return true
			}
			if isZeroLiteral(be.X) || isZeroLiteral(be.Y) {
				return true // "is anything holding this lane" — no asker involved
			}
			found = append(found, rel+":"+strconv.Itoa(fset.Position(be.Pos()).Line))
			return true
		})
	})
	if len(found) != 0 {
		t.Fatalf("a dig owner is compared against something other than zero in %d place(s):\n  %s\n\n"+
			"That comparison is reservations.DigAsker.ExcludedBy and it lives in %s. dispatch.ownsDig "+
			"used to write it out here, which is how admission came to exempt the dig's owner while "+
			"the sourcing query did not. Build an asker and call ExcludedBy.",
			len(found), strings.Join(found, "\n  "), home)
	}
}

// namesADigOwner reports whether an expression is an identifier or field whose
// name says it holds a dig owner. Name-based on purpose: the guard is about the
// question being asked, and the name is what tells a reader which question it is.
func namesADigOwner(e ast.Expr) bool {
	var name string
	switch v := e.(type) {
	case *ast.Ident:
		name = v.Name
	case *ast.SelectorExpr:
		name = v.Sel.Name
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			name = sel.Sel.Name
		}
	}
	lower := strings.ToLower(name)
	return lower == "digowner" || lower == "lockedby" || lower == "dighouldowner" || lower == "digholdowner"
}

func isZeroLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}

// walkProduction parses every non-test .go file in the module and hands it to
// fn with its module-relative slash path.
func walkProduction(t *testing.T, fn func(rel string, file *ast.File, fset *token.FileSet)) {
	t.Helper()
	root, err := moduleRoot()
	testutil.MustNoErr(t, err, "resolve module root")
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return nil // unparseable file is someone else's test to fail
		}
		fn(filepath.ToSlash(rel), file, fset)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

// moduleRoot walks up until it finds go.mod, rather than counting ".." hops —
// the reachability guard learned that the hard way when its package moved.
func moduleRoot() (string, error) {
	dir, err := filepath.Abs(".")
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod above %s", dir)
		}
		dir = parent
	}
}
