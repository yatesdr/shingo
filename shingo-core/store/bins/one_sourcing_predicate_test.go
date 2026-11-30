package bins_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The guards that keep "may this bin be sourced?" spelled once, in
// bins.BinSourceableSQL: a sourcing reader composes it and spells none of it
// itself, and the cheap way to break that is to copy a neighbouring query and
// adjust the SELECT. They read source text, so they need no database.

// sourcingReaders are the readers that answer the sourcing question. Each must
// compose the shared predicate and spell none of it itself.
var sourcingReaders = []struct{ file, fn string }{
	{"bin_manifest.go", "func FindSourceFIFO("},
	{"../lane_queries.go", "func (db *DB) FindSourceBinInLane("},
	{"../sourceability/read.go", "func availablePoolByPayload("},
	{"../sourceability/read_page.go", "func PoolBreakdownByPayload("},
	{"../../service/inventory_preflight.go", "func (s *InventoryService) PreflightAvailability("},
}

// handSpelled are the clauses that belong to the one predicate. A sourcing
// reader naming any of them literally has started a second spelling.
var handSpelled = []string{
	"claimed_by IS NULL",
	"locked = false",
	"manifest_confirmed = true",
	"payload_bin_types",
	"n.enabled",
	"is_synthetic",
	"status NOT IN",
	"quality_hold", // the hold arm (helpers.BinNotOnQualityHoldSQL), in the stock half
}

func readBody(t *testing.T, file, fn string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(file))
	if err != nil {
		t.Fatalf("read %s: %v (if the reader moved, repoint this guard rather than deleting it)", file, err)
	}
	_, rest, found := strings.Cut(string(b), fn)
	if !found {
		t.Fatalf("could not find %q in %s — the guard is stale, and a silent miss "+
			"would leave it passing on nothing while the spelling question went unwatched", fn, file)
	}
	body, _, _ := strings.Cut(rest, "\nfunc ")
	return body
}

// TestSourcingReadersSpellNothingThemselves pins that each of sourcingReaders
// composes BinSourceableSQL or its stock half and names none of handSpelled.
//
// MUTATION: put `AND b.claimed_by IS NULL` back into availablePoolByPayload:
// the test names the reader and the clause.
func TestSourcingReadersSpellNothingThemselves(t *testing.T) {
	t.Parallel()
	for _, r := range sourcingReaders {
		body := readBody(t, r.file, r.fn)
		for _, clause := range handSpelled {
			if strings.Contains(body, clause) {
				t.Errorf("%s (%s) spells %q itself.\n\n"+
					"That clause belongs to bins.BinSourceableSQL. Six readers spelling it "+
					"separately is the drift the 2026-09-14 collapse ended: they disagreed on "+
					"off-spec statuses, on the bin-type rule and on disabled nodes, and nothing "+
					"said so until a golden file was built. Compose the predicate (or a named "+
					"part of it) instead.",
					r.fn, r.file, clause)
			}
		}
		if !strings.Contains(body, "BinSourceableSQL") &&
			!strings.Contains(body, "BinCarriesSourceableStockSQL") {
			t.Errorf("%s (%s) composes neither BinSourceableSQL nor its stock half — "+
				"a sourcing reader that references the shared predicate nowhere is "+
				"answering the question some other way", r.fn, r.file)
		}
	}
}

// TestNoBinStatusRejectListSurvives pins that no code line in shingo-core
// spells a bin-status reject-list, outside the one frozen file. The status
// column has no CHECK constraint, so a reject-list admits every status it
// forgot to name; sourcing reads the allow-list, SourceableStatusSQL. The
// frozen file is service/inventory_system_count.go, whose outOfLoopFilterSQL
// both system totals compose: a physical count fails open on an unknown status
// where a sourcing reader fails closed. Order and leg statuses are other
// columns; the bin literals matched keep them out.
//
// MUTATION: restore a reject-list in availablePoolByPayload: the test names the line.
func TestNoBinStatusRejectListSurvives(t *testing.T) {
	t.Parallel()

	// Physical-inventory totals, never sourcing (the doc says why).
	frozen := map[string]bool{
		"inventory_system_count.go": true,
	}

	rejectList := regexp.MustCompile(`status NOT IN \([^)]*'(maintenance|flagged|retired|quality_hold)'`)

	var offenders []string
	for _, path := range moduleGoFiles(t) {
		if frozen[filepath.Base(path)] {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue // a comment recording the history is not a spelling
			}
			if rejectList.MatchString(line) {
				offenders = append(offenders, path+": "+strings.TrimSpace(line))
			}
		}
	}
	if len(offenders) > 0 {
		t.Errorf("a bin-status REJECT-LIST is back:\n  %s\n\n"+
			"Use bins.SourceableStatusSQL. A reject-list admits every status it does "+
			"not name, the column has no CHECK constraint, and write-time validation "+
			"is deferred so off-spec values are representable — so the list is wrong "+
			"the day anyone hand-corrects a row.",
			strings.Join(offenders, "\n  "))
	}
}

// moduleGoFiles returns every non-test .go file in the shingo-core module,
// walked down from its go.mod with testdata, node_modules and .git skipped. A
// walk, not a list of roots: a list misses every directory below its roots
// (store/internal/helpers, where the predicate lives; dispatch's
// sub-packages) and narrows quietly each time a package is split.
func moduleGoFiles(t *testing.T) []string {
	t.Helper()

	root, err := filepath.Abs(filepath.FromSlash("../.."))
	testutil.MustNoErr(t, err, "resolve module root")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s has no go.mod (%v) — this guard walks the module "+
			"from store/bins, so a move breaks its bearings; repoint it rather than "+
			"deleting it", root, err)
	}

	var out []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// testdata holds golden fixtures, not code.
			if d.Name() == "testdata" || d.Name() == "node_modules" || d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		out = append(out, path)
		return nil
	})
	testutil.MustNoErr(t, err, "walk module")
	if len(out) < 100 {
		t.Fatalf("walked only %d .go files from %s — a guard that silently walks "+
			"nothing passes on nothing", len(out), root)
	}
	return out
}

// goPredicates are the pure Go predicates dispatch judges bins with where a
// door lists them (ListBinsByNode, a loader's pool) instead of asking SQL:
// binresolver.BinUnavailableReasonFor and binsource.RejectReason. The
// clause list cannot speak about them; what they must not lose is the bin-type
// arm, or a bin every SQL sourcing reader refuses counts as stock that nothing
// can fetch.
var goPredicates = []struct{ file, fn, must string }{
	{"../../dispatch/binresolver/helpers.go", "func BinUnavailableReasonFor(", "binTypes.Permits"},
	{"../../dispatch/binsource/source.go", "func RejectReason(", "binTypeReject"},
}

// TestGoPredicatesKeepTheBinTypeArm pins each of goPredicates to its bin-type
// call.
//
// MUTATION: delete the Permits call from BinUnavailableReasonFor: the test
// names the function.
func TestGoPredicatesKeepTheBinTypeArm(t *testing.T) {
	t.Parallel()
	for _, p := range goPredicates {
		body := readBody(t, p.file, p.fn)
		if !strings.Contains(body, p.must) {
			t.Errorf("%s (%s) no longer consults the bin-type rule (looked for %q).\n\n"+
				"payload_bin_types is hard where it has rows: a part may only travel in "+
				"a carrier the plant declares for it. This predicate is one of the two "+
				"the three dispatch doors reduce to, so dropping the arm re-opens the "+
				"gap at all three at once — and the bins it admits are ones every SQL "+
				"sourcing reader refuses, so they become stock nothing can fetch.",
				p.fn, p.file, p.must)
		}
	}
}

// onLineComplement are the two readers that answer "is it already at the
// line", the staged-at-line complement of the sourcing question. Their
// `b.status = 'staged'` term keeps them the complement: sourcing excludes
// staged (BinCarriesSourceableStockSQL; an operator is working at it), and
// these count only staged. Without it a reader answers the sourcing question
// wrongly, with no compile error.
var onLineComplement = []struct{ file, fn string }{
	{"../sourceability/read.go", "func onLinePoolByProcess("},
	{"../sourceability/read_page.go", "func OnLineBreakdownByProcess("},
}

// TestOnLineComplementStaysTheComplement pins each onLineComplement reader's
// staged term and its BinAtLiveNodeSQL arm.
//
// MUTATION: delete the staged term from onLinePoolByProcess: the test names
// the reader.
func TestOnLineComplementStaysTheComplement(t *testing.T) {
	t.Parallel()
	for _, r := range onLineComplement {
		body := readBody(t, r.file, r.fn)
		if !strings.Contains(body, `b.status = 'staged'`) {
			t.Errorf("%s (%s) lost its `status = 'staged'` term.\n\n"+
				"That term is the ONLY thing separating this reader from a sourcing "+
				"reader. Sourcing excludes staged; this counts only staged. Without it "+
				"the two questions collide and this becomes a seventh spelling of "+
				"'may this bin be sourced' that answers it wrongly.", r.fn, r.file)
		}
		// The disabled-node rule binds them too: a dead node holds no countable
		// stock.
		if !strings.Contains(body, "BinAtLiveNodeSQL") {
			t.Errorf("%s (%s) no longer composes BinAtLiveNodeSQL — a switched-off "+
				"node is dead to automation, counting included", r.fn, r.file)
		}
	}
}
