package scenesim

import (
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/scenerow"
)

// idPtr and depthPtr keep the fixture readable.
func idPtr(v int64) *int64 { return &v }
func depthPtr(v int) *int  { return &v }

// plantScene is a small but faithful slice of real plant geometry: a group with a
// depth-3 single-file lane, a lineside source, and an aisle the robot starts on.
// Built from the same domain.Node model nodes.LaneForNode walks.
func plantScene(t *testing.T) *Scene {
	t.Helper()
	nodes := []domain.Node{
		{ID: 1, Name: "GRP-A", NodeTypeCode: "NGRP"},
		{ID: 2, Name: "LANE-A1", NodeTypeCode: "LANE", ParentID: idPtr(1)},
		{ID: 3, Name: "A1-S0", ParentID: idPtr(2), Depth: depthPtr(0)},
		{ID: 4, Name: "A1-S1", ParentID: idPtr(2), Depth: depthPtr(1)},
		{ID: 5, Name: "A1-S2", ParentID: idPtr(2), Depth: depthPtr(2)},
		{ID: 6, Name: "LINE-IN", NodeTypeCode: "STOR"},
		{ID: 7, Name: "AISLE"},
	}
	sc, err := LoadScene(nodes)
	testutil.MustNoErr(t, err, "LoadScene")
	return sc
}

func TestLoadScene_LaneGeometry(t *testing.T) {
	sc := plantScene(t)

	lane := sc.Lane("LANE-A1")
	if lane == nil {
		t.Fatal("LANE-A1 not loaded as a lane")
	}
	want := []string{"A1-S0", "A1-S1", "A1-S2"} // shallow → deep
	if len(lane.Slots) != 3 || lane.Slots[0] != want[0] || lane.Slots[2] != want[2] {
		t.Fatalf("lane slots = %v, want %v (mouth first)", lane.Slots, want)
	}
	if got := sc.LaneForNode("A1-S2"); got != "LANE-A1" {
		t.Errorf("LaneForNode(A1-S2) = %q, want LANE-A1", got)
	}
	if got := sc.LaneForNode("LINE-IN"); got != "" {
		t.Errorf("LaneForNode(LINE-IN) = %q, want empty (not a lane node)", got)
	}
	if d, ok := sc.SlotDepth("A1-S1"); !ok || d != 1 {
		t.Errorf("SlotDepth(A1-S1) = %d,%v, want 1,true", d, ok)
	}
}

// TestScene_TheMapReadsTheLaneTheSimPlays: the group map's derivation (scenerow:
// is the group a row, its way in, the slot order, the lane's path), read off the
// scene edges wideLaneScene's lane stands on, agrees with the lane the sim plays:
// one row entered from LM-MOUTH, front to back in LoadScene's slot order, its
// path every slot's action point; GATE is a waiting spot the map accepts, the
// way in and a point on the path are refused.
func TestScene_TheMapReadsTheLaneTheSimPlays(t *testing.T) {
	nodes, points, edges := wideLane(4)
	sc, err := LoadScene(nodes)
	testutil.MustNoErr(t, err, "LoadScene")
	played := sc.Lane("LANE").Slots

	all := make([]*domain.Node, len(nodes))
	for i := range nodes {
		all[i] = &nodes[i]
	}
	m := scenerow.New(points, edges)
	gm := m.ReadGroup(scenerow.Groups(all, map[int64][]string{1: {"GATE"}})[1])
	if len(gm.Lanes) != 1 {
		t.Fatalf("the map reads %d lanes in GRP, want 1: %+v", len(gm.Lanes), gm)
	}
	wantPath := []string{"AP-S0", "AP-S1", "AP-S2", "AP-S3"}
	if l := gm.Lanes[0]; l.WayIn != "LM-MOUTH" || !slices.Equal(l.Path, wantPath) || l.Differs ||
		gm.Mark != "" || gm.Line != "Entered from LM-MOUTH." {
		t.Errorf("the map reads LANE as %+v, mark %q, %q; want entered from LM-MOUTH along %v, agreeing, no mark",
			l, gm.Mark, gm.Line, wantPath)
	}
	shuffled := []string{played[2], played[0], played[3], played[1]}
	if r := m.Read(shuffled); r.Shape != scenerow.Row || !slices.Equal(r.Order, played) {
		t.Errorf("the map orders the slots %v (%s), the sim plays them %v: front to back is one order",
			r.Order, r.Shape, played)
	}
	for spot, refused := range map[string]bool{"GATE": false, "LM-MOUTH": true, "AP-S1": true} {
		if got := m.Check(gm.Mouths(), []string{spot}); (len(got) > 0) != refused {
			t.Errorf("waiting spot %s: refusals %+v, want refused = %v", spot, got, refused)
		}
	}
}

// storeReq is a plain store: pick at the line, drop into the lane's deepest slot.
func storeReq(id, source, slot string) fleet.CreateOrderRequest {
	return fleet.CreateOrderRequest{
		OrderID: id,
		Blocks: []fleet.OrderBlock{
			{BlockID: id + "-b1", Location: source, BinTask: "JackLoad", Action: protocol.ActionPickup},
			{BlockID: id + "-b2", Location: slot, BinTask: "JackUnload", Action: protocol.ActionDropoff},
		},
		Complete: true,
	}
}

// TestS0Gate_PlainStoreEndToEnd: the tick loop runs a plain store to completion
// on a plant scene (the robot travels to the source, picks up, enters the lane
// single-file, drops at the deepest slot, exits) with every checker clean.
func TestS0Gate_PlainStoreEndToEnd(t *testing.T) {
	sc := plantScene(t)
	sim := New(sc, Options{})
	testutil.MustNoErr(t, sim.AddRobot("R1", "AISLE"), "AddRobot")
	testutil.MustNoErr(t, sim.Submit("R1", storeReq("O1", "LINE-IN", "A1-S2"), false), "Submit")

	ticks, violations, settled := sim.RunUntilIdle(500)
	if !settled {
		t.Fatalf("store did not complete within budget (ran %d ticks)", ticks)
	}
	if len(violations) != 0 {
		t.Fatalf("checkers fired on a healthy store: %+v", violations)
	}
	if !sim.AllIdle() {
		t.Error("robot not idle after completing the store")
	}
}

// TestS0_TwoSameModeStoresShareLane: two stores into one lane are the same
// mode (both inbound); entered deepest-first, both complete single-file with no
// violation. Entered shallow-first they would air-bubble (TestS1_EntryOrderAirBubble).
func TestS0_TwoSameModeStoresShareLane(t *testing.T) {
	sc := plantScene(t)
	sim := New(sc, Options{})
	_ = sim.AddRobot("R1", "AISLE")
	_ = sim.AddRobot("R2", "AISLE")

	// Deep store first, to completion.
	_ = sim.Submit("R1", storeReq("O1", "LINE-IN", "A1-S2"), false)
	_, v1, done1 := sim.RunUntilIdle(500)
	// Then the shallow store.
	_ = sim.Submit("R2", storeReq("O2", "LINE-IN", "A1-S1"), false)
	_, v2, done2 := sim.RunUntilIdle(500)

	if !done1 || !done2 {
		t.Fatalf("same-mode stores did not settle (deep=%v shallow=%v)", done1, done2)
	}
	for _, v := range append(v1, v2...) {
		t.Errorf("checker fired on a legal deepest-first same-mode pair: %s: %s", v.Checker, v.Detail)
	}
}
