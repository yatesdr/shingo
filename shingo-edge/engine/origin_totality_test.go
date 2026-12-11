package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// origin_totality_test.go: every order create names its origin. A census, not a
// lint rule: forbidigo walks identifiers and selectors, so at a composite literal
// it sees `ordermgr.Origin` without the braces, and a pattern wide enough to
// match would match every parameter and field of the type. An AST walk tells a
// literal from a declaration: `origin ordermgr.Origin` is a parameter and fine,
// `ordermgr.Origin{}` is an unstated origin and is not. The unattributed create
// wrappers are gone, so forgetting is a compile error; this covers the one hole
// Go leaves open, the empty literal.

// originZeroAllowed lists the files permitted to build a zero Origin, each
// because it has just logged why it could not resolve an episode: the demand is
// real and recording it failed, a state neither constructor describes. Calling
// it NoDemand would remove a live defect from the orphan bucket for good, and a
// wrong no_demand answers the question and leaves; a wrong attachment shows on a
// surface somebody reads. An entry comes off when its failure mode is made
// unreachable rather than reported.
var originZeroAllowed = map[string]string{
	"demand_episode.go":     "the process name would not resolve, or no episode is open to join — both logged",
	"changeover_applier.go": "the changeover's origin could not be read back — logged",
	"operator_stations.go":  "openCellEpisode returned no id for a consume request — logged",
	"operator_produce.go":   "openCellEpisode returned no id for a produce request — logged",
	"operator_bin_ops.go":   "openCellEpisode returned no id for an operator request — logged",
}

// TestOriginTotality_NoUnstatedOriginOutsideTheEpisodeHelpers is the census.
//
// Scar: a zero Origin was defended as honest ("Core classifies those"), and
// every door nobody had wired took it: the HMI button, the sequential backfill,
// the changeover applier's legs, the operator's changeover entry points. Each
// reached Core carrying nothing and was stamped orphan. The first fence, two
// forbidigo patterns, matched nothing and reported "0 issues".
//
// MUTATION: write `ordermgr.Origin{}` at any create site in this package and
// this fails naming the file and line; delete an originZeroAllowed entry and it
// fails for that file.
func TestOriginTotality_NoUnstatedOriginOutsideTheEpisodeHelpers(t *testing.T) {
	dir := "."
	entries, err := os.ReadDir(dir)
	testutil.MustNoErr(t, err, "read package dir")

	var offenders []string
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if _, ok := originZeroAllowed[name]; ok {
			continue
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || len(lit.Elts) != 0 {
				// A literal with fields set is stating something; the defect is
				// specifically the EMPTY one, which states nothing.
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil || sel.Sel.Name != "Origin" {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || (pkg.Name != "ordermgr" && pkg.Name != "orders") {
				return true
			}
			offenders = append(offenders, name+":"+
				strconv.Itoa(fset.Position(lit.Pos()).Line))
			return true
		})
	}

	// A census that scanned nothing must not read as a census that found
	// nothing — the same rule the instruments in this batch are built on.
	if scanned == 0 {
		t.Fatal("the census parsed ZERO files, so its silence means nothing. Check the package " +
			"directory and the allowlist: every file being excluded is itself the finding.")
	}

	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Errorf("unstated origin at %d site(s): %s\n\n"+
			"A bare Origin{} says nothing, and Core classifies an order that says nothing as an "+
			"ORPHAN. That is not a labelling detail: an order with no origin is invisible to every "+
			"instrument keyed on the episode, and a service dig raised for one cannot look up who "+
			"is collecting its target — so it hands its corridor to nobody and files an alarm "+
			"against a demand that was, in fact, coming.\n\n"+
			"Name it. orders.Attached(originID) when the order serves a demand episode; "+
			"orders.NoDemand() when it belongs to no episode BY CONSTRUCTION — a direct API "+
			"command, a loader's owed outbound move, housekeeping the system schedules for "+
			"itself. If you are unsure, it is the NoDemand answer that needs the argument: a wrong "+
			"no_demand answers the question and leaves the orphan bucket for good, where a wrong "+
			"attachment is visible on a surface somebody reads.\n\n"+
			"If this site genuinely could not resolve an episode and has LOGGED why, add it to "+
			"originZeroAllowed with the reason — and expect to be asked why the failure is only "+
			"reported rather than made unreachable.",
			len(offenders), strings.Join(offenders, ", "))
	}
}
