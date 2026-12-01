package scenesim

import (
	"math/rand"
	"testing"
)

// deeperLaterWalls runs one seed of the deeper-later residual: a shallow store
// in flight, then a deeper store spawns (a retrieve freed the deep slot).
// classifyLaneEntry parks a store only for a deeper cross-origin store, so the
// deeper is admitted and races, and if the shallow bin lands first it walls the
// deeper. gated=true holds the deeper until the shallower completes (a
// symmetric Tier 2), gated=false is the classifier as built. It returns whether
// the deeper walled. The symmetric hold is measured, not asserted: once the
// shallow bin is down the deep slot behind it is unreachable, so the cure is
// re-resolving the deep slot, not timing.
func deeperLaterWalls(t *testing.T, seed int, gated bool) bool {
	t.Helper()
	rng := rand.New(rand.NewSource(int64(seed)))
	sc := wideLaneScene(t, 4)
	sim := New(sc, Options{Watchdog: 80})
	sim.SetMouthGate(true)
	sim.SetPriorityOnly(true) // production physics
	sim.PlaceBin("S2")
	sim.PlaceBin("S3")

	// Shallow store → S0, dispatched first and already in flight.
	_ = sim.AddRobot("shallow", "AISLE")
	sim.SetRobotApproach("shallow", 1+rng.Intn(3))
	_ = sim.Submit("shallow", storeReq("shallow", "LINE", "S0"), false)

	if gated {
		// Symmetric Tier 2: hold the deeper until the shallower completes.
		for range 400 {
			sim.Tick()
			if sim.AllIdle() {
				break
			}
		}
	} else {
		// One-sided (as built): the deeper admits while the shallower is in flight.
		for range 1 + rng.Intn(3) {
			sim.Tick()
		}
	}

	// Deeper store → S1 (a retrieve just freed it), random distance.
	_ = sim.AddRobot("deep", "AISLE")
	sim.SetRobotApproach("deep", 1+rng.Intn(8))
	_ = sim.Submit("deep", storeReq("deep", "LINE", "S1"), false)

	_, _, settled := sim.RunUntilIdle(600)
	return sim.BusyCount() > 0 || !settled
}

func TestDeeperLater_Residual(t *testing.T) {
	const seeds = 200
	oneSided, gated := 0, 0
	for seed := range seeds {
		if deeperLaterWalls(t, seed, false) {
			oneSided++
		}
		if deeperLaterWalls(t, seed, true) {
			gated++
		}
	}
	t.Logf("deeper-later residual — ONE-SIDED gate (as built): %d/%d seeds wall (%.0f%%)",
		oneSided, seeds, float64(oneSided)*100/seeds)
	t.Logf("deeper-later residual — symmetric Tier-2b (park deeper until shallower done): %d/%d seeds wall (%.0f%%)",
		gated, seeds, float64(gated)*100/seeds)
	t.Logf("read: 2b does NOT rescue it — once the shallow bin is placed the deep slot behind it is unreachable; this is the banked late-binding case (re-resolve the deep slot). Owner decides accept-vs-latebinding.")
	if oneSided == 0 {
		t.Errorf("expected a measurable one-sided residual")
	}
}
