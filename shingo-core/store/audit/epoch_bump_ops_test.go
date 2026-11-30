package audit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// epoch_bump_ops_test.go — the enforcement half of EpochBumpOps, a claim about
// code elsewhere that no type holds. A missing op makes CarrierBindings walk
// past a real boundary and join two bindings into one, reporting an age too
// LONG: a stale-binding candidate made of a bookkeeping gap, on a page whose
// rows are meant to be worth walking to. So the set is checked against the
// source it describes, read as DATA, not imported (store/audit must not import
// service).

// TestEpochBumpOpsCoversEveryBumpSite pins the number of bumpEpoch call sites.
//
// It cannot prove that each site writes an op in the set — that would need to
// follow control flow — but it can make a new site impossible to add quietly.
// The failure lands on the person adding the bump, in a diff, with this comment
// in view.
func TestEpochBumpOpsCoversEveryBumpSite(t *testing.T) {
	path := filepath.Join("..", "..", "service", "bin_manifest.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (this test is the only thing holding EpochBumpOps to the "+
			"code it describes; if the file moved, repoint it rather than deleting it)", path, err)
	}

	// Call sites, not the declaration: every caller passes the transaction first,
	// and `func (s *BinManifestService) bumpEpoch(tx *sql.Tx` would otherwise
	// match too. The `s.` prefix is required, which is also what makes the
	// second check below meaningful.
	sites := regexp.MustCompile(`(?m)^\s*(?:if\s+)?(?:_|\w+)?(?:,\s*\w+)?\s*(?::?=\s*)?s\.bumpEpoch\(tx,`).
		FindAllIndex(src, -1)

	// Seven sites: set_for_production, clear_and_claim, the clear site (its op a
	// parameter: clear_for_reuse, released_capture_empty), sync_uop_and_claim,
	// edge_rollback's rebase, and the two release arms, which bump only for a
	// release without a matching fence (their ops left the set). The lift's bump
	// is no such site (TestTheLiftIsTheOneUnannouncedBump). A NEW SITE is counted.
	const wantSites = 7
	if len(sites) != wantSites {
		t.Errorf("service/bin_manifest.go has %d s.bumpEpoch(tx, …) call sites; this test is "+
			"pinned at %d.\n\nIf a site was ADDED, find which audit op its function writes "+
			"and make sure that op is in EpochBumpOps — a boundary op missing from that set "+
			"makes CarrierBindings join two bindings into one and report an age that is too "+
			"long, which manufactures a stale-binding candidate. Then update this number.\n\n"+
			"If a site was REMOVED, check whether its op still belongs in the set at all.",
			len(sites), wantSites)
	}
}

// TestEveryBumpGoesThroughTheAnnouncingWrapper holds bumpEpochRaw to one
// caller, the announcing wrapper: s.bumpEpoch ends the carrier's generation and
// tells the station holding it, and the two should not come apart. A raw bump
// from a reset path is a reset never announced; the station goes on counting
// under the ended generation and Core discards every count, silently.
//
// Scar: at Hopkinsville unannounced resets discarded half of all production
// counts, silently, for as long as nobody looked.
func TestEveryBumpGoesThroughTheAnnouncingWrapper(t *testing.T) {
	path := filepath.Join("..", "..", "service", "bin_manifest.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	// Call sites of the raw bump, excluding its own declaration.
	raw := regexp.MustCompile(`(?m)^\s*(?:if\s+)?(?:_|\w+)?(?:,\s*[\w, ]+)?\s*(?::?=\s*)?bumpEpochRaw\(tx,`).
		FindAllIndex(src, -1)

	if len(raw) != 1 {
		t.Errorf("bumpEpochRaw has %d call sites, want exactly 1 (the announcing wrapper).\n\n"+
			"A reset path calling the raw bump directly bumps the generation and tells "+
			"nobody. The station goes on reporting counts stamped with the generation "+
			"that just ended, Core discards them as stale, and nothing anywhere says so. "+
			"That is the Hopkinsville count loss — 49%% of production counts, ongoing, "+
			"invisible until somebody queried the audit table.\n\n"+
			"If you need the bump without the announcement, say why at the call site and "+
			"change this test deliberately. Do not change it to make a build pass.",
			len(raw))
	}
}

// TestEpochBumpOpsIsASupersetOfTheReleaseFamily holds the two op sets apart
// deliberately: ReleaseFamilyOps answers "was the carrier emptied" and
// excludes clear_and_claim; EpochBumpOps answers "did the count start over",
// and clear_and_claim does. A release ends no generation (the lift does), so
// every release-family op is in exactly one of EpochBumpOps and
// ReleaseDeclarationOps: a declaration treated as a boundary would cut a
// binding at the release click, minutes before the carrier left. It also
// names the non-boundary ops that should stay out.
//
// Scar: cycle_count is the load-bearing exclusion. As a boundary it would cut
// the longest binding in a Springfield dump (23 days, recounted in the
// middle) in two and hide it from the candidate list.
func TestEpochBumpOpsIsASupersetOfTheReleaseFamily(t *testing.T) {
	bump := map[string]bool{}
	for _, op := range EpochBumpOps {
		if bump[op] {
			t.Errorf("EpochBumpOps lists %q twice", op)
		}
		bump[op] = true
	}
	declaration := map[string]bool{}
	for _, op := range ReleaseDeclarationOps {
		declaration[op] = true
		if bump[op] {
			t.Errorf("%q is a release declaration (D11 (i): no bump at the release) and is in "+
				"EpochBumpOps; it would cut every binding at the release click", op)
		}
	}

	for _, op := range ReleaseFamilyOps {
		if !bump[op] && !declaration[op] {
			t.Errorf("%q is in ReleaseFamilyOps but in neither EpochBumpOps nor "+
				"ReleaseDeclarationOps. Decide whether it ends the generation (a boundary "+
				"CarrierBindings must see) or declares a count inside it.", op)
		}
	}

	// The ops that are in this set and NOT in the release family, named
	// explicitly so the difference between the sets stays deliberate. lifted
	// is where a released carrier's generation ends.
	for _, op := range []string{OpSetForProduction, OpClearAndClaim, OpSyncUOPAndClaim, OpLifted} {
		if !bump[op] {
			t.Errorf("%q is missing from EpochBumpOps. It is not an unload — which is why "+
				"ReleaseFamilyOps excludes it — but it does start the count over.", op)
		}
	}

	// AND THE ONES THAT MUST NOT BE HERE, cycle_count first (the doc's Scar):
	// BinService.RecordCount corrects the count INSIDE a binding, no bump.
	for _, op := range []string{
		OpCycleCount, OpManifestConfirmed, OpManifestUnconfirmed, OpStaleEpochDropped, OpPayloadMismatchDropped,
		OpPayloadBoundFirstDelta, OpPayloadReboundWithInventory,
		OpOperatorOverrideReleasePartial, OpOperatorOverridePullParts, OpAfterLift, OpReleaseDeclaredFull,
		OpTotesDeclared, OpTotesEdited,
	} {
		if bump[op] {
			t.Errorf("%q is in EpochBumpOps and does not bump the epoch. A non-boundary op "+
				"treated as a boundary SHORTENS every binding it appears in, which hides "+
				"real stale bindings — the failure that points the reassuring way.", op)
		}
	}
}

// TestReleaseDeclaredFullIsNeitherBumpNorUnload holds the declared-full stamp
// out of both op sets. The superset test above checks what it names and cannot
// see a wrong inclusion of an op it does not, so this one names it.
//
// It is not a boundary: it corrects the count inside the binding the
// set_for_production written just before it started, like cycle_count, and an
// op in EpochBumpOps also writes an ExcBoundary row on every append, which
// would cut the binding at the release. It is not an unload: the carrier
// leaves FULL, and ReleaseFamilyOps feeds the footprint chart's unloads.
func TestReleaseDeclaredFullIsNeitherBumpNorUnload(t *testing.T) {
	for _, set := range []struct {
		name string
		ops  []string
	}{
		{"EpochBumpOps", EpochBumpOps},
		{"ReleaseFamilyOps", ReleaseFamilyOps},
		{"ReleaseDeclarationOps", ReleaseDeclarationOps},
	} {
		for _, op := range set.ops {
			if op == OpReleaseDeclaredFull {
				t.Errorf("%q is in %s. A declared-full stamp changes the count inside its binding "+
					"and the carrier leaves full: it is neither a boundary nor an unload.", op, set.name)
			}
		}
	}
	if OpReleaseDeclaredFull != "release_declared_full" {
		t.Errorf("OpReleaseDeclaredFull = %q; historical rows carry \"release_declared_full\"", OpReleaseDeclaredFull)
	}
}

// TestTheLiftIsTheOneUnannouncedBump holds the named exception to "bump and
// announce are inseparable". Every generation bump in Core is one SQL fragment,
// delta_epoch=delta_epoch+1, carried by two statements: bumpEpochRaw, behind the
// announcing wrapper, and the lift's own UPDATE (bins.LiftToTransitTx). The
// lift sends no uop_adjustment: the bin is at _TRANSIT, which no station
// models, and the pickup message, written in the same transaction with the new
// Epoch, is the announcement. A third statement is a bump nobody hears of. The
// scan reads every non-test Go file of the module, comments included. When the
// lift announces through bumpEpoch, or its bump leaves the lift, this table
// changes in the same commit.
func TestTheLiftIsTheOneUnannouncedBump(t *testing.T) {
	want := map[string]int{
		"service/bin_manifest.go": 1, // bumpEpochRaw, behind the announcing wrapper
		"store/bins/bins.go":      1, // LiftToTransitTx: the pickup message is the announcement
	}
	bumpRE := regexp.MustCompile(`delta_epoch\s*=\s*delta_epoch\s*\+`)
	root := filepath.Join("..", "..")
	got := map[string]int{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if n := len(bumpRE.FindAllIndex(src, -1)); n > 0 {
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			got[filepath.ToSlash(rel)] = n
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	for f, n := range got {
		if want[f] != n {
			t.Errorf("%s carries %d generation bump(s) (delta_epoch=delta_epoch+…), want %d. A bump outside "+
				"bumpEpoch tells no station; the lift is the one named exception (its pickup message is the "+
				"announcement). Route a new bump through s.bumpEpoch.", f, n, want[f])
		}
	}
	for f, n := range want {
		if got[f] != n {
			t.Errorf("%s carries %d generation bump(s), want %d: the census no longer matches the code", f, got[f], n)
		}
	}
}
