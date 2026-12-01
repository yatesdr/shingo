package planttime_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingo/shared/planttime"
)

// TestServerClock_PlantIsWallAtOneTimesAndUnbadged: with no SimClock (a
// plant), the page is told wall time at 1x and wears no badge.
func TestServerClock_PlantIsWallAtOneTimesAndUnbadged(t *testing.T) {
	clock.SetDefault(clock.Real())
	sc := planttime.CurrentServerClock()
	if sc.Sim {
		t.Error("Sim = true with no SimClock installed")
	}
	if sc.Speed != 1 {
		t.Errorf("Speed = %v, want 1", sc.Speed)
	}
	if got := planttime.SimBadge(time.UTC); got != "" {
		t.Errorf("SimBadge = %q on a plant, want empty — a production page must not claim to be simulated", got)
	}
	if _, err := time.Parse(time.RFC3339Nano, sc.Now); err != nil {
		t.Errorf("Now %q is not RFC3339: %v", sc.Now, err)
	}
}

// TestServerClock_SimReportsSimulatedNowAndLabelsItself: on a sim stack the
// page is told simulated now and the multiplier, and the badge says so.
//
// Scar: the UI once computed every elapsed reading as the browser's Date.now()
// minus a server stamp. On the sim rig simulated time ran weeks ahead of the
// wall, so every difference was negative, formatDuration clamped it to zero,
// and every live duration read "0 s" for months, the one instrument that
// tells backpressure from a wedge.
func TestServerClock_SimReportsSimulatedNowAndLabelsItself(t *testing.T) {
	// A past origin, like a real anchor: sim-now = epoch + speed x (wallNow -
	// anchor), so the clock is already ahead of the wall. A future origin
	// would put simulated time behind, which no minted anchor produces.
	epoch := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	sim, _ := clock.BuildSimClock(epoch, epoch, 2, 0)
	clock.SetDefault(sim)
	t.Cleanup(func() { clock.SetDefault(clock.Real()) })

	sc := planttime.CurrentServerClock()
	if !sc.Sim {
		t.Error("Sim = false with a SimClock installed")
	}
	if sc.Speed != 2 {
		t.Errorf("Speed = %v, want 2", sc.Speed)
	}
	got, err := time.Parse(time.RFC3339Nano, sc.Now)
	if err != nil {
		t.Fatalf("Now %q: %v", sc.Now, err)
	}
	// Simulated, not wall: at 2x from a 2020 origin the clock stands years
	// ahead of the machine's.
	if d := time.Until(got); d < 365*24*time.Hour {
		t.Errorf("Now = %s is only %s ahead of wall; a 2x clock from 2020 should be years ahead", got, d)
	}
	if got.Before(epoch) {
		t.Errorf("Now = %s is before the epoch %s", got, epoch)
	}

	badge := string(planttime.SimBadge(time.UTC))
	if !strings.Contains(badge, "SIM 2") {
		t.Errorf("badge = %q, want it to name SIM and the multiplier", badge)
	}
	if !strings.Contains(badge, "sim-badge") {
		t.Errorf("badge = %q, want the class the stylesheet targets", badge)
	}
}

// TestServerClockJS_IsParseableJSON: the inline the page head carries is valid
// JSON, as the template drops it into `window.SHINGO_CLOCK = {{ serverClock }}`
// and a broken literal there stops every script on the page.
func TestServerClockJS_IsParseableJSON(t *testing.T) {
	clock.SetDefault(clock.Real())
	var sc planttime.ServerClock
	testutil.MustNoErr(t, json.Unmarshal([]byte(planttime.ServerClockJS()), &sc), "ServerClockJS is not JSON")
	if sc.Now == "" || sc.Speed == 0 {
		t.Errorf("round-tripped %+v, want a populated clock", sc)
	}
}
