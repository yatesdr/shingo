package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// Every maker of a trip for a bin whose order is over, and what each asks before
// it sends a robot. A maker is a function that gives a trip the order it
// recovers (dispatch.Need.Recovers, or the on-deck door's request for it). What
// each asks is read over the functions of these three files its opener reaches:
// a check moved to a helper there still counts, one dropped does not. It sees
// that a name is there, not what is done with it. That a new issue site is named
// at all is dispatch's order-writer census.

// endedOrderTripSites is every function that names the recovered order.
var endedOrderTripSites = map[string]string{
	"engine/cancel_return.go:tryReturnCarriedBin":        "the carried return: the watch's, of a bin on a robot's deck",
	"engine/carried_bin_recovery.go:RecoverCarriedBin":   "the Recover button: a person's, of the same bin",
	"engine/carried_bin_recovery.go:orderCarriedBinDown": "the door both go through",
	"engine/set_down_return.go:issueSetDownReturn":       "the set-down return: of a bin parked on an earlier drop of its order",
}

// endedOrderTrips is each trip by the function that opens it, and the names its
// path must ask. All three: one chooser at a time (onDeckMu), the bin's one home
// (BinHome), a bin another order claims left to it (ClaimedBy), and the station
// whose place it lands on (recoveryStation).
var endedOrderTrips = []struct {
	opener, trip string
	asks         []string
}{
	{"maybeReturnCarriedBin", "the carried return", []string{"onDeckMu", "BinHome", "ClaimedBy", "recoveryStation",
		"returnEligible",               // which ended orders' bins go (TestReturnEligible_TheProducers)
		"robotCanTakeARecoveryOrder",   // no robot a person has the controls of
		"returnTried", "onDeckHistory", // one try an episode, one live trip a bin
	}},
	{"RecoverCarriedBin", "the Recover button", []string{"onDeckMu", "BinHome", "ClaimedBy", "recoveryStation",
		"robotCanTakeARecoveryOrder", "onDeckHistory", // a person asks as often as they like
	}},
	{"returnSetDownBins", "the set-down return", []string{"onDeckMu", "BinHome", "ClaimedBy", "recoveryStation",
		"recoveryRefused", "robotReadsIdle",
		"setDownReturnRef", "HasPendingReservation", // one trip per bin and order, and a waiting order's bin is its own
		"SpareStays",   // a spare on its kept spot stays
		"liftedByHand", // no robot to a spot a person has just lifted the bin off
	}},
}

func TestCensus_TripsForAnEndedOrdersBin(t *testing.T) {
	t.Parallel()
	sites := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("..", path)
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && namesRecovered(fn) {
				sites[filepath.ToSlash(rel)+":"+fn.Name.Name] = true
			}
		}
		return err
	})
	testutil.MustNoErr(t, err, "read the module")
	for site := range sites {
		if endedOrderTripSites[site] == "" {
			t.Errorf("%s makes a trip for a bin whose order is over and is not in endedOrderTripSites. Go through "+
				"orderCarriedBinDown (a bin on a deck) or returnSetDownBin (one set down); or name it, and its opener in "+
				"endedOrderTrips with what it asks before a robot goes.", site)
		}
	}
	for site, what := range endedOrderTripSites {
		if !sites[site] {
			t.Errorf("%s (%s) names no recovered order any more: re-key the entry to where it went, or delete it.", site, what)
		}
	}

	funcs := map[string][]*ast.FuncDecl{}
	for _, name := range []string{"cancel_return.go", "carried_bin_recovery.go", "set_down_return.go"} {
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		testutil.MustNoErr(t, err, "parse "+name)
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				funcs[fn.Name.Name] = append(funcs[fn.Name.Name], fn)
			}
		}
	}
	for _, trip := range endedOrderTrips {
		if funcs[trip.opener] == nil {
			t.Errorf("%s is opened by %s, which is gone: name its opener in endedOrderTrips.", trip.trip, trip.opener)
			continue
		}
		names := namesReached(funcs, trip.opener)
		for _, ask := range trip.asks {
			if !slices.Contains(names, ask) {
				t.Errorf("%s (from %s) no longer asks %s before it sends a robot. Put the check back, or take it out of "+
					"endedOrderTrips with the reason.", trip.trip, trip.opener, ask)
			}
		}
	}
}

// namesRecovered: fn gives a trip the order it recovers, in a literal or by
// assignment.
func namesRecovered(fn *ast.FuncDecl) (found bool) {
	names := []string{"Recovers", "recovers", "recoversTerminalCarrier"}
	ast.Inspect(fn, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if key, ok := x.Key.(*ast.Ident); ok && slices.Contains(names, key.Name) {
				found = true
			}
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && slices.Contains(names, sel.Sel.Name) {
					found = true
				}
			}
		}
		return true
	})
	return found
}

// namesReached is every name in opener's body and in the bodies of the functions
// among funcs it names, and so on.
func namesReached(funcs map[string][]*ast.FuncDecl, opener string) []string {
	var names []string
	open := []string{opener}
	for len(open) > 0 {
		bodies := funcs[open[0]]
		open = open[1:]
		for _, fn := range bodies {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && !slices.Contains(names, id.Name) {
					names = append(names, id.Name)
					open = append(open, id.Name)
				}
				return true
			})
		}
	}
	return names
}
