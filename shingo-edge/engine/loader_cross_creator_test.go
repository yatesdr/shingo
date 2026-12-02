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

// TestCrossCreator_UnloaderBudget_OperatorAndAutomatic: the operator's
// RequestFullBin and the automatic U1 (offerUnloaderFulls) both ask Core for a
// full into the same unloader window. Whichever asks first, the second finds the
// window spoken for: one full in flight, in either order.
//
// Scar: when RequestFullBin created its order directly with no in-flight count,
// an operator tap while a U1 was inbound ordered two fulls for a one-bin window.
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
// retrieve-order constructor, CreateRetrieveOrder, in this package, www and
// orders.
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

// TestCensus_RetrieveOrderCreatorSites is a tripwire over the retrieves the Edge
// still makes itself; every retrieve a loader or unloader asks for is Core's to
// make (the loader retrieve ask). The Edge's go to a destination no loader owns,
// or to a claim's own delivery, which can name a loader window (a changeover's
// retrieve) and is held against Core's asks by the window choice, not by a count
// here. A changed count is a prompt, not a failure: a new site that replenishes
// a loader belongs on the ask.
//
// Scar: a comment said every empty-firing writer went through the reservation
// seam; it survived two reviews while three paths bypassed it.
func TestCensus_RetrieveOrderCreatorSites(t *testing.T) {
	t.Parallel()
	// The five: createRetrieveDirect (the API, to a destination no loader owns),
	// createRetrieveFromSpec (the changeover's), applyProduceEmptyLine (the bare
	// produce line's empty), carrierToPosition (the press prime and the keep-staged
	// refill) and SendBack's pull.
	const want = 5
	sites := retrieveCreatorSites(t)
	if len(sites) != want {
		t.Errorf("retrieve-order creator sites = %d, expected %d.\nA creator was added or removed. Re-run the census and update this count WITH the seam's scope comment.\nSites:\n  %s",
			len(sites), want, strings.Join(sites, "\n  "))
	}
}
