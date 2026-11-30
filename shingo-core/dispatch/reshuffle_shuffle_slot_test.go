//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// setupTwoLanesWithShuffles builds an NGRP with TWO buried lanes and `shuffles`
// group-level shuffle slots between them:
//
//	‹prefix›
//	├── LANE-A: A1 (depth 1, blocker) · A2 (depth 2, target)
//	├── LANE-B: B1 (depth 1, blocker) · B2 (depth 2, target)
//	└── SHUF-1 … SHUF-N (the only places a blocker can go)
//
// Every lane slot is occupied, so the SHUF nodes are the only free ones in the
// group — which is the point: the two digs are forced to want the same pool, and
// the count is what decides whether they compete for one slot or divert onto two.
// Both arms of the capacity gate are the same geometry with a different N.
func setupTwoLanesWithShuffles(t *testing.T, db *store.DB, prefix string, shuffles int) (grp *nodes.Node, laneA, laneB *nodes.Node, slotsA, slotsB []*nodes.Node, shufs []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, _ := db.GetNodeTypeByCode("NGRP")
	lanType, _ := db.GetNodeTypeByCode("LANE")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(name string) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+name)
		var slots []*nodes.Node
		for d := 1; d <= 2; d++ {
			depth := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			slots = append(slots, s)
		}
		reloaded, _ := db.GetNode(lane.ID)
		return reloaded, slots
	}
	laneA, slotsA = mkLane(prefix + "-LANE-A")
	laneB, slotsB = mkLane(prefix + "-LANE-B")

	for i := 1; i <= shuffles; i++ {
		s := &nodes.Node{Name: fmt.Sprintf("%s-SHUF-%d", prefix, i), ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(s), "create shuffle slot")
		shufs = append(shufs, s)
	}

	grp, _ = db.GetNode(grp.ID)
	return grp, laneA, laneB, slotsA, slotsB, shufs, bp
}

// setupTwoLanesOneShuffle is the starvation geometry: the same two lanes with a
// pool of exactly one.
func setupTwoLanesOneShuffle(t *testing.T, db *store.DB) (grp *nodes.Node, laneA, laneB *nodes.Node, slotsA, slotsB []*nodes.Node, shuf *nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grp, laneA, laneB, slotsA, slotsB, shufs, bp := setupTwoLanesWithShuffles(t, db, "1SHUF", 1)
	return grp, laneA, laneB, slotsA, slotsB, shufs[0], bp
}

// TestFindShuffleSlots_TwoDigsMustNotShareASlot: shuffle slots are a
// group-scoped resource while the lane lock is keyed on the lane being dug, so
// digs in different lanes both proceed. A dig leg is dispatched with no
// destination and picks one at release, so both digs are driven to their
// release on a pool of one: exactly one leg is inbound to the slot and the
// other waits holding its blocker (the plan-time count asks the group as it
// stands, so both digs may start).
//
// Scar: on the houseserver sim two digs chose the same slot three seconds
// apart; the second blocker landed on the first, EvictStaleGhostBinsTx threw
// the first to _TRANSIT, and two bins were orphaned.
func TestFindShuffleSlots_TwoDigsMustNotShareASlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, laneA, laneB, slotsA, slotsB, shuf, bp := setupTwoLanesOneShuffle(t, db)

	// Both lanes buried: a blocker at the mouth, the target behind it.
	createTestBinAtNode(t, db, bp.Code, slotsA[0].ID, "BIN-A-BLK")
	targetA := createTestBinAtNode(t, db, bp.Code, slotsA[1].ID, "BIN-A-TGT")
	createTestBinAtNode(t, db, bp.Code, slotsB[0].ID, "BIN-B-BLK")
	targetB := createTestBinAtNode(t, db, bp.Code, slotsB[1].ID, "BIN-B-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Dig 1 (lane A) plans first and takes the only shuffle slot.
	orderA := &orders.Order{EdgeUUID: "dig-a", StationUID: "line-1", OrderType: OrderTypeRetrieve, Status: StatusPending, Quantity: 1, PayloadCode: bp.Code, DeliveryNode: lineNode(t, db, "1SHUF-LINE-A").Name}
	testutil.MustNoErr(t, db.CreateOrder(orderA), "create order A")
	_, peA := d.planner.planBuriedReshuffle(orderA, &BuriedError{Bin: targetA, Slot: slotsA[1], LaneID: laneA.ID})
	if peA != nil {
		t.Fatalf("dig A should have planned (the shuffle slot was free): %s: %s", peA.Code, peA.Detail)
	}

	// A's first leg is dispatched and dwelling in lane A, holding its blocker with
	// no destination. Releasing it is where the slot is chosen and claimed.
	legsA := legsOf(t, db, orderA.ID)
	if len(legsA) != 2 {
		t.Fatalf("dig A planned %d leg(s), want an unbury and a retrieve", len(legsA))
	}
	if legsA[0].DeliveryNode != "" {
		t.Fatalf("dig A's unbury was born aimed at %q — the destination is chosen at release now, so a "+
			"plan-time binding means the dwell was bypassed", legsA[0].DeliveryNode)
	}
	releasedA := releaseDwell(t, d, db, legsA[0])
	if releasedA.DeliveryNode != shuf.Name {
		t.Fatalf("dig A's blocker went to %q, want the group's only free slot %s",
			releasedA.DeliveryNode, shuf.Name)
	}

	// Dig 2 (lane B) plans while dig A's blocker is in flight to SHUF-1; its
	// leg does not take that slot, though nothing physically occupies it yet.
	orderB := &orders.Order{EdgeUUID: "dig-b", StationUID: "line-1", OrderType: OrderTypeRetrieve, Status: StatusPending, Quantity: 1, PayloadCode: bp.Code, DeliveryNode: lineNode(t, db, "1SHUF-LINE-B").Name}
	testutil.MustNoErr(t, db.CreateOrder(orderB), "create order B")
	_, peB := d.planner.planBuriedReshuffle(orderB, &BuriedError{Bin: targetB, Slot: slotsB[1], LaneID: laneB.ID})
	if peB != nil {
		// The count check asks the group as it stands, and A's leg has booked the
		// only slot, so a refusal here is the transient one.
		if peB.Code != codeNoShuffleSlot {
			t.Fatalf("dig B refused with code %q (%s), want %q — a crowded group is not a broken lane; "+
				"it must WAIT for a slot (D18-Q4 wait-not-fail)", peB.Code, peB.Detail, codeNoShuffleSlot)
		}
		if !peB.Transient() {
			t.Errorf("dig B's refusal is not Transient() — it will terminally fail the order instead of retrying")
		}
	} else {
		// It planned, so its leg dwells rather than take the booked slot.
		legsB := legsOf(t, db, orderB.ID)
		if len(legsB) == 0 {
			t.Fatal("dig B planned but wrote no legs")
		}
		arriveAtDwell(t, db, d, legsB[0])
		heldB, err := db.GetOrder(legsB[0].ID)
		testutil.MustNoErr(t, err, "reload dig B's leg")
		if heldB.DeliveryNode != "" {
			t.Fatalf("dig B's leg was released to %q while dig A's blocker is already inbound to %s — "+
				"the second blocker lands on the first and ApplyArrival evicts the incumbent to _TRANSIT "+
				"(the sim's SMN_008/SMN_009 orphaning, D83a)", heldB.DeliveryNode, shuf.Name)
		}
		if QueueCause(heldB.QueueCause) != CauseNoShuffleSlot {
			t.Errorf("dig B's dwelling leg carries cause %q, want %q — a robot standing in a lane holding "+
				"a bin with nowhere to put it is the one wait that must say so on the row",
				heldB.QueueCause, CauseNoShuffleSlot)
		}
		if protocol.IsTerminal(heldB.Status) {
			t.Errorf("dig B's leg is %s — no free shuffle slot is congestion and WAITS, it does not "+
				"terminate the demand", heldB.Status)
		}
	}

	// The invariant, whichever way dig B went: exactly one leg is inbound to SHUF-1.
	var inbound int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM orders WHERE delivery_node = $1 AND parent_order_id IS NOT NULL`, shuf.Name,
	).Scan(&inbound), "count legs inbound to the shuffle slot")
	if inbound != 1 {
		t.Fatalf("%d dig legs are inbound to %s, want exactly 1.\n"+
			"Two digs in different lanes booked the same shuffle slot: the second blocker will land on "+
			"the first, and ApplyArrival evicts the incumbent to _TRANSIT. This is the sim's SMN_008/"+
			"SMN_009 orphaning (D83a).", inbound, shuf.Name)
	}
	_ = grp
}

// TestFindShuffleSlots_TwoDigsDivertOntoDifferentSlots is the other arm: on a
// group with room, the second dig sees the first's slot as spoken for and takes
// another, rather than waiting or landing on top, and both digs then run to
// the end, where a leaked slot or lock would show.
//
// MUTATION: reduce nodes.SlotTakeableSQL, as TakeableSlotsInGroup asks it, to
// its bin clause; both digs pick the same empty slot and the "different
// drop-offs" assertion fires.
func TestFindShuffleSlots_TwoDigsDivertOntoDifferentSlots(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneA, laneB, slotsA, slotsB, shufs, bp := setupTwoLanesWithShuffles(t, db, "2SHUF", 2)

	blockerA := testdb.CreateBinAtNode(t, db, bp.Code, slotsA[0].ID, "2SHUF-A-BLK")
	targetA := testdb.CreateBinAtNode(t, db, bp.Code, slotsA[1].ID, "2SHUF-A-TGT")
	blockerB := testdb.CreateBinAtNode(t, db, bp.Code, slotsB[0].ID, "2SHUF-B-BLK")
	targetB := testdb.CreateBinAtNode(t, db, bp.Code, slotsB[1].ID, "2SHUF-B-TGT")
	lineA := lineNode(t, db, "2SHUF-LINE-A")
	lineB := lineNode(t, db, "2SHUF-LINE-B")

	mkDemand := func(uuid, delivery string) *orders.Order {
		return testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = uuid
			o.OrderType = OrderTypeRetrieve
			o.PayloadCode = bp.Code
			o.DeliveryNode = delivery
			o.Status = protocol.StatusPending
		})
	}
	demandA := mkDemand("2shuf-a", lineA.Name)
	demandB := mkDemand("2shuf-b", lineB.Name)

	if _, pe := d.planner.planBuriedReshuffle(demandA, &BuriedError{Bin: targetA, Slot: slotsA[1], LaneID: laneA.ID}); pe != nil {
		t.Fatalf("dig A must plan against an empty pool of two, got %s: %s", pe.Code, pe.Detail)
	}
	// Dig B plans while dig A's blocker is in flight: nothing physically occupies
	// A's slot yet, and with room in the group the answer is the other slot.
	if _, pe := d.planner.planBuriedReshuffle(demandB, &BuriedError{Bin: targetB, Slot: slotsB[1], LaneID: laneB.ID}); pe != nil {
		t.Fatalf("dig B was refused (%s: %s) with a free slot standing in the group. A gate that cannot "+
			"tell 'spoken for' from 'no room' turns every second dig into a wait", pe.Code, pe.Detail)
	}

	legsA, legsB := legsOf(t, db, demandA.ID), legsOf(t, db, demandB.ID)
	if len(legsA) != 2 || len(legsB) != 2 {
		t.Fatalf("legs = %d / %d, want an unbury and a retrieve each", len(legsA), len(legsB))
	}

	// Two dwellers released back to back, each holding its blocker with no
	// destination: they come out on different slots because the resolver claims
	// the slot as it selects; nothing else serializes them (different lanes).
	releasedA := releaseDwell(t, d, db, legsA[0])
	releasedB := releaseDwell(t, d, db, legsB[0])
	if releasedA.DeliveryNode == releasedB.DeliveryNode {
		t.Fatalf("both digs were released onto %s — the capacity gate did not divert them, so the second "+
			"blocker lands on the first and ApplyArrival evicts the incumbent to _TRANSIT",
			releasedA.DeliveryNode)
	}
	legsA, legsB = legsOf(t, db, demandA.ID), legsOf(t, db, demandB.ID)
	for _, s := range shufs {
		n, err := db.CountInFlightOrdersByDeliveryNodeExcluding(s.Name, 0)
		testutil.MustNoErr(t, err, "inbound count for "+s.Name)
		if n != 1 {
			t.Errorf("%d orders inbound to %s, want exactly 1 — with two digs and two slots the pool "+
				"should be exactly consumed", n, s.Name)
		}
	}
	for _, leg := range []*orders.Order{legsA[0], legsB[0]} {
		if leg.VendorOrderID == "" {
			t.Fatalf("unbury leg %d never went out (queue_cause %q) — the two digs are in different "+
				"lanes and neither is inside the other's", leg.ID, leg.QueueCause)
		}
	}

	// ── and both run out ──────────────────────────────────────────────────────
	for _, demand := range []*orders.Order{demandA, demandB} {
		legs := legsOf(t, db, demand.ID)
		landLeg(t, d, db, legs[0])
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(demand.ID), "re-drive onto the retrieve")
		legs = legsOf(t, db, demand.ID)
		if legs[1].VendorOrderID == "" {
			t.Fatalf("demand %d's retrieve never went out (queue_cause %q) — its lane is clear and its "+
				"blocker has gone", demand.ID, legs[1].QueueCause)
		}
		landLeg(t, d, db, legs[1])
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(demand.ID), "close the compound")
	}

	for _, demand := range []*orders.Order{demandA, demandB} {
		done, err := db.GetOrder(demand.ID)
		testutil.MustNoErr(t, err, "reload demand")
		if done.Status != protocol.StatusConfirmed {
			t.Errorf("demand %d is %q, want confirmed — slot competition costs time and must cost "+
				"nothing else", demand.ID, done.Status)
		}
	}

	// The blockers are in two different places: the order rows are the plan,
	// the bins the outcome.
	landedA, err := db.GetBin(blockerA.ID)
	testutil.MustNoErr(t, err, "reload blocker A")
	landedB, err := db.GetBin(blockerB.ID)
	testutil.MustNoErr(t, err, "reload blocker B")
	if landedA.NodeID == nil || landedB.NodeID == nil || *landedA.NodeID == *landedB.NodeID {
		t.Errorf("the two blockers ended at nodes %v and %v — one bin is on top of the other",
			landedA.NodeID, landedB.NodeID)
	}
	for _, want := range []struct {
		bin  int64
		line *nodes.Node
	}{{targetA.ID, lineA}, {targetB.ID, lineB}} {
		delivered, gErr := db.GetBin(want.bin)
		testutil.MustNoErr(t, gErr, "reload a retrieved bin")
		if delivered.NodeID == nil || *delivered.NodeID != want.line.ID {
			t.Errorf("bin %d is at node %v, want the line %d — the retrieve is what the dig was FOR",
				want.bin, delivered.NodeID, want.line.ID)
		}
	}

	// The ledger is clean: both locks lifted, no occupancy left behind.
	for _, lane := range []*nodes.Node{laneA, laneB} {
		if d.laneLock.IsLocked(lane.ID) {
			t.Errorf("lane %s is still locked after its dig completed", lane.Name)
		}
		if occ, _ := reservations.OccupantsOf(db.DB, lane.ID); len(occ) != 0 {
			t.Errorf("lane %s still has occupants %v", lane.Name, occ)
		}
	}
}
