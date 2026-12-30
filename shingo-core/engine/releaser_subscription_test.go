package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingocore/dispatch"
)

// TestDeclaredReleaserEventsAreSubscribed is the subscription half of the
// releaser inventory: an event named in causeReleasers must be wired to the
// re-driver that serves the population claiming it; dispatch declares the
// table and cannot check it, as engine owns the subscriptions. It reads the
// wiring source: each population's re-driver is called in a wiring function
// that subscribes every event the table names for it.
//
// MUTATION: delete the EventBinEnteredTransit subscription from
// wireLaneGateHandlers — this fires naming the event, both lane populations, and
// the file it should be in.
func TestDeclaredReleaserEventsAreSubscribed(t *testing.T) {
	t.Parallel()

	// Where each population's re-driver is wired: the lane populations and the
	// acquiring set separately. The table turn's is no bus subscription (the
	// vendor status handler's staged arm and the robot poll call it); each of
	// its events must appear in one of its files, and each file must call it.
	wiringFor := map[string][]string{
		"Dispatcher.EvaluateGroupReleases":    {"wiring_lane_gate.go"},
		"Dispatcher.RedriveHeldCompoundLegs":  {"wiring_lane_gate.go"},
		"Dispatcher.RedriveVacateOnLift":      {"wiring_lane_gate.go"},
		"fulfillment.Scanner.Trigger":         {"wiring.go"},
		"Dispatcher.AdvanceCompoundOrder":     {"wiring.go"},
		"Dispatcher.RedriveTableTurns":        {"wiring_vendor_status.go", "engine_background.go"},
		"Dispatcher.RedriveUnsettledReleases": {"wiring_vendor_status.go"},
		"Dispatcher.RedriveRedirects":         {"wiring_vendor_status.go"},
	}

	sources := map[string]string{}
	for _, f := range []string{"wiring_lane_gate.go", "wiring.go", "wiring_vendor_status.go", "engine_background.go"} {
		b, err := os.ReadFile(filepath.Join("..", "engine", f))
		if err != nil {
			// The test runs with the package dir as cwd; fall back to a bare read.
			b, err = os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
		}
		sources[f] = string(b)
	}

	for _, pop := range dispatch.DeclaredWaitPopulations() {
		// Station-owned populations have no subscription to find: their releaser
		// is a wire message the station sends (protocol.TypeOrderRelease). Skipped
		// on the owner, not the population's name, so a new station-owned
		// population is covered the day it is added.
		if pop.Owner == string(dispatch.OwnerStation) {
			continue
		}
		files, ok := wiringFor[pop.Redriver]
		if !ok {
			t.Errorf("population %q names re-driver %q, and this test does not know which wiring "+
				"file registers it. Either the re-driver moved or a new population was added "+
				"without wiring — say which file, so the events below can be checked against it",
				pop.Population, pop.Redriver)
			continue
		}

		// The re-driver must actually be called from the wiring, in every file
		// named for it.
		call := shortName(pop.Redriver) + "("
		calledIn := ""
		for _, file := range files {
			if !strings.Contains(sources[file], call) {
				t.Errorf("population %q declares re-driver %q, but %s never calls it — the events below "+
					"are subscribed to something else, or to nothing",
					pop.Population, pop.Redriver, file)
				continue
			}
			calledIn += sources[file]
		}

		for _, ev := range pop.Events {
			// A subscription registers the event type as the trailing argument of
			// SubscribeTyped / SubscribeTypes. Requiring the identifier to appear in
			// a file that also calls the re-driver is the structural claim.
			if !strings.Contains(calledIn, ev) {
				t.Errorf("population %q declares %s as a releaser, but %v does not mention it. "+
					"Either the subscription was removed — in which case a quiesced set of waits "+
					"under this population now depends entirely on the floor — or the table is "+
					"claiming coverage it does not have",
					pop.Population, ev, files)
			}
		}
	}
}

// shortName turns "Dispatcher.EvaluateGroupReleases" into "EvaluateGroupReleases",
// which is how the call reads at the wiring site.
func shortName(qualified string) string {
	if i := strings.LastIndex(qualified, "."); i >= 0 {
		return qualified[i+1:]
	}
	return qualified
}
