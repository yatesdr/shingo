package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
)

// TestCrossCreator_UnloaderBudget_OperatorAndAutomatic is the never-2N property
// stated across ASKERS rather than within one. Two independent paths can ask for
// a full into the same unloader window — the operator's RequestFullBin button and
// the automatic U1 (offerUnloaderFulls) — and the invariant is a property of the
// window, decided once on Core. Whichever asks first, the second's answer finds
// the window spoken for.
//
// The automatic_then_operator row was red once, when RequestFullBin created its
// order directly with no in-flight count: an operator tap while a U1 was already
// inbound produced two fulls for a one-bin window.
func TestCrossCreator_UnloaderBudget_OperatorAndAutomatic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		first, second string
	}{
		{name: "automatic_then_operator", first: "automatic", second: "operator"},
		{name: "operator_then_automatic", first: "operator", second: "automatic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			answerLoaderAsks(t, eng)
			nodeID := seedCapManualSwap(t, db, "XC-"+tc.name, "XC-ULD", protocol.ClaimRoleConsume, []string{"PART-A"}, 0, false)
			seedCoreLoader(t, eng, sharedLoaderInfo("XC-ULD", "consume", "operator", "PART-A", 0, 0))
			holdSweep(t, eng, nil)

			uld, err := eng.loaders().LoaderAt(domain.NodeID("XC-ULD"), domain.RoleConsume)
			if err != nil || uld == nil {
				t.Fatalf("resolve unloader: err=%v nil=%v", err, uld == nil)
			}

			fire := map[string]func(){
				"automatic": func() { eng.offerUnloaderFulls(uld, []domain.PayloadCode{"PART-A"}) },
				"operator":  func() { _, _ = eng.RequestFullBin(nodeID, "PART-A") },
			}

			fire[tc.first]()
			awaitAsks(t, eng)
			if got := inFlightFulls(t, db, []string{"XC-ULD"}); got != 1 {
				t.Fatalf("%s creator made %d fulls, want 1 — the fixture is not exercising it, so the second half proves nothing", tc.first, got)
			}
			fire[tc.second]()
			awaitAsks(t, eng)
			if got := inFlightFulls(t, db, []string{"XC-ULD"}); got != 1 {
				t.Fatalf("%s after %s: %d in-flight fulls at a one-window unloader, want 1. "+
					"Both askers are one decision on Core; this is a second full ordered into a window that already has one inbound.",
					tc.second, tc.first, got)
			}
		})
	}
}

// retrieveCreatorSites lists every non-test call site of the exported
// retrieve-order constructor.
//
// THERE IS ONE NAME NOW, and there used to be two: CreateRetrieveOrder and
// CreateRetrieveOrderWithOrigin, wrapping one unexported body. This census
// carried both needles because counting either alone undercounted —
// the loader L1 (then fireThresholdL1, since retired into stageOperatorEmpty) and
// the unloader U1 went through the attributed name and were
// invisible to a grep for the plain one.
//
// The unattributed twin is deleted (origin is a required argument now), so the
// second needle became a duplicate of the first and every site was counted
// TWICE — 18 against an expected 9, which is how this test reported the merge.
// The count below is unchanged at 9: no creator was added or removed.
func retrieveCreatorSites(t *testing.T) []string {
	t.Helper()
	// Package dir is the test's CWD, so these are stable regardless of where
	// `go test` was invoked from.
	dirs := []string{".", "../www", "../orders"}
	needles := []string{".CreateRetrieveOrder("}
	var sites []string
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatalf("read %s: %v", d, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			p := filepath.Join(d, e.Name())
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			for i, line := range strings.Split(string(b), "\n") {
				for _, n := range needles {
					if strings.Contains(line, n) {
						sites = append(sites, fmt.Sprintf("%s:%d", filepath.ToSlash(p), i+1))
					}
				}
			}
		}
	}
	return sites
}

// TestCensus_RetrieveOrderCreatorSites is a tripwire, not a behavior test. The
// never-2N invariant is only as good as the list of writers it covers, and that
// list has been wrong before: a comment claiming every empty-firing writer routed
// through the reservation seam survived two review rounds while three paths
// bypassed it.
//
// Every retrieve a loader or unloader ASKS for is Core's to make now (the
// loader retrieve ask). What is left here is the retrieves the Edge still
// makes: to a destination no loader owns, or a claim's own delivery, which can
// name a loader window (a changeover's retrieve; the owner's ruling 1,
// 2026-10-20) and is held against Core's asks by the window choice's arms, not
// by a count here. A change to this count means a retrieve-order creator was
// added or removed. That is not a failure — it is a prompt: a new site that
// replenishes a loader belongs on the ask, not here.
func TestCensus_RetrieveOrderCreatorSites(t *testing.T) {
	t.Parallel()
	// 11 since primeBarePressIndexPositions (operator_produce.go) gave REQUEST
	// EMPTY BIN the partial-empty prime that until 2026-08-26 only REQUEST SWAP
	// had. Censused, and it lands the same way as the prime already counted
	// here: the delivery node is a press's bare paired position, never a loader
	// window, so it does NOT belong behind withLoaderBudget. It takes the same
	// Engine.primeResv lock keyed by the CORE node, which is what serialises the
	// two prime doors against each other. See that function's SCOPE comment.
	//
	// 12 since applySpotPlan (keep_staged_spot.go): a keep-staged refill to a
	// line's inbound staging. Censused; not a loader window, so outside
	// withLoaderBudget, under the same primeResv lock.
	//
	// 13 since applyProduceEmptyLine (operator_produce.go): an empty to a
	// single-robot produce line Core reports bare. Censused; the line, not a
	// loader window, so outside withLoaderBudget, under the same primeResv lock.
	//
	// 12 again since REQUEST EMPTY BIN goes through the produce request's own
	// plan and apply: primeBarePressIndexPositions, its copy of the prime, is
	// gone, and its primes are created by createPrimes, which took over
	// applyProducePlan's own site when the empty to a bare press line came to
	// carry primes too.
	//
	// 7 with SEND BACK's pull (SendBack): a retrieve no loader asked for, on
	// the outside's own process node. A plain CreateRetrieveOrder stating its
	// want since the want went on the wire; it was CreateTopsAndBottomsPull,
	// the same body's other door, counted with it.
	//
	// 11 since REQUEST EMPTY BIN refuses a mode outside the configurable set:
	// requestEmptyAtLegacyLine, the retrieve it made for one, is gone. It was
	// never behind withLoaderBudget (the line, not a loader window).
	//
	// 9 since an operator's empties at a loader are Core's to order (the
	// loader.retrieve ask, askLoaderEmpties): stageOperatorEmpty (the window-free
	// push) and requestEmptyAtManualSwapLoader (REQUEST EMPTY at a loader) create
	// nothing here.
	//
	// 6 since the rest are asked of Core too: CreateRetrieveForAPI at a loader
	// window, RequestFullBin and the unloader's U1 (fireUnloaderFulls, gone).
	// Left: createRetrieveDirect (the API to a destination no loader owns), the
	// changeover's one (createRetrieveFromSpec), the bare produce line's empty
	// (applyProduceEmptyLine) and SEND BACK's pull.
	//
	// 6 since a carrier to a position other than the line has one maker
	// (carrierToPosition): the press prime and the keep-staged refill.
	//
	// 5 since the hand-walked changeover stage door (StageNodeChangeoverMaterial)
	// went with its button (brief J J2).
	const want = 5
	sites := retrieveCreatorSites(t)
	if len(sites) != want {
		t.Errorf("retrieve-order creator sites = %d, expected %d.\nA creator was added or removed. Re-run the census and update this count WITH the seam's scope comment.\nSites:\n  %s",
			len(sites), want, strings.Join(sites, "\n  "))
	}
}
