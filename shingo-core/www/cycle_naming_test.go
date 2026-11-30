package www

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestCycleNamesOneMeasurement pins that "cycle" names one measurement: exactly
// one route in router.go contains it, /cycle-time (consecutive PLC ticks out of
// bin_uop_ledger, one part crossing one station). A regression is somebody
// adding a route, so it is asserted on router.go's source, where a route is
// added; chi exposes its tree only on a built router, which needs an engine.
//
// Scar: /api/parts/cycle-time once averaged mission_telemetry.duration_ms, a
// robot's journey, under the same word: two grains, two tables, no shared key.
func TestCycleNamesOneMeasurement(t *testing.T) {
	src, err := os.ReadFile("router.go")
	testutil.MustNoErr(t, err, "read router.go")

	// r.Get("/path", ...), r.Post(...), and so on — path literals only.
	routePat := regexp.MustCompile(`r\.(?:Get|Post|Put|Patch|Delete|Head|Handle)\("([^"]+)"`)
	var cycleRoutes []string
	for _, m := range routePat.FindAllStringSubmatch(string(src), -1) {
		if strings.Contains(strings.ToLower(m[1]), "cycle") {
			cycleRoutes = append(cycleRoutes, m[1])
		}
	}

	// EXACTLY ONE, and it is named here so the failure says which one is new.
	const theOne = "/cycle-time"
	if len(cycleRoutes) != 1 || cycleRoutes[0] != theOne {
		t.Errorf("routes matching \"cycle\" = %v, want exactly [%s].\n\n"+
			"\"Cycle time\" in this codebase means ONE measurement: the interval between "+
			"consecutive units at a station, from consecutive PLC ticks in bin_uop_ledger. "+
			"It does not mean a mission duration, an order's end-to-end time, or a takt — "+
			"/api/parts/cycle-time used to mean the first of those and was renamed to "+
			"/api/parts/mission-duration (since removed) for exactly this reason.\n\n"+
			"If the new route measures the same thing at a different grain, put the grain "+
			"in the path (/cycle-time/{station}). If it measures something else, name it "+
			"after what it measures and update this test with the reason.",
			cycleRoutes, theOne)
	}

	// The old spelling must not come back as a route. A reinstated alias is the same defect wearing a compatibility
	// argument: two live names for one endpoint is what makes the word ambiguous
	// again, and it would be permanent.
	if strings.Contains(string(src), "/parts/cycle-time") {
		t.Error("router.go registers /parts/cycle-time again. That endpoint averages " +
			"mission_telemetry.duration_ms — a carrying mission's duration, not a cycle " +
			"time; it was renamed /parts/mission-duration and then removed for want of a " +
			"caller. Bringing the old name back would restore the ambiguity.")
	}
}
