package scenesim

import (
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
)

// Buried-retrieve pre-positioning, the sim half of dispatch's gated retrieve
// (TestGateChoreo_RetrieveContendedHoldsThenEvaluatorReleases): a retrieve
// whose bin is buried ships as an unsealed waybill that dwells at the lane's
// gate point while a dig holds the lane, so its drive overlaps the dig. It
// enters on the dig's completion, when the dig row goes, not on exposure, so
// the gain is travel overlap only: robots cannot pass in a lane, and a large
// win would mean the model had stopped respecting single-file physics.

// requireOutboundPhysics skips the caller unless the harness can model the
// simplest possible retrieve: one robot, one bin, no gate, no dig, no contention.
//
// Deliberately a live probe rather than a hardcoded skip. A t.Skip with a comment
// rots — it keeps skipping long after the reason is gone, and nothing tells you.
// This asks the harness the question every run, so the gate opens by itself.
func requireOutboundPhysics(t *testing.T) {
	t.Helper()
	sim := New(wideLaneScene(t, 3), Options{Watchdog: 200})
	sim.PlaceBin("S0")
	testutil.MustNoErr(t, sim.AddRobot("PROBE", "AISLE"), "probe AddRobot")
	testutil.MustNoErr(t, sim.Submit("PROBE", storeReq("probe", "S0", "LINE"), false), "probe Submit")
	if _, _, settled := sim.RunUntilIdle(200); !settled {
		t.Skip("scenesim has no outbound physics — a lone robot cannot pick a bin out of a " +
			"lane slot and carry it away, so a buried retrieve is not expressible. That is " +
			"README item 10 (digger flows, sim-only), and it gates increment 6. This guard " +
			"is self-clearing: these scenarios run as soon as the probe settles.")
	}
}

// gatedRetrieveReq is the buried-retrieve create: a dwell at the lane's gate
// point and nothing else. A gated store's create carries [pickup@source,
// wait@gate], work outside the lane before it dwells; a retrieve's pickup is
// the lane slot, so every block that does anything arrives in the tail, and
// the retrieve gains less than the store.
func gatedRetrieveReq(id, gate string) fleet.CreateOrderRequest {
	return fleet.CreateOrderRequest{
		OrderID:  id,
		Blocks:   []fleet.OrderBlock{{BlockID: id + "-w", Location: gate, BinTask: "Wait", Action: protocol.ActionWait}},
		Complete: false,
	}
}

// retrieveTail is what Core appends when the dig's mouth row clears. The slot
// is an argument because it is resolved at append time: a dig moves bins, so
// the slot the order was born wanting need not hold the bin when the lane
// opens, and production re-resolves it then (dispatch's rebindGatedPickup).
func retrieveTail(id, slot, dest string) []fleet.OrderBlock {
	return []fleet.OrderBlock{
		{BlockID: id + "-t1", Location: slot, BinTask: "JackLoad", Action: protocol.ActionPickup},
		{BlockID: id + "-t2", Location: dest, BinTask: "JackUnload", Action: protocol.ActionDropoff},
	}
}

// unburyReq is an unbury-only dig: lift the shallow blocker out of the lane and
// carry it away (production's PlanLaneMouthClear shape), leaving the buried
// target to a separate retriever once the lane opens. Submitted with dig=true,
// so it holds the lane mode-exclusive.
func unburyReq(id, slot, dest string) fleet.CreateOrderRequest {
	return storeReq(id, slot, dest)
}

// TestBuriedRetrieve_PrePositionsDuringDig: the retrieve's robot stands at the
// gate point while the dig still owns the lane, and does not enter until the
// dig is done. Dwelling during the dig is the gain; not entering is asserted
// too, so a model change that allowed co-occupancy fails here by name and not
// as a checker downstream.
func TestBuriedRetrieve_PrePositionsDuringDig(t *testing.T) {
	requireOutboundPhysics(t)
	sim := newGatedSim(t, 3, 0)
	sim.PlaceBin("S0") // the blocker, shallow — what the dig lifts
	sim.PlaceBin("S1") // the bin actually wanted, behind it

	testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot DIGGER")
	testutil.MustNoErr(t, sim.AddRobot("RETRIEVER", "AISLE"), "AddRobot RETRIEVER")
	// Far enough out that the overlap shows, near enough to reach the gate
	// before the dig clears: a one-bin dig settles in ~9 ticks, and one cell
	// at HopTicks=3 lands the retriever at the gate at ~tick 7, a 2-tick dwell.
	sim.SetRobotApproach("RETRIEVER", 1)

	testutil.MustNoErr(t, sim.Submit("DIGGER", unburyReq("dig-1", "S0", "LINE"), true), "Submit dig")
	// The retrieve goes out now, unsealed, not after the dig.
	testutil.MustNoErr(t, sim.Submit("RETRIEVER", gatedRetrieveReq("buried-1", "GATE"), false), "Submit staged retrieve")

	var (
		dwelledDuringDig bool
		appended         bool
		appendTick       int
		settleTick       int
	)
	for range 400 {
		for _, v := range sim.Tick() {
			t.Errorf("checker fired at tick %d: %s: %s", sim.TickCount(), v.Checker, v.Detail)
		}
		digActive := sim.OrderActive("dig-1")
		if digActive && slices.Contains(sim.WaitingOrders(), "buried-1") {
			dwelledDuringDig = true
		}
		// Core's release: the dig is done, its mouth row is gone, append the tail.
		if !digActive && !appended {
			if err := sim.AppendBlocks("buried-1", retrieveTail("buried-1", "S1", "LINE")); err != nil {
				t.Fatalf("AppendBlocks at tick %d: %v", sim.TickCount(), err)
			}
			sim.ReleaseWait("buried-1")
			appended, appendTick = true, sim.TickCount()
		}
		if appended && sim.AllIdle() {
			settleTick = sim.TickCount()
			break
		}
	}

	if !appended {
		t.Fatal("the dig never completed — the scenario asserted nothing")
	}
	if settleTick == 0 {
		t.Fatalf("never settled (waiting=%v)", sim.WaitingOrders())
	}
	if !dwelledDuringDig {
		t.Error("the retrieve never dwelled at the gate while the dig held the lane — " +
			"it was not pre-positioned, which is the entire increment")
	}
	if sim.HasBin("S1") {
		t.Error("the wanted bin is still in its slot — the retrieve never actually picked it up")
	}
	t.Logf("buried retrieve: dig cleared at tick %d, settled at %d (robot was already at the gate)",
		appendTick, settleTick)
}

// TestBuriedRetrieve_PrePositioningBeatsSerialDispatch is the value claim, the
// one that can honestly fail: settle ticks on one clock, serial (the retrieve
// dispatched only once the dig completes) against gated (sent unsealed up
// front). The difference should be the overlapped approach and no more, since
// in-lane work cannot parallelize. Parity would be a finding about this
// geometry, not a broken test.
func TestBuriedRetrieve_PrePositioningBeatsSerialDispatch(t *testing.T) {
	requireOutboundPhysics(t)
	// approach is in COARSE CELLS (each costs Options.HopTicks ticks), and it must
	// fit inside the one-bin dig window (~9 ticks) or there is no overlap to measure.
	// 2 cells ≈ 6 ticks of travel: enough to overlap the dig meaningfully, small
	// enough that the retriever still reaches the gate before the lane opens.
	const approach = 2
	const hopTicks = 3 // matches newGatedSim's Options.HopTicks
	approachTicks := approach * hopTicks

	serial := runBuriedRetrieve(t, approach, false)
	gated := runBuriedRetrieve(t, approach, true)

	if serial == 0 || gated == 0 {
		t.Fatalf("a run failed to settle (serial=%d gated=%d)", serial, gated)
	}
	if gated > serial {
		t.Errorf("pre-positioning made it SLOWER: gated %d ticks vs serial %d — "+
			"the staged robot is getting in its own way", gated, serial)
	}
	saved := serial - gated
	if saved == 0 {
		t.Errorf("pre-positioning bought nothing (both %d ticks) — on this geometry the "+
			"increment does not pay for itself; re-read before building it", serial)
	}
	if saved > approachTicks {
		t.Errorf("saved %d ticks against a %d-cell approach (%d ticks) — more than the "+
			"overlap can physically account for, so the model is letting the retrieve "+
			"into the lane early and is no longer testing v1", saved, approach, approachTicks)
	}
	t.Logf("BURIED RETRIEVE pre-positioning: serial %d ticks, gated %d, saved %d of a %d-tick (%d-cell) approach",
		serial, gated, saved, approachTicks, approach)
}

// runBuriedRetrieve settles one dig + one buried retrieve and returns the tick it
// settled on. gated=false dispatches the retrieve only once the dig is done;
// gated=true dispatches it unsealed up front.
func runBuriedRetrieve(t *testing.T, approach int, gated bool) int {
	t.Helper()
	sim := newGatedSim(t, 3, 0)
	sim.PlaceBin("S0")
	sim.PlaceBin("S1")
	testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot DIGGER")
	testutil.MustNoErr(t, sim.AddRobot("RETRIEVER", "AISLE"), "AddRobot RETRIEVER")
	sim.SetRobotApproach("RETRIEVER", approach)

	testutil.MustNoErr(t, sim.Submit("DIGGER", unburyReq("dig-1", "S0", "LINE"), true), "Submit dig")
	if gated {
		testutil.MustNoErr(t, sim.Submit("RETRIEVER", gatedRetrieveReq("buried-1", "GATE"), false), "Submit staged retrieve")
	}

	released := false
	for range 400 {
		for _, v := range sim.Tick() {
			t.Errorf("checker fired at tick %d (gated=%v): %s: %s", sim.TickCount(), gated, v.Checker, v.Detail)
		}
		if !sim.OrderActive("dig-1") && !released {
			if gated {
				testutil.MustNoErr(t, sim.AppendBlocks("buried-1", retrieveTail("buried-1", "S1", "LINE")), "AppendBlocks")
				sim.ReleaseWait("buried-1")
			} else {
				// Serial: the order is created only once the lane is free, so the
				// robot starts its approach from cold.
				testutil.MustNoErr(t, sim.Submit("RETRIEVER", storeReq("buried-1", "S1", "LINE"), false), "Submit serial retrieve")
			}
			released = true
		}
		if released && sim.AllIdle() {
			return sim.TickCount()
		}
	}
	return 0
}
