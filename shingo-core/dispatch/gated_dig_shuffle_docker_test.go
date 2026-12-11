//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// setupGatedDigGroup builds a group holding a gated lane to dig out of, another
// gated lane standing empty, and (withOpenLane) one ungated lane standing empty.
//
//	GRP-GD
//	├── GD-DUG   (MARKED)   D1 blocker · D2 target      <- the dig happens here
//	├── GD-GATED (MARKED)   G1 empty   · G2 empty       <- another gated lane
//	└── GD-OPEN  (unmarked) O1 empty   · O2 empty       <- an ungated lane
//
// Both empty lanes look the same to findShuffleSlots on every measure but one:
// whether the lane is marked.
func setupGatedDigGroup(t *testing.T, db *store.DB, withOpenLane bool) (grp, dug, gated, open *nodes.Node, dugSlots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"NGRP\")")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")

	bp = &payloads.Payload{Code: "PGD"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: "GRP-GD", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(name, mark string) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+name)
		if mark != "" {
			testutil.MustNoErr(t, db.SetNodeProperty(lane.ID, PropLaneGatePoint, mark), "mark "+name)
		}
		var slots []*nodes.Node
		for d := 1; d <= 2; d++ {
			depth := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			slots = append(slots, s)
		}
		reloaded, err := db.GetNode(lane.ID)
		testutil.MustNoErr(t, err, "db.GetNode(lane.ID)")
		return reloaded, slots
	}
	dug, dugSlots = mkLane("GD-DUG", "GD-DUG-WAIT")
	gated, _ = mkLane("GD-GATED", "GD-GATED-WAIT")
	if withOpenLane {
		open, _ = mkLane("GD-OPEN", "")
	}
	return
}

// TestGatedDig_BlockerMayGoToAnotherGatedLane pins that a dig out of a marked
// lane may park its blocker in another marked lane. lane_gate_dispatch.go splices
// a wait per gated lane the plan enters, each released by its own lane's
// admission, so the plan is expressible; with no ungated lane in the fixture an
// exclusion of marked lanes would leave the dig no candidate at all.
//
// Scar: with every lane of a plant marked, "park in an ungated lane" named no slot
// anywhere, so every dig held from the first minute: six of them, each with a
// partner leg behind it and a starved line behind that. A wait whose releaser is
// "somebody un-marks a lane" is not a wait.
func TestGatedDig_BlockerMayGoToAnotherGatedLane(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, dug, gated, _, dugSlots, bp := setupGatedDigGroup(t, db, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "BIN-GD-BLK")
	target := createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "BIN-GD-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := &orders.Order{EdgeUUID: "dig-gated", StationUID: "line-1", OrderType: OrderTypeRetrieve,
		Status: StatusPending, Quantity: 1, PayloadCode: bp.Code, DeliveryNode: "LINE-GD"}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	// No ungated lane exists in this fixture: an exclusion of marked lanes
	// would leave no candidate at all. It must plan.
	_, pe := d.planner.planBuriedReshuffle(order, &BuriedError{Bin: target, Slot: dugSlots[1], LaneID: dug.ID})
	if pe != nil {
		t.Fatalf("the only free slots are in the other MARKED lane %s and the dig refused to plan "+
			"(%s: %s). That is the exclusion still in place -- and with every lane marked it means no "+
			"dig anywhere can ever start.", gated.Name, pe.Code, pe.Detail)
	}

	legs := legsOf(t, db, order.ID)
	if len(legs) == 0 {
		t.Fatal("the dig wrote no legs")
	}
	released := releaseDwell(t, d, db, legs[0])
	destNode, err := db.GetNodeByDotName(released.DeliveryNode)
	if err != nil || destNode == nil {
		t.Fatalf("resolve the leg's delivery node %q: %v", released.DeliveryNode, err)
	}
	destLane, err := db.LaneForNode(destNode.ID)
	if err != nil {
		t.Fatalf("lane for %q: %v", released.DeliveryNode, err)
	}
	if destLane == nil {
		return // a direct group child is in no lane and cannot collide
	}
	if destLane.ID == dug.ID {
		t.Fatalf("the blocker was parked back into %s, the lane being dug out of -- that exclusion "+
			"is a different one and it stays", dug.Name)
	}
	if destLane.ID != gated.ID {
		t.Errorf("blocker went to lane %s, want the other marked lane %s", destLane.Name, gated.Name)
	}
}

// TestGatedDig_NoSlotAnywhereWaitsRatherThanFailing pins that an empty candidate
// list waits: ErrNoShuffleSlot is transient and retries, and a slot frees the
// moment any other order clears one. The fixture fills the other marked lane, so
// "no slot anywhere" is genuinely none.
//
// MUTATION: drop codeNoShuffleSlot from the transient set in planning_service.go's
// classifier. The Transient() assertion fires: a dig that resumes when a slot
// frees becomes a demand that is gone.
func TestGatedDig_NoSlotAnywhereWaitsRatherThanFailing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, dug, gated, _, dugSlots, bp := setupGatedDigGroup(t, db, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "BIN-GD-BLK")
	target := createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "BIN-GD-TGT")
	// FILL THE OTHER MARKED LANE. It is a legal candidate now, so the only way to
	// reach "no slot anywhere" is for there to genuinely be none.
	gatedSlots, gsErr := db.ListLaneSlots(gated.ID)
	testutil.MustNoErr(t, gsErr, "list the other marked lane slots")
	for gi, gs := range gatedSlots {
		createTestBinAtNode(t, db, bp.Code, gs.ID, fmt.Sprintf("BIN-GD-FILL%d", gi))
	}

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := &orders.Order{EdgeUUID: "dig-nogap", StationUID: "line-1", OrderType: OrderTypeRetrieve,
		Status: StatusPending, Quantity: 1, PayloadCode: bp.Code, DeliveryNode: "LINE-GD"}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	_, pe := d.planner.planBuriedReshuffle(order, &BuriedError{Bin: target, Slot: dugSlots[1], LaneID: dug.ID})
	if pe == nil {
		var dest string
		// The FIRST leg by sequence is the unbury; the last is the retrieve, whose
		// delivery node is the line and would say nothing about the blocker.
		_ = db.DB.QueryRow(
			`SELECT delivery_node FROM orders WHERE parent_order_id = $1 ORDER BY sequence LIMIT 1`,
			order.ID).Scan(&dest)
		t.Fatalf("the only free slots were in the other MARKED lane %s, and the dig planned anyway "+
			"(blocker to %q). That plan cannot be spliced.", gated.Name, dest)
	}
	if pe.Code != codeNoShuffleSlot {
		t.Fatalf("refused with %q (%s), want %q", pe.Code, pe.Detail, codeNoShuffleSlot)
	}
	if !pe.Transient() {
		t.Errorf("no-shuffle-slot came back NON-transient, which terminates the demand. "+
			"A gated dig with nowhere legal to park waits for an ungated slot to free; it does not die. "+
			"Detail: %s", pe.Detail)
	}
	// And it left nothing behind to unwind.
	var legs int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT COUNT(*) FROM orders WHERE parent_order_id = $1`, order.ID).Scan(&legs), "count legs")
	if legs != 0 {
		t.Errorf("%d leg(s) survive a refused plan — a half-built compound is worse than no plan", legs)
	}
}

// TestDig_NeverParksIntoALaneAnotherDigIsHolding pins that a blocker never parks
// in front of a bin somebody is coming for (a hard claim, read by
// shuffleSlotsFrom through store.SlotsBlockedByHardClaims), and that the
// exclusion is owner-blind: the claim belongs to the same order planning the dig.
// Every other ownership test exempts the owner; exempting it here lets a parent
// bury its own target bin.
//
// Scar: a parent re-planning for a second buried bin was handed the slots its
// first excavation had just freed; deepest-first packing entombed the exposed bin,
// and the cascade ran three generations (twelve legs, bins dug out twice, nothing
// picked up) until the lane-stress plant stopped creating orders at order 70.
//
// MUTATION: make shuffleSlotsFrom skip the SlotsBlockedByHardClaims exclusion:
// the blocker should land in GD-OPEN, in front of the claimed bin.
func TestDig_NeverParksIntoALaneAnotherDigIsHolding(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, dug, _, open, dugSlots, bp := setupGatedDigGroup(t, db, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "BIN-F19-BLK")
	target := createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "BIN-F19-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := &orders.Order{EdgeUUID: "f19", StationUID: "line-1", OrderType: OrderTypeRetrieve,
		Status: StatusPending, Quantity: 1, PayloadCode: bp.Code, DeliveryNode: "LINE-F19"}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	// The open lane holds a bin somebody is coming for, at the back; the
	// slots in front of it are what must not be refilled. The claim is the
	// same order's as the dig's, on purpose: the exclusion is owner-blind.
	openSlots, err := db.ListLaneSlots(open.ID)
	testutil.MustNoErr(t, err, "list open-lane slots")
	exposed := createTestBinAtNode(t, db, bp.Code, openSlots[len(openSlots)-1].ID, "BIN-F19-EXPOSED")
	testdb.ClaimBinForTest(t, db, exposed.ID, order.ID)

	// GD-GATED is a legal answer, so the dig plans; whatever the pool holds,
	// the blocker must not land in the lane in front of the claimed bin.
	_, pe := d.planner.planBuriedReshuffle(order, &BuriedError{Bin: target, Slot: dugSlots[1], LaneID: dug.ID})
	if pe != nil {
		t.Fatalf("the dig refused (%s: %s), but the other marked lane was free and is a legal "+
			"candidate now -- only %s is off-limits, because this same order holds it under a dig "+
			"lock", pe.Code, pe.Detail, open.Name)
	}

	legs := legsOf(t, db, order.ID)
	if len(legs) == 0 {
		t.Fatal("the dig wrote no legs")
	}
	released := releaseDwell(t, d, db, legs[0])
	destNode, err := db.GetNodeByDotName(released.DeliveryNode)
	if err != nil || destNode == nil {
		t.Fatalf("resolve the leg delivery node %q: %v", released.DeliveryNode, err)
	}
	destLane, err := db.LaneForNode(destNode.ID)
	testutil.MustNoErr(t, err, "lane for the leg destination")
	if destLane != nil && destLane.ID == open.ID {
		t.Fatalf("the dig parked its blocker into %s, which THIS SAME ORDER is holding under a "+
			"dig lock. That lane free slots are the product of an excavation somebody is still "+
			"waiting on; filling them re-buries the bin the lock exists to protect. Deepest-first "+
			"packing means it fills from the back, so the exposed bin ends up behind a full lane. "+
			"That is the cascade that stopped the plant at order 70.", open.Name)
	}
}
