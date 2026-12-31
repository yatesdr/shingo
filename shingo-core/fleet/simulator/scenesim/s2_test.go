package scenesim

import (
	"fmt"
	"math/rand"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
)

// S2: the mouth gate under test. The two S1 wounds reproduce with the gate off
// (s1_test.go); here, with it on, each is clean. Plus a mixed-mode exclusion
// and a seeded soak.

// wideLaneScene builds a single group + one lane of slotCount depth-ordered slots
// (S0..S{n-1}), a lineside source, and an aisle — for the soak's random streams.
func wideLaneScene(t *testing.T, slotCount int) *Scene {
	t.Helper()
	nodes, _, _ := wideLane(slotCount)
	sc, err := LoadScene(nodes)
	testutil.MustNoErr(t, err, "LoadScene")
	return sc
}

// wideLane is wideLaneScene's nodes and the map they stand on (scene points and
// edges, area AREA-SIM), which the group map reads
// (TestScene_TheMapReadsTheLaneTheSimPlays). The way in, LM-MOUTH, is at the
// origin; slot Si's action point AP-Si is i+1 m behind it in one line, each
// reached by its own leg from LM-MOUTH, so the leg to a deeper slot passes every
// shallower one. A two-way ring, LM-MOUTH, AISLE, GATE, LM-RING, with LINE's
// action point off AISLE, gives the way in two ways out.
func wideLane(slotCount int) ([]domain.Node, []*domain.ScenePoint, []*domain.SceneEdge) {
	nodes := []domain.Node{
		{ID: 1, Name: "GRP", NodeTypeCode: "NGRP"},
		{ID: 2, Name: "LANE", NodeTypeCode: "LANE", ParentID: new(int64(1))},
		{ID: 100, Name: "LINE", NodeTypeCode: "STOR"},
		{ID: 101, Name: "AISLE"},
		// GATE is the lane's wait point, where a robot bound for a marked
		// lane dwells while Core decides whether it may enter: a plain
		// position, never a lane child, as production's is a property of the
		// lane's group (dispatch.PropGroupWaitPoints). Inert for every
		// non-gate scenario.
		{ID: 102, Name: "GATE"},
	}
	type pt struct {
		name, class, ap string
		x, y            float64
	}
	pts := []pt{
		{"LM-MOUTH", "LocationMark", "", 0, 0},
		{"AISLE", "LocationMark", "", 3, 0},
		{"GATE", "LocationMark", "", 3, 3},
		{"LM-RING", "LocationMark", "", 0, 3},
		{"AP-LINE", "ActionPoint", "", 6, 0},
		{"LINE", "GeneralLocation", "AP-LINE", 6, -0.6},
	}
	legs := [][2]string{{"LM-MOUTH", "AISLE"}, {"AISLE", "GATE"}, {"GATE", "LM-RING"}, {"LM-RING", "LM-MOUTH"}, {"AISLE", "AP-LINE"}}
	for i := range slotCount {
		nodes = append(nodes, domain.Node{
			ID: int64(10 + i), Name: fmt.Sprintf("S%d", i), ParentID: new(int64(2)), Depth: new(i),
		})
		ap, y := fmt.Sprintf("AP-S%d", i), -float64(i+1)
		pts = append(pts, pt{ap, "ActionPoint", "", 0, y}, pt{fmt.Sprintf("S%d", i), "GeneralLocation", ap, 0.6, y})
		legs = append(legs, [2]string{"LM-MOUTH", ap})
	}
	at := map[string][2]float64{}
	points := make([]*domain.ScenePoint, 0, len(pts))
	for _, p := range pts {
		at[p.name] = [2]float64{p.x, p.y}
		points = append(points, &domain.ScenePoint{AreaName: "AREA-SIM", InstanceName: p.name,
			ClassName: p.class, PointName: p.ap, PosX: p.x, PosY: p.y, PropertiesJSON: "{}"})
	}
	edges := make([]*domain.SceneEdge, 0, 2*len(legs))
	for _, l := range legs {
		for _, way := range [][2]string{{l[0], l[1]}, {l[1], l[0]}} {
			a, b := at[way[0]], at[way[1]]
			edges = append(edges, &domain.SceneEdge{AreaName: "AREA-SIM", InstanceName: way[0] + "-" + way[1],
				ClassName: "StraightPath", FromName: way[0], ToName: way[1], FromX: a[0], FromY: a[1], ToX: b[0], ToY: b[1]})
		}
	}
	return nodes, points, edges
}

// TestS2_HeadOnGreenWithMouthGate: the Hopkinsville head-on (a swap parked in
// the lane, a store driving in) no longer deadlocks. Both are inbound, so the
// gate admits the store behind the parked swap, shallower (no passing), and
// exits wait until occupants have parked; no mutual-block cycle forms, and
// once the swap is released both complete. The swap works the deep slot and
// the store the shallow one, so the swap's bin does not wall the store: a
// leader walling its follower is the stale-binding wound, not this deadlock.
func TestS2_HeadOnGreenWithMouthGate(t *testing.T) {
	sc := plantScene(t)
	sim := New(sc, Options{Watchdog: 40})
	sim.SetMouthGate(true)
	_ = sim.AddRobot("SWAP", "AISLE")
	_ = sim.AddRobot("STORE", "AISLE")

	_ = sim.Submit("SWAP", carryStoreWait("swap-1", "LINE-IN", "A1-S2"), false) // deep
	vio := ticksCollect(sim, 80)
	_ = sim.Submit("STORE", storeReq("store-1", "LINE-IN", "A1-S1"), false) // shallow
	vio = append(vio, ticksCollect(sim, 80)...)

	if hasChecker(vio, "no-deadlock") {
		t.Fatalf("mouth gate must prevent the head-on deadlock; got: %+v", vio)
	}

	sim.ReleaseWait("swap-1")
	_, more, settled := sim.RunUntilIdle(500)
	vio = append(vio, more...)
	if !settled {
		t.Fatal("world did not settle after the swap released")
	}
	for _, v := range vio {
		t.Errorf("checker fired under the mouth gate (expected clean): %s: %s", v.Checker, v.Detail)
	}
}

// TestS2_AirBubbleGreenWithDeepestFirst: two stores bind slots at sourcing;
// with the gate the deep bind enters first (deepest-first admission), so the
// shallow store does not wall it off: no entry-order air bubble.
func TestS2_AirBubbleGreenWithDeepestFirst(t *testing.T) {
	sc := plantScene(t)
	sim := New(sc, Options{Watchdog: 400})
	sim.SetMouthGate(true)
	_ = sim.AddRobot("SHALLOW", "AISLE")
	_ = sim.AddRobot("DEEP", "AISLE")

	// Submit shallow FIRST (the wound's bad order) — the gate must still enter the
	// deep bind first.
	_ = sim.Submit("SHALLOW", storeReq("shallow-1", "LINE-IN", "A1-S1"), false)
	_ = sim.Submit("DEEP", storeReq("deep-1", "LINE-IN", "A1-S2"), false)

	_, vio, settled := sim.RunUntilIdle(500)
	if !settled {
		t.Fatal("stores did not settle under the mouth gate")
	}
	for _, v := range vio {
		t.Errorf("checker fired under the mouth gate (expected clean): %s: %s", v.Checker, v.Detail)
	}
}

// TestS2_MixedModeExcluded: a dig holds a lane; a store trying to enter is kept
// out (different mode), so mode purity is never violated. After the dig releases,
// the store completes.
func TestS2_MixedModeExcluded(t *testing.T) {
	sc := plantScene(t)
	sim := New(sc, Options{Watchdog: 40})
	sim.SetMouthGate(true)
	_ = sim.AddRobot("DIG", "AISLE")
	_ = sim.AddRobot("STORE", "AISLE")

	_ = sim.Submit("DIG", carryStoreWait("dig-1", "LINE-IN", "A1-S2"), true) // dig=true, deep
	vio := ticksCollect(sim, 80)
	_ = sim.Submit("STORE", storeReq("store-1", "LINE-IN", "A1-S1"), false) // shallow
	vio = append(vio, ticksCollect(sim, 80)...)

	if hasChecker(vio, "mode-purity") {
		t.Fatalf("gate must keep the store out of the dig's lane; mode purity violated: %+v", vio)
	}
	if hasChecker(vio, "no-deadlock") {
		t.Fatalf("no deadlock expected under the gate: %+v", vio)
	}

	sim.ReleaseWait("dig-1")
	_, more, settled := sim.RunUntilIdle(500)
	vio = append(vio, more...)
	if !settled {
		t.Fatal("world did not settle after the dig released")
	}
	for _, v := range vio {
		t.Errorf("checker fired under the mouth gate (expected clean): %s: %s", v.Checker, v.Detail)
	}
}

// TestS2_Soak_DeepestFirstNoBubble is the seeded soak: for each seed a random
// number of stores bind a random distinct set of slots and are submitted in a
// random order by fresh robots. Under the mouth gate every seed settles with
// zero invariant violations; a failing seed is reported for replay.
func TestS2_Soak_DeepestFirstNoBubble(t *testing.T) {
	const seeds = 200
	const slots = 4
	var failures []int
	for seed := range seeds {
		rng := rand.New(rand.NewSource(int64(seed)))
		sc := wideLaneScene(t, slots)
		sim := New(sc, Options{Watchdog: 120})
		sim.SetMouthGate(true)

		n := 1 + rng.Intn(slots)          // 1..slots concurrent stores
		targets := rng.Perm(slots)[:n]    // distinct slots
		for i, slotIdx := range targets { // submitted in this (random) order
			rid := fmt.Sprintf("R%d", i)
			if err := sim.AddRobot(rid, "AISLE"); err != nil {
				t.Fatalf("seed %d AddRobot: %v", seed, err)
			}
			req := storeReq(fmt.Sprintf("o%d-%d", seed, i), "LINE", fmt.Sprintf("S%d", slotIdx))
			if err := sim.Submit(rid, req, false); err != nil {
				t.Fatalf("seed %d Submit: %v", seed, err)
			}
		}

		_, vios, settled := sim.RunUntilIdle(4000)
		if !settled || len(vios) > 0 {
			failures = append(failures, seed)
			if len(failures) <= 3 {
				t.Logf("seed %d FAILED: settled=%v n=%d targets=%v violations=%+v",
					seed, settled, n, targets, vios)
			}
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d/%d seeds violated an invariant under the mouth gate; first: %v",
			len(failures), seeds, firstN(failures, 10))
	}
	t.Logf("soak clean: %d seeds, lane of %d slots, random store counts + orders — no violations",
		seeds, slots)
}

func firstN(xs []int, n int) []int {
	if len(xs) < n {
		return xs
	}
	return xs[:n]
}
