//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"shingocore/internal/testdb"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// dugLaneFixture builds a dug lane whose own mouth is free:
//
//	GRP-<p>
//	└── LANE-<p>: S1 (depth 1, EMPTY) · S2 (depth 2, BLOCKER) · S3 (depth 3, TARGET)
//
// The dig wants S3 and lifts the blocker out of S2. S1 is empty and reachable,
// so Pass 2 would offer it, and it is the one slot that must not be offered:
// the blocker would move to depth 1, in front of the target. The group has no
// direct children, so Pass 1 finds nothing and Pass 2 is reached.
func dugLaneFixture(t *testing.T, db *store.DB, prefix string, extraLanes int) (grp, lane *nodes.Node, slots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "get NGRP type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "get LANE type")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(name string) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		l := &nodes.Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(l), "create "+name)
		var out []*nodes.Node
		for d := 1; d <= 3; d++ {
			depth := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, d), ParentID: &l.ID, Enabled: true, Depth: &depth}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			out = append(out, s)
		}
		reloaded, _ := db.GetNode(l.ID)
		return reloaded, out
	}

	lane, slots = mkLane(prefix + "-LANE")
	createTestBinAtNode(t, db, bp.Code, slots[1].ID, prefix+"-BIN-BLOCKER") // depth 2
	createTestBinAtNode(t, db, bp.Code, slots[2].ID, prefix+"-BIN-TARGET")  // depth 3

	for i := range extraLanes {
		mkLane(fmt.Sprintf("%s-ALT%d", prefix, i+1))
	}

	grp, _ = db.GetNode(grp.ID)
	return
}

// TestFindShuffleSlots_MustNotParkInTheDugLane: findShuffleSlots's Pass 2
// skips the lane being dug (laneID), so a blocker lifted out of a lane is never
// parked back into it. The dig's exclusive hold would keep orders from
// colliding there, but the blocker would end up in front of the target the dig
// exists to reach.
func TestFindShuffleSlots_MustNotParkInTheDugLane(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, lane, slots, _ := dugLaneFixture(t, db, "D3", 0)

	got, err := findShuffleSlots(db, lane.ID, grp.ID, 1, reservations.Anyone, noClaimantYet, nil)

	for _, s := range got {
		if s.ParentID != nil && *s.ParentID == lane.ID {
			t.Fatalf("findShuffleSlots offered %s, which is a slot of %s — the lane being dug.\n"+
				"The blocker at depth 2 would be parked at depth 1, in front of the depth-3 target the dig is "+
				"uncovering. laneID is a parameter of this function and Pass 2 never compared it to anything.",
				s.Name, lane.Name)
		}
	}
	if err == nil {
		t.Fatalf("want ErrNoShuffleSlot: the only free reachable slot in the plant is %s, inside the dug lane, "+
			"so there is nowhere to park — and nowhere-to-park is congestion that waits, not a plan that succeeds",
			slots[0].Name)
	}
	if !errors.Is(err, ErrNoShuffleSlot) {
		t.Fatalf("error = %v, want ErrNoShuffleSlot — a dig with nowhere to park must WAIT and retry, never fail "+
			"terminally (planBuriedReshuffle maps every other error here to the terminal codeReshuffle)", err)
	}
}

// TestFindShuffleSlots_StillParksInAnotherLane is the control: the dug-lane
// guard excludes one lane and does not disable Pass 2; a blocker still parks in
// a sibling lane.
func TestFindShuffleSlots_StillParksInAnotherLane(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, lane, _, _ := dugLaneFixture(t, db, "D3ALT", 1)

	got, err := findShuffleSlots(db, lane.ID, grp.ID, 1, reservations.Anyone, noClaimantYet, nil)
	if err != nil {
		t.Fatalf("findShuffleSlots: %v — an empty sibling lane is a legitimate place to park a blocker", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d shuffle slots, want 1", len(got))
	}
	if got[0].ParentID == nil || *got[0].ParentID == lane.ID {
		t.Fatalf("shuffle slot = %s (parent %v), want a slot in the sibling lane", got[0].Name, got[0].ParentID)
	}
	// Deepest-first within the chosen lane: the sibling's depth-3 slot, not its
	// mouth. Filling shallow-first is what strands the deeper empties.
	if got[0].Depth == nil || *got[0].Depth != 3 {
		t.Errorf("shuffle slot depth = %v, want 3 — Pass 2 reverse-iterates so the DEEPEST empty is taken first",
			got[0].Depth)
	}
}
