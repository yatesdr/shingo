package scenesim

import (
	"fmt"
	"math/rand"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
)

// The dig: a reshuffle that extracts a bin buried behind shallower blockers,
// held lane-exclusive by its dig mouth row. Production runs it as a compound of
// two-block child orders (unbury the blocker, then retrieve the target), held
// for the whole compound; the harness plays the same work as one multi-leg
// order with Dig=true (digReq). The lane physics (single-file unbury, the hold
// across the out-and-back legs, release on completion) is the same; the child
// dispatch is asserted by dispatch's docker tests.

// digReq builds a two-leg dig: lift the shallow blocker out to the line (clearing
// the path), return for the buried target, deliver it to the line. Submitted with
// dig=true so it holds the lane mode-exclusive (ModeDig).
//
// The blocker goes to LINE (the harness's only plain staging node); production
// would relocate it to a shuffle slot and leave it there permanently (no restock).
// For the lane physics that distinction is immaterial — what matters is that the
// blocker leaves its slot so the deeper target becomes reachable.
func digReq(id, blockerSlot, targetSlot, dest string) fleet.CreateOrderRequest {
	return fleet.CreateOrderRequest{
		OrderID: id,
		Blocks: []fleet.OrderBlock{
			{BlockID: id + "-u1", Location: blockerSlot, BinTask: "JackLoad", Action: protocol.ActionPickup},
			{BlockID: id + "-u2", Location: dest, BinTask: "JackUnload", Action: protocol.ActionDropoff},
			{BlockID: id + "-r1", Location: targetSlot, BinTask: "JackLoad", Action: protocol.ActionPickup},
			{BlockID: id + "-r2", Location: dest, BinTask: "JackUnload", Action: protocol.ActionDropoff},
		},
		Complete: true,
	}
}

// TestDig_LiftsBlockerThenTarget is the existence proof: a dig against a buried
// target actually extracts it. The blocker sits shallow (S0), the target behind it
// (S1). Single-file, S1 is unreachable until S0 is gone. The dig must lift S0 out,
// return for S1, and deliver S1 — settling clean with the target gone.
func TestDig_LiftsBlockerThenTarget(t *testing.T) {
	sim := newGatedSim(t, 3, 0)
	sim.PlaceBin("S0") // blocker, shallow
	sim.PlaceBin("S1") // target, buried behind the blocker
	testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot")
	testutil.MustNoErr(t, sim.Submit("DIGGER", digReq("dig-1", "S0", "S1", "LINE"), true), "Submit")

	ticks, vios, settled := sim.RunUntilIdle(600)
	if !settled {
		t.Fatalf("dig did not settle (ran %d ticks, busy=%d)", ticks, sim.BusyCount())
	}
	for _, v := range vios {
		t.Errorf("dig fired a checker: %s: %s", v.Checker, v.Detail)
	}
	if sim.HasBin("S1") {
		t.Error("the buried target is still in its slot — the dig never extracted it")
	}
	if sim.HasBin("S0") {
		t.Error("the blocker is still in its slot — the dig never cleared the path")
	}
	t.Logf("2-bin dig settled in %d ticks, both bins extracted, zero violations", ticks)
}

// TestDig_ExcludesStoreAcrossLegs: a store bound for a shallow slot does not
// slip in while the dig is out on a leg (parking its blocker, the lane empty of
// the dig robot), since the dig's hold spans the whole reshuffle and the two
// would collide when it returns (admitToLane's dig claim). Asserted twice: no
// mode-purity violation, and the store never inside while the dig is active.
// The store then completes, and places, after the dig finishes.
func TestDig_ExcludesStoreAcrossLegs(t *testing.T) {
	sim := newGatedSim(t, 3, 0)
	sim.PlaceBin("S0") // blocker
	sim.PlaceBin("S1") // dig target (buried)
	testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot DIGGER")
	testutil.MustNoErr(t, sim.AddRobot("STORE", "AISLE"), "AddRobot STORE")
	testutil.MustNoErr(t, sim.Submit("DIGGER", digReq("dig-1", "S0", "S1", "LINE"), true), "Submit dig")
	// Store wants S0 (which the dig will free). It must wait for the WHOLE dig.
	testutil.MustNoErr(t, sim.Submit("STORE", storeReq("store-1", "LINE", "S0"), false), "Submit store")

	var storeEnteredDuringDig bool
	var storeCompleted bool
	var digDoneTick int
	for tick := 0; tick < 400; tick++ {
		for _, v := range sim.Tick() {
			t.Errorf("dig+store fired a checker at tick %d: %s: %s", sim.TickCount(), v.Checker, v.Detail)
		}
		digActive := sim.OrderActive("dig-1")
		if !digActive && digDoneTick == 0 {
			digDoneTick = sim.TickCount()
		}
		sr := sim.robots["STORE"]
		if sr != nil && sr.pos.inLane() && digActive {
			storeEnteredDuringDig = true
		}
		if sim.AllIdle() {
			storeCompleted = true
			break
		}
	}
	if !storeCompleted {
		t.Fatalf("store never completed after the dig (dig done @%d)", digDoneTick)
	}
	if storeEnteredDuringDig {
		t.Error("the store entered the lane while the dig was still active — the dig " +
			"hold failed to keep it out across the out-and-back leg")
	}
	// The store must have gone in AFTER the dig finished, never during.
	storeRobot := sim.robots["STORE"]
	if storeRobot == nil || !storeRobot.idle {
		t.Error("store did not reach idle")
	}
	// Placed, not merely finished: the dig empties S0 and S1 (both unload at
	// LINE), so an empty S0 means the store ran without depositing its bin.
	// Asserted after settling: mid-loop, !OrderActive is also true before the
	// store starts.
	if !sim.HasBin("S0") {
		t.Error("the store completed but S0 is empty — it never placed the bin the dig freed room for")
	}
	t.Logf("dig+store: dig done @%d, store held out for the whole dig, then completed; settled @%d",
		digDoneTick, sim.TickCount())
}

// TestDig_ReleasesLaneOnCompletion confirms the hold is not sticky: once the dig
// finishes, a subsequent store enters the now-free lane and completes. (A hold that
// never cleared would leave the lane permanently locked — the inverse failure.)
func TestDig_ReleasesLaneOnCompletion(t *testing.T) {
	sim := newGatedSim(t, 3, 0)
	sim.PlaceBin("S0")
	sim.PlaceBin("S1")
	testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot DIGGER")
	testutil.MustNoErr(t, sim.AddRobot("STORE", "AISLE"), "AddRobot STORE")
	testutil.MustNoErr(t, sim.Submit("DIGGER", digReq("dig-1", "S0", "S1", "LINE"), true), "Submit dig")
	// Let the dig finish first.
	_, vios, settled := sim.RunUntilIdle(400)
	if !settled {
		t.Fatalf("dig did not settle")
	}
	for _, v := range vios {
		t.Errorf("dig fired a checker: %s: %s", v.Checker, v.Detail)
	}
	// Now a store into a shallow slot must enter cleanly — the dig's hold is gone.
	testutil.MustNoErr(t, sim.Submit("STORE", storeReq("store-1", "LINE", "S0"), false), "Submit store after dig")
	ticks, vios2, settled2 := sim.RunUntilIdle(400)
	if !settled2 {
		t.Fatalf("store after dig did not settle (ran %d ticks)", ticks)
	}
	for _, v := range vios2 {
		t.Errorf("store-after-dig fired a checker: %s: %s", v.Checker, v.Detail)
	}
	if !sim.HasBin("S0") {
		t.Error("the store never placed into S0 — the dig's hold may not have released")
	}
	t.Logf("dig released the lane on completion; follow-on store settled in %d ticks", ticks)
}

// TestDig_HoldIsArmAgnostic: the dig hold excludes a store under both gate
// arms, not only the priority-only arm the other dig tests use (newGatedSim):
// with the deepest-first hold active too. A hold that works on one arm only is
// not a hold.
func TestDig_HoldIsArmAgnostic(t *testing.T) {
	for _, arm := range []struct {
		name         string
		priorityOnly bool
	}{
		{"priority-only", true},
		{"deepest-first", false},
	} {
		t.Run(arm.name, func(t *testing.T) {
			sc := wideLaneScene(t, 3)
			sim := New(sc, Options{Watchdog: 200, HopTicks: 3})
			sim.SetMouthGate(true)
			sim.SetPriorityOnly(arm.priorityOnly)
			sim.PlaceBin("S0")
			sim.PlaceBin("S1")
			testutil.MustNoErr(t, sim.AddRobot("DIGGER", "AISLE"), "AddRobot DIGGER")
			testutil.MustNoErr(t, sim.AddRobot("STORE", "AISLE"), "AddRobot STORE")
			testutil.MustNoErr(t, sim.Submit("DIGGER", digReq("dig-1", "S0", "S1", "LINE"), true), "Submit dig")
			testutil.MustNoErr(t, sim.Submit("STORE", storeReq("store-1", "LINE", "S0"), false), "Submit store")
			storeEnteredDuringDig := false
			for tick := 0; tick < 400; tick++ {
				for _, v := range sim.Tick() {
					t.Errorf("%s arm fired a checker at tick %d: %s: %s", arm.name, sim.TickCount(), v.Checker, v.Detail)
				}
				if sr := sim.robots["STORE"]; sr != nil && sr.pos.inLane() && sim.OrderActive("dig-1") {
					storeEnteredDuringDig = true
				}
				if sim.AllIdle() {
					break
				}
			}
			if storeEnteredDuringDig {
				t.Errorf("%s arm: the store entered the lane while the dig was still active", arm.name)
			}
			if sim.HasBin("S1") {
				t.Errorf("%s arm: the buried target was not extracted", arm.name)
			}
			t.Logf("%s arm: dig held, store kept out, target extracted", arm.name)
		})
	}
}

// TestDig_Soak_HoldIsRobust is the seeded soak: across random lane depth,
// blocker count, and a store racing in at a random tick during the dig, every
// seed settles with zero violations, the target extracted, and the store never
// in the lane with the active dig. The store targets a slot the dig frees (a
// reason to race); the dig targets the deepest slot behind 1..depth-1
// blockers, so it always has a reachable target.
func TestDig_Soak_HoldIsRobust(t *testing.T) {
	const seeds = 200
	var failures []int
	for seed := range seeds {
		rng := rand.New(rand.NewSource(int64(seed)))
		depth := 3 + rng.Intn(3) // 3..5 slots
		sc := wideLaneScene(t, depth)
		sim := New(sc, Options{Watchdog: 200, HopTicks: 3})
		sim.SetMouthGate(true)
		sim.SetPriorityOnly(true)

		// Target is the deepest slot; 1..depth-1 blockers fill the slots in front.
		targetIdx := depth - 1
		nBlockers := 1 + rng.Intn(targetIdx) // at least 1, up to all in front
		blockerIdxs := rng.Perm(targetIdx)[:nBlockers]
		for _, i := range blockerIdxs {
			sim.PlaceBin(slotName(i))
		}
		sim.PlaceBin(slotName(targetIdx))

		if err := sim.AddRobot("DIGGER", "AISLE"); err != nil {
			t.Fatalf("seed %d AddRobot DIGGER: %v", seed, err)
		}
		// Dig: unbury each blocker (shallowest first) then retrieve the target.
		sortedBlockers := append([]int(nil), blockerIdxs...)
		// shallowest-first unbury (production's front-to-back order)
		for i := 0; i < len(sortedBlockers); i++ {
			for j := i + 1; j < len(sortedBlockers); j++ {
				if sortedBlockers[j] < sortedBlockers[i] {
					sortedBlockers[i], sortedBlockers[j] = sortedBlockers[j], sortedBlockers[i]
				}
			}
		}
		var blocks []fleet.OrderBlock
		bid := 0
		for _, bi := range sortedBlockers {
			blocks = append(blocks,
				fleet.OrderBlock{BlockID: digBlockID(&bid), Location: slotName(bi), BinTask: "JackLoad", Action: protocol.ActionPickup},
				fleet.OrderBlock{BlockID: digBlockID(&bid), Location: "LINE", BinTask: "JackUnload", Action: protocol.ActionDropoff})
		}
		blocks = append(blocks,
			fleet.OrderBlock{BlockID: digBlockID(&bid), Location: slotName(targetIdx), BinTask: "JackLoad", Action: protocol.ActionPickup},
			fleet.OrderBlock{BlockID: digBlockID(&bid), Location: "LINE", BinTask: "JackUnload", Action: protocol.ActionDropoff})
		if err := sim.Submit("DIGGER", fleet.CreateOrderRequest{OrderID: digOrderID(seed), Blocks: blocks, Complete: true}, true); err != nil {
			t.Fatalf("seed %d Submit dig: %v", seed, err)
		}

		// The store races for the shallowest blocker slot, the first the dig
		// frees: a deeper still-buried one would be walled and rightly trip
		// reachability. Submitted at a random tick during the dig.
		storeSlotIdx := sortedBlockers[0]
		storeSubmitted := false
		storeEnterDuringDig := false
		var vios []Violation
		for tick := 0; tick < 800; tick++ {
			if !storeSubmitted && tick == 1+rng.Intn(6) {
				if err := sim.AddRobot("STORE", "AISLE"); err == nil {
					_ = sim.Submit("STORE", storeReq("store-"+digOrderID(seed), "LINE", slotName(storeSlotIdx)), false)
				}
				storeSubmitted = true
			}
			vios = append(vios, sim.Tick()...)
			digActive := sim.OrderActive(digOrderID(seed))
			if sr := sim.robots["STORE"]; sr != nil && sr.pos.inLane() && digActive {
				storeEnterDuringDig = true
			}
			if sim.AllIdle() {
				break
			}
		}
		settled := sim.AllIdle()
		targetGone := !sim.HasBin(slotName(targetIdx))
		if !settled || len(vios) > 0 || !targetGone || storeEnterDuringDig {
			failures = append(failures, seed)
			if len(failures) <= 3 {
				t.Logf("seed %d FAILED: settled=%v vios=%d targetGone=%v storeEnterDuringDig=%v (depth=%d blockers=%v)",
					seed, settled, len(vios), targetGone, storeEnterDuringDig, depth, sortedBlockers)
			}
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d/%d dig seeds failed; first: %v", len(failures), seeds, firstN(failures, 10))
	}
	t.Logf("dig soak clean: %d seeds, depth 3..5, 1..%d blockers, concurrent store — hold held, target always extracted",
		seeds, 4)
}

func slotName(depthIdx int) string { return fmt.Sprintf("S%d", depthIdx) }
func digOrderID(seed int) string   { return fmt.Sprintf("dig-soak-%d", seed) }
func digBlockID(bid *int) string {
	*bid++
	return fmt.Sprintf("dig-b%d", *bid)
}
