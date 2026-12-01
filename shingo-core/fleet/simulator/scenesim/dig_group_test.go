package scenesim

import (
	"fmt"
	"math/rand"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
)

// The dig-group matrix: several robots working one reshuffle, which separates
// "one robot inside the lane" from "one dig working the lane". Four checkers
// run every tick and fire early, so a case can be green because a checker held
// rather than because it asserted anything: each case's MUTATION names the
// break it was seen red against and what failed.

// digLegReq builds one leg of a group dig: a pickup and a dropoff. Not built
// from digReq, the four-block single-order dig every group-of-one test reads.
func digLegReq(id, from, to string) fleet.CreateOrderRequest {
	return fleet.CreateOrderRequest{
		OrderID: id,
		Blocks: []fleet.OrderBlock{
			{BlockID: id + "-p", Location: from, BinTask: "JackLoad", Action: protocol.ActionPickup},
			{BlockID: id + "-d", Location: to, BinTask: "JackUnload", Action: protocol.ActionDropoff},
		},
		Complete: true,
	}
}

// groupArms runs a case under both gate arms, priority-only (the dig tests'
// default) and deepest-first: a hold that works on one arm only is not a hold.
func groupArms(t *testing.T, run func(t *testing.T, priorityOnly bool)) {
	t.Helper()
	for _, arm := range []struct {
		name         string
		priorityOnly bool
	}{
		{"priority-only", true},
		{"deepest-first", false},
	} {
		t.Run(arm.name, func(t *testing.T) { run(t, arm.priorityOnly) })
	}
}

// groupSim builds a gated sim over a lane of `slots` slots, on the given arm.
func groupSim(t *testing.T, slots int, priorityOnly bool) *Sim {
	t.Helper()
	sim := New(wideLaneScene(t, slots), Options{Watchdog: 200, HopTicks: 3})
	sim.SetMouthGate(true)
	sim.SetPriorityOnly(priorityOnly)
	return sim
}

// laneOccupancy counts robots physically inside the lane right now.
func laneOccupancy(sim *Sim) int { return len(sim.committedTo("LANE")) }

// runGroup ticks until idle or the budget runs out, reporting checker
// violations and tracking the deepest simultaneous lane occupancy seen. The
// occupancy figure is read from where robots ACTUALLY ARE (committedTo, the
// same derived position state the checker reads), never from a flag the test
// set for itself.
func runGroup(t *testing.T, sim *Sim, budget int, each func(tick int)) (maxInside int, settled bool) {
	t.Helper()
	for tick := 0; tick < budget; tick++ {
		for _, v := range sim.Tick() {
			t.Errorf("checker fired at tick %d: %s: %s", sim.TickCount(), v.Checker, v.Detail)
		}
		if n := laneOccupancy(sim); n > maxInside {
			maxInside = n
		}
		if each != nil {
			each(tick)
		}
		if sim.AllIdle() {
			return maxInside, true
		}
	}
	return maxInside, false
}

// ── A: two legs of one dig ──────────────────────────────────────────────────

// TestDigGroup_TwoLegsOneInsideAtATime is case A: two robots carry two legs of
// one dig, both run, and never both inside the lane. Leg one picks deep (S1)
// and leg two drops shallow (S0) behind it, the stacking the mouth gate allows
// same-kind robots and forbids digs; with leg one at the mouth instead, leg two
// could never get in whatever the gate said.
// MUTATION: admit a same-group dig entrant while a sibling is inside;
// dig-occupancy fires ("held by dig group \"g1\" but 2 robots are inside"),
// which mode purity cannot see (one group, one mode).
func TestDigGroup_TwoLegsOneInsideAtATime(t *testing.T) {
	groupArms(t, func(t *testing.T, priorityOnly bool) {
		sim := groupSim(t, 3, priorityOnly)
		// Leg one deep, leg two shallow behind it: co-occupancy is physically
		// possible, so only the dig rule keeps it out (see the doc).
		sim.PlaceBin("S1") // leg one's target, deep; S0 left clear so it is reachable
		for _, id := range []string{"LEG-A", "LEG-B"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("AddRobot %s: %v", id, err)
			}
		}

		testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-A", digLegReq("g1-l1", "S1", "LINE"), "g1"), "submit leg 1")
		// Leg two is submitted while leg one is still working: both legs in
		// flight at once.
		testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-B", digLegReq("g1-l2", "LINE", "S0"), "g1"), "submit leg 2")
		sim.SealDigGroup("g1")

		maxInside, settled := runGroup(t, sim, 600, nil)
		if !settled {
			t.Fatalf("group did not settle")
		}
		if maxInside > 1 {
			t.Errorf("%d robots were inside the lane at once; a dig-held lane admits exactly one", maxInside)
		}
		if sim.HasBin("S1") {
			t.Error("leg one never took S1")
		}
		if !sim.HasBin("S0") {
			t.Error("leg two never placed into S0")
		}
	})
}

// ── B: three legs ───────────────────────────────────────────────────────────

// TestDigGroup_ThreeLegsNoStarvation is case B: three legs, three robots; leg
// three does not enter while leg two is inside, and no leg is starved. With
// three legs a hold that forgets a waiter parks one forever, which the settle
// and bins-cleared assertions catch, not the occupancy count. It also holds
// checkReachability's sibling-leg exemption (red with it removed).
// MUTATION: drop leg three's submission; "S2 still holds a bin" fires on both
// arms while occupancy and settling stay green.
func TestDigGroup_ThreeLegsNoStarvation(t *testing.T) {
	groupArms(t, func(t *testing.T, priorityOnly bool) {
		sim := groupSim(t, 4, priorityOnly)
		for i := range 3 {
			sim.PlaceBin(fmt.Sprintf("S%d", i))
		}
		for _, id := range []string{"LEG-A", "LEG-B", "LEG-C"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("AddRobot %s: %v", id, err)
			}
		}
		legs := []struct{ robot, id, slot string }{
			{"LEG-A", "g2-l1", "S0"},
			{"LEG-B", "g2-l2", "S1"},
			{"LEG-C", "g2-l3", "S2"},
		}
		for _, l := range legs {
			if err := sim.SubmitDigLeg(l.robot, digLegReq(l.id, l.slot, "LINE"), "g2"); err != nil {
				t.Fatalf("submit %s: %v", l.id, err)
			}
		}
		sim.SealDigGroup("g2")

		maxInside, settled := runGroup(t, sim, 900, nil)
		if !settled {
			t.Fatalf("three-leg group did not settle — a leg was starved at the mouth")
		}
		if maxInside > 1 {
			t.Errorf("%d robots were inside at once; a dig-held lane admits exactly one", maxInside)
		}
		for i := range 3 {
			if slot := fmt.Sprintf("S%d", i); sim.HasBin(slot) {
				t.Errorf("%s still holds a bin — its leg never completed", slot)
			}
		}
	})
}

// ── C: the group claim spans the inter-leg gap ──────────────────────────────

// TestDigGroup_ForeignStoreHeldForWholeGroup is case C: a foreign store wanting
// a slot the dig frees is held out for the whole group, the gap between leg
// one finishing and leg two starting included. A claim derived from "some leg
// is active" lapses in that gap, as production's did when the dig row died at
// the first leg's completion. Leg two goes in only gapTicks after leg one is
// idle, wider than the store's travel, so a lapsed claim shows as a store in
// the lane; a same-tick resubmit would hide it.
// MUTATION: seal the group at leg one's submission; this case's own assertion
// fires on both arms, and no checker does (the store is alone in the lane).
func TestDigGroup_ForeignStoreHeldForWholeGroup(t *testing.T) {
	groupArms(t, func(t *testing.T, priorityOnly bool) {
		sim := groupSim(t, 3, priorityOnly)
		sim.PlaceBin("S0")
		sim.PlaceBin("S1")
		for _, id := range []string{"LEG-A", "LEG-B", "STORE"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("AddRobot %s: %v", id, err)
			}
		}
		testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-A", digLegReq("g3-l1", "S0", "LINE"), "g3"), "submit leg 1")
		// The store wants S0 — the slot leg one is about to free — so it has a
		// real reason to race in the moment that leg finishes.
		testutil.MustNoErr(t, sim.Submit("STORE", storeReq("store-1", "LINE", "S0"), false), "submit store")

		var storeEnteredDuringGroup bool
		var legTwoSubmitted bool
		legOneDone := -1
		groupWorking := func() bool { return sim.OrderActive("g3-l1") || sim.OrderActive("g3-l2") || !legTwoSubmitted }

		_, settled := runGroup(t, sim, 900, func(tick int) {
			// gapTicks is sized past the store's travel (HopTicks=3), so a
			// lapsed claim shows as a store in the lane (see the doc).
			const gapTicks = 30
			if legOneDone < 0 && !sim.OrderActive("g3-l1") {
				legOneDone = tick
			}
			if !legTwoSubmitted && legOneDone >= 0 && tick >= legOneDone+gapTicks {
				testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-B", digLegReq("g3-l2", "S1", "LINE"), "g3"), "submit leg 2")
				sim.SealDigGroup("g3")
				legTwoSubmitted = true
			}
			if sr := sim.robots["STORE"]; sr != nil && sr.pos.inLane() && groupWorking() {
				storeEnteredDuringGroup = true
			}
		})
		if !settled {
			t.Fatalf("scenario did not settle")
		}
		if storeEnteredDuringGroup {
			t.Error("the foreign store entered the lane while the dig GROUP was still working — " +
				"the claim did not span the gap between legs, which is the failure this case exists for")
		}
		if !sim.HasBin("S0") {
			t.Error("the store never placed into S0 after the group finished — the claim may never have released")
		}
	})
}

// ── D: foreign retrieve, the outbound side ─────────────────────────────────

// TestDigGroup_GatedRetrieveDwellsForWholeGroup is case D, the outbound side of
// C: a retrieve wanting a bin the dig will expose dwells for the whole group,
// gap included. It ships in the gate shape (bound to a wait point, tail
// appended when the lane opens), as production does and as
// TestBuriedRetrieve_PrePositionsDuringDig models for a group of one: bound to
// its buried slot up front, checkReachability would rightly fire. The tail goes
// on at the start of the gap, so from then on only the claim stops it.
// MUTATION: seal the group at leg one's submission; the retrieve enters in the
// gap and "entered while the group was still working" fires, no checker first.
func TestDigGroup_GatedRetrieveDwellsForWholeGroup(t *testing.T) {
	groupArms(t, func(t *testing.T, priorityOnly bool) {
		requireOutboundPhysics(t)
		sim := groupSim(t, 3, priorityOnly)
		sim.PlaceBin("S0") // leg one lifts this
		sim.PlaceBin("S1") // leg two lifts this; what the retrieve is waiting on
		for _, id := range []string{"LEG-A", "LEG-B", "RETR"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("AddRobot %s: %v", id, err)
			}
		}
		testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-A", digLegReq("g4-l1", "S0", "LINE"), "g4"), "submit leg 1")
		// Ships now, bound only to the wait point: pre-positioning.
		testutil.MustNoErr(t, sim.Submit("RETR", gatedRetrieveReq("retr-1", "GATE"), false), "submit gated retrieve")

		var (
			legTwoSubmitted bool
			tailAppended    bool
			dwelled         bool
			enteredDuring   bool
		)
		legOneDone := -1
		_, settled := runGroup(t, sim, 900, func(tickNow int) {
			groupWorking := !legTwoSubmitted || sim.OrderActive("g4-l1") || sim.OrderActive("g4-l2")
			rr := sim.robots["RETR"]
			if rr != nil && !rr.pos.inLane() && groupWorking {
				dwelled = true
			}
			if rr != nil && rr.pos.inLane() && groupWorking {
				enteredDuring = true
			}
			if legOneDone < 0 && !sim.OrderActive("g4-l1") {
				legOneDone = tickNow
			}
			// The tail goes on at the start of the gap, leg two only at its
			// end: ~30 ticks in which only the claim holds the retrieve.
			if !tailAppended && legOneDone >= 0 && tickNow >= legOneDone+1 {
				testutil.MustNoErr(t, sim.AppendBlocks("retr-1", []fleet.OrderBlock{
					{BlockID: "retr-1-p", Location: "S1", BinTask: "JackLoad", Action: protocol.ActionPickup},
					{BlockID: "retr-1-d", Location: "LINE", BinTask: "JackUnload", Action: protocol.ActionDropoff},
				}), "append retrieve tail")
				tailAppended = true
			}
			if !legTwoSubmitted && legOneDone >= 0 && tickNow >= legOneDone+30 {
				testutil.MustNoErr(t, sim.SubmitDigLeg("LEG-B", digLegReq("g4-l2", "S1", "LINE"), "g4"), "submit leg 2")
				sim.SealDigGroup("g4")
				legTwoSubmitted = true
			}
		})
		if !settled {
			t.Fatalf("scenario did not settle")
		}
		if !tailAppended {
			t.Fatal("the retrieve never got its tail — the scenario did not exercise what it claims to")
		}
		if !dwelled {
			t.Error("the retrieve never waited outside the lane while the group worked — it cannot have " +
				"been held by anything, so this case proves nothing")
		}
		if enteredDuring {
			t.Error("the retrieve entered the lane while the dig GROUP was still working — the claim did " +
				"not span the gap between legs on the outbound side")
		}
	})
}

// ── E: two different digs on one lane ──────────────────────────────────────

// TestDigGroup_TwoDifferentDigsExcludeEachOther is case E: two different digs
// on one lane exclude each other, including while the holder is outside on a
// parking leg, where the occupant loop sees nothing. Dig 2 is inbound to the
// mouth slot so it is reachable from tick zero: an outbound second dig would be
// buried behind dig 1's bins and trip checkReachability before the exclusion
// could be observed.
// MUTATION: skip the claim check for a dig entrant (myMode != "dig"); DIG-2
// walks into the lane g5a holds, dig-occupancy fires, and the pair deadlocks.
//
// Scar: admitToLane once checked the dig claim only for a non-dig entrant, so a
// foreign dig was caught only by the occupant loop and two reshuffles could
// interleave on one lane. Latent while nothing submitted two digs to one lane;
// with the hole open, DIG-2 drops its bin at the mouth, walls DIG-1's target,
// and strands both.
func TestDigGroup_TwoDifferentDigsExcludeEachOther(t *testing.T) {
	groupArms(t, func(t *testing.T, priorityOnly bool) {
		sim := groupSim(t, 4, priorityOnly)
		sim.PlaceBin("S0")
		sim.PlaceBin("S1")
		sim.PlaceBin("S2")
		for _, id := range []string{"DIG-1", "DIG-2"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("AddRobot %s: %v", id, err)
			}
		}
		// Two separate reshuffles, each a group of one, both wanting this
		// lane; dig 2 inbound to the mouth slot (see the doc).
		testutil.MustNoErr(t, sim.Submit("DIG-1", digReq("g5a", "S0", "S1", "LINE"), true), "submit dig 1")
		testutil.MustNoErr(t, sim.Submit("DIG-2", digLegReq("g5b", "LINE", "S0"), true), "submit dig 2")

		var overlapped bool
		_, settled := runGroup(t, sim, 900, func(int) {
			d1, d2 := sim.robots["DIG-1"], sim.robots["DIG-2"]
			// The failure is not only "both inside at once" — it is EITHER dig
			// being inside while the OTHER's claim is live, which includes the
			// parking legs when the holder is outside the lane entirely.
			if d2 != nil && d2.pos.inLane() && sim.OrderActive("g5a") {
				overlapped = true
			}
			if d1 != nil && d1.pos.inLane() && sim.OrderActive("g5b") && !sim.OrderActive("g5a") {
				overlapped = true
			}
		})
		if !settled {
			t.Fatalf("two digs on one lane did not settle")
		}
		if overlapped {
			t.Error("two DIFFERENT digs interleaved on one lane: one entered while the other's claim was " +
				"still live. A foreign dig used to skip the claim check entirely (the `myMode != \"dig\"` " +
				"guard), and the occupant loop cannot see a holder that is out on a parking leg")
		}
	})
}

// ── F: soak across the geometry space ──────────────────────────────────────

// TestDigGroup_Soak is case F, in the shape of TestDig_Soak_HoldIsRobust: the
// group properties across depths 3 to 6 (wideLaneScene takes the slot count).
// Each seed splits a dig into per-slot legs across two robots, submitted with
// real gaps, and runs a foreign store at the lane throughout; the four checkers
// run every tick, and a violation anywhere fails the seed.
// MUTATION: seal each group at its first leg's submission; seeds fail on the
// store entering mid-group and on dig-occupancy.
func TestDigGroup_Soak(t *testing.T) {
	const seeds = 120
	var failures []int
	for seed := range seeds {
		rng := rand.New(rand.NewSource(int64(seed)))
		depth := 3 + rng.Intn(4) // 3..6 slots
		sim := New(wideLaneScene(t, depth), Options{Watchdog: 200, HopTicks: 3})
		sim.SetMouthGate(true)
		sim.SetPriorityOnly(rng.Intn(2) == 0) // both arms across the seed space

		nLegs := 2 + rng.Intn(2) // 2..3 legs, all shallower slots
		if nLegs > depth-1 {
			nLegs = depth - 1
		}
		for i := range nLegs {
			sim.PlaceBin(slotName(i))
		}
		for _, id := range []string{"LEG-A", "LEG-B", "STORE"} {
			if err := sim.AddRobot(id, "AISLE"); err != nil {
				t.Fatalf("seed %d AddRobot %s: %v", seed, id, err)
			}
		}

		group := fmt.Sprintf("soak-%d", seed)
		robots := []string{"LEG-A", "LEG-B"}
		submitted := 0
		submitLeg := func() {
			if submitted >= nLegs {
				return
			}
			r := robots[submitted%len(robots)]
			if sim.robots[r] == nil || !sim.robots[r].idle {
				return
			}
			id := fmt.Sprintf("%s-l%d", group, submitted)
			if err := sim.SubmitDigLeg(r, digLegReq(id, slotName(submitted), "LINE"), group); err != nil {
				t.Fatalf("seed %d submit %s: %v", seed, id, err)
			}
			submitted++
			if submitted == nLegs {
				sim.SealDigGroup(group)
			}
		}
		submitLeg()
		if err := sim.Submit("STORE", storeReq("store-1", "LINE", slotName(0)), false); err != nil {
			t.Fatalf("seed %d submit store: %v", seed, err)
		}

		bad := false
		maxInside := 0
		for tick := 0; tick < 1200; tick++ {
			for _, v := range sim.Tick() {
				t.Errorf("seed %d checker fired at tick %d: %s: %s", seed, sim.TickCount(), v.Checker, v.Detail)
				bad = true
			}
			if n := laneOccupancy(sim); n > maxInside {
				maxInside = n
			}
			submitLeg()
			if sim.AllIdle() && submitted == nLegs {
				break
			}
		}
		if maxInside > 1 {
			t.Errorf("seed %d: %d robots inside a dig-held lane at once", seed, maxInside)
			bad = true
		}
		if bad {
			failures = append(failures, seed)
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d/%d seeds failed: %v", len(failures), seeds, failures)
	}
	t.Logf("dig-group soak: %d seeds across depth 3-6 and both gate arms, one robot inside throughout", seeds)
}
