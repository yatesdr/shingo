package reservations_test

import (
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// blockingHome is the package allowed to spell a reservation's state predicate.
// A package rather than a single file, because the mouth family (mouth.go) and
// the lifecycle primitives (reservations.go) are legitimately the writers of
// their own rows and read their own states — the drift this guards against is a
// QUERY IN ANOTHER PACKAGE deciding for itself what "spoken for" means.
const blockingHome = "shingo-core/store/reservations/"

// migrationsAreTheDefinition is the one exemption: store/migrations.go carries
// `state IN ('pending','confirmed')` as the predicate of the partial unique
// indexes, the thing the Go fragment transcribes, and a shipped migration is
// immutable. A change to what blocks changes both, in one migration.
const migrationsAreTheDefinition = "shingo-core/store/migrations.go"

// stateSpelling matches a reservations state predicate written into a SQL
// string: `state = 'pending'`, `state='pending'`, or
// `state IN ('pending','confirmed')`, with or without a table alias.
var stateSpelling = regexp.MustCompile(`state\s*(=\s*'pending'|IN\s*\(\s*'pending')`)

// TestBlockingPredicateHasExactlyOneSpelling pins that no SQL string outside
// this package (and the migrations) spells a reservation's state predicate: a
// query composes BinSpokenForSQL, HeldByOwnerSQL, SlotSpokenForByStrangerSQL,
// OnTheBooksSQL, or for a fragment this file does not shape (a lane cordon, a
// presence row) ActiveStateSQL / BlockingStateSQL. Expected count zero. The
// hand-written copies agreed, which looks like agreement by design until
// someone edits all but one of them.
func TestBlockingPredicateHasExactlyOneSpelling(t *testing.T) {
	t.Parallel()
	var found []string
	walkProduction(t, func(rel string, file *ast.File, fset *token.FileSet) {
		slash := "shingo-core/" + rel
		if strings.HasPrefix(slash, blockingHome) || slash == migrationsAreTheDefinition {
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
			if stateSpelling.MatchString(val) {
				found = append(found, rel+":"+strconv.Itoa(fset.Position(lit.Pos()).Line))
			}
			return true
		})
	})
	if len(found) != 0 {
		t.Fatalf("a reservation's state predicate must not be spelled at a query; found %d:\n  %s\n\n"+
			"Compose the fragment from %s instead. Every hand-written copy is a second definition "+
			"of what a reservation blocks, and there were twenty-three of them — which is twenty-three "+
			"edits, in lockstep, the day a reservation stops hiding a bin from the demand it was "+
			"sourced for.",
			len(found), strings.Join(found, "\n  "), blockingHome)
	}
}
