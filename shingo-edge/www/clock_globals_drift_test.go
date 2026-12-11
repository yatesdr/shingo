package www

import (
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/clockglobals"
)

// TestEveryClockPageCarriesGlobals is Edge's half of the shared rule: a full
// page whose scripts reach a clock function in shared/clock.js must carry
// window.PLANT_TZ and window.SHINGO_CLOCK. The audit lives in
// shingo/shared/clockglobals because the contract does: clock.js ships from
// that module to both trees, and one rule implemented twice drifts.
//
// Scar: the clock globals were once inlined only in each tree's page chrome,
// and five full pages with their own head (the Edge's operator display, Core's
// three dashboard displays and heartbeat) went without them. clock.js fell back
// to the viewer's zone and clock without failing, so those boards read an hour
// off at a Central plant and looked normal.
func TestEveryClockPageCarriesGlobals(t *testing.T) {
	t.Parallel()
	// Edge spells inclusion two ways: the partial directly (the operator
	// kiosk, which has its own header) or the shared header that carries it.
	carriers := []string{
		`{{template "clock-globals"`,
		`{{template "header"`,
		"window.PLANT_TZ",
	}

	findings, subject, err := clockglobals.Audit(templatesFS, StaticFS(), carriers)
	testutil.MustNoErr(t, err, "audit")
	for _, f := range findings {
		t.Error(clockglobals.Explain(f))
	}

	// A guard that silently matches nothing is worse than no guard: if the
	// script resolver or the import walk breaks, every page trivially passes.
	if subject == 0 {
		t.Fatal("no Edge page was found to load a clock function — the script/import walk is " +
			"broken, not the templates (operator-display.html qualifies; header.html carries no module, each page names its own)")
	}
}
