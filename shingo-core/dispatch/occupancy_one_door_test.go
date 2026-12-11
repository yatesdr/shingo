package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestOccupancyIsTakenOnlyAtTheKnownSeams pins the list of files that may write
// lane occupancy. Hold B records where a robot is, so a dispatch takes rows for
// the lanes it enters, not the lanes its plan names: a create bound for a gated
// lane stops at the mark, and that lane's row belongs to the tail append
// (appendGateTail). TakeLaneOccupancy is also the general "this order is in this
// lane" primitive, so the guard is on the seam list, not the rule: a new seam
// cannot appear without someone reading the rule here. A source test, since no
// fixture proves a call site is absent; the behaviour is
// TestGatedLeg_TakesNoOccupancyOnTheLaneItStandsOutsideOf. Test files are exempt.
//
// Scar: a stopped plant froze for 997 seconds on a row taken for a lane the
// robot stood outside of.
func TestOccupancyIsTakenOnlyAtTheKnownSeams(t *testing.T) {
	t.Parallel()

	// The doors themselves, and the seams allowed to open them.
	writers := map[string]string{
		"lane_gate.go":      "the two doors: TakeLaneOccupancy (by node) and takeLaneOccupancyByID (the gated append's)",
		"fleet_handover.go": "commitToFleet — every create seam funnels here, and its callers pass what they enter",
		// commitToFleet's take, MOVED rather than added: the occupancy row is one
		// of the hand's legs now, committed in one transaction with the slot, the
		// bins, the mouths and the status. It takes exactly the `entering` nodes
		// commitToFleet is handed, so the rule above — pass what you ENTER — is
		// still answered at commitToFleet's callers and nowhere else.
		"hand.go":               "acquireHand — commitToFleet's occupancy take, inside the hand's transaction",
		"compound.go":           "the compound leg, whose hand takes its pre-wait segment's nodes (PLAN §R.54)",
		"lane_gate_dispatch.go": "the gated append, which is the moment a staged robot actually enters",
		// A destination-deferred dig leg enters its destination lane at
		// release, when the destination first exists; the row is taken as
		// the tail is appended, as lane_gate_dispatch.go takes the inbound one.
		"dig_dwell.go": "the release-time resolver, which enters the destination lane it has just chosen",
	}
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read the dispatch package")
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if _, known := writers[name]; known {
			continue
		}
		src, rErr := os.ReadFile(filepath.Clean(name))
		if rErr != nil {
			t.Fatalf("read %s: %v", name, rErr)
		}
		for _, call := range []string{"AcquireOccupancy(", "TakeLaneOccupancy(", "takeLaneOccupancyByID("} {
			if strings.Contains(string(src), call) {
				t.Errorf("%s writes lane occupancy (%s), and it is not one of the known seams.\n"+
					"Hold B records where a robot IS. A new seam has to decide whether ITS dispatch is "+
					"the moment the robot enters — a create bound for a GATED lane stops at the mark and "+
					"its row belongs to the tail append, so passing the plan's endpoints raw declares a "+
					"robot inside a corridor it is standing next to. That phantom row refused the only "+
					"order able to break a four-order cycle on the rig, frozen 997 seconds (PLAN §R.54). "+
					"Pass what you ENTER: planNodes over the pre-wait segment — then add this file "+
					"here.", name, call)
				break
			}
		}
	}
}
