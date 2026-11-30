//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// cross_flow_race_docker_test.go — two flows converging on one lane. Dig A's
// excavation needs somewhere to park a blocker and the only place left is a slot
// in lane B, which is being dug for its own demand. Right of way refuses A at plan
// assembly, so A never enters (stale_dig_docker_test.go is A's part landing first).
//
// The invariant (one inside lane B, at most one inbound to any node) is checked
// after every production call, not at the end. No goroutines: the interleaving is
// driven (B plans and dispatches, then A plans against the lane B has taken), the
// state real concurrency produces; a raced version would catch it only sometimes.

// twoDigsOneGroup builds two lanes that compete for the same parking, with lane
// B's mouth slot as the only fallback:
//
//	GRP
//	├── LANE-A: A1 (blocker) · A2 (target)          ← dig A's excavation
//	├── LANE-B: B1 (EMPTY) · B2 (blocker) · B3 (target)  ← dig B's excavation
//	└── PARK (the group's only direct-child parking)
//
// PARK is a single node, so the second dig to plan cannot have it, and B1 is the
// one slot findShuffleSlots' second pass could offer instead: the offer right of
// way withdraws. Remove PARK's scarcity or B1's freedom and dig A is refused (or
// admitted) for another reason. Both lanes are ungated, so nothing here passes by
// testing the lane gate instead of the rule.
func twoDigsOneGroup(t *testing.T, db *store.DB, prefix string) (grp, laneA, laneB, park *nodes.Node, slotsA, slotsB []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"NGRP\")")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(name string, depth int) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+name)
		var slots []*nodes.Node
		for d := 1; d <= depth; d++ {
			at := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, d), ParentID: &lane.ID, Enabled: true, Depth: &at}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			slots = append(slots, s)
		}
		reloaded, err := db.GetNode(lane.ID)
		testutil.MustNoErr(t, err, "db.GetNode(lane.ID)")
		return reloaded, slots
	}
	laneA, slotsA = mkLane(prefix+"-LANE-A", 2)
	laneB, slotsB = mkLane(prefix+"-LANE-B", 3)

	park = &nodes.Node{Name: prefix + "-PARK", ParentID: &grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(park), "create parking")

	grpRaw, err := db.GetNode(grp.ID)
	grp = testutil.Must(t, grpRaw, err, "db.GetNode(grp.ID)")
	return grp, laneA, laneB, park, slotsA, slotsB, bp
}

// crossFlowInvariant is the pair of facts the scenario is about, asked after
// every production call. Both halves read what production reads: occupancy from
// reservations.OccupantsOf (admitLane's source) and the inbound count from
// CountInFlightOrdersByDeliveryNodeExcluding (CheckDropoffCapacity's), so a second
// definition of "inside" cannot drift from the first.
type crossFlowInvariant struct {
	t     *testing.T
	db    *store.DB
	lanes []*nodes.Node
	slots []*nodes.Node
}

func (inv crossFlowInvariant) holds(when string) {
	inv.t.Helper()
	for _, lane := range inv.lanes {
		occ, err := reservations.OccupantsOf(inv.db.DB, lane.ID)
		testutil.MustNoErr(inv.t, err, "occupants of "+lane.Name)
		if len(occ) > 1 {
			inv.t.Fatalf("%s: lane %s holds %d occupants (%v), want at most one. Two flows are inside "+
				"one single-file corridor at the same moment — the collision Hold B exists to prevent, "+
				"reached through the cross-flow door rather than the sibling one",
				when, lane.Name, len(occ), occ)
		}
	}
	for _, slot := range inv.slots {
		n, err := inv.db.CountInFlightOrdersByDeliveryNodeExcluding(slot.Name, 0)
		testutil.MustNoErr(inv.t, err, "inbound count for "+slot.Name)
		if n > 1 {
			inv.t.Fatalf("%s: %d orders are inbound to %s, want at most one. The second bin lands on the "+
				"first and ApplyArrival evicts the incumbent to _TRANSIT — the sim's SMN_008/SMN_009 "+
				"orphaning (D83a), arrived at from two different digs rather than one",
				when, n, slot.Name)
		}
	}
}

// releaseDwell drives a dwelling dig leg through the release its robot's arrival
// drives in production (arriveAtDwell, then EvaluateWaitLaneForStagedOrder): Core
// chooses where the blocker goes, binds it and appends the tail. It returns the
// leg reloaded, with its destination on it. A leg that is not dwelling (a
// retrieve tail) comes back untouched, so landLeg can call this unconditionally.
func releaseDwell(t *testing.T, d *Dispatcher, db *store.DB, leg *orders.Order) *orders.Order {
	t.Helper()
	if leg.DeliveryNode != "" {
		return leg
	}
	arriveAtDwell(t, db, d, leg)
	fresh, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the dwelling leg")
	if fresh.DeliveryNode == "" {
		t.Fatalf("dwelling leg %d was not released: it is still holding its blocker with no destination "+
			"(queue_cause %q). Either the group genuinely had no free shuffle slot, or the resolver "+
			"declined — read the cause before changing the fixture", leg.ID, fresh.QueueCause)
	}
	return fresh
}

// arriveAtDwell is a dig leg's robot reporting its arrival at the dwell wait.
// The wait follows the pickup, so a robot standing at it has the blocker up:
// the bin is lifted into transit first (its durable half only, as
// MoveBinToTransit writes it) unless it already left its slot.
func arriveAtDwell(t *testing.T, db *store.DB, d *Dispatcher, leg *orders.Order) {
	t.Helper()
	if testdb.OnlyCart(t, leg) != nil {
		bin, err := db.GetBin(*testdb.OnlyCart(t, leg))
		testutil.MustNoErr(t, err, "read the leg's bin")
		if bin.NodeName == leg.SourceNode {
			transit, tErr := db.GetNodeByName(domain.TransitNodeName)
			testutil.MustNoErr(t, tErr, "find the transit node")
			testutil.MustNoErr(t, db.MoveBinToTransit(bin.ID, transit.ID), "lift the blocker")
			d.HandleTransitForLaneGate(leg.ID, *bin.NodeID)
		}
	}
	d.EvaluateWaitLaneForStagedOrder(leg.ID)
}

// landLeg runs a dig leg the way the floor does: the bin arrives at the leg's
// delivery node and the leg terminalizes, which releases its occupancy
// (TerminalizeOrder → reservations.ReleaseByOrder, kind-agnostic). It releases a
// dweller first, since a dig leg's destination is chosen at release; a test that
// observes the leg between dispatch and release calls releaseDwell itself.
func landLeg(t *testing.T, d *Dispatcher, db *store.DB, leg *orders.Order) {
	t.Helper()
	if testdb.OnlyCart(t, leg) == nil {
		t.Fatalf("leg %d carries no bin — the fixture is wrong, not the code", leg.ID)
	}
	leg = releaseDwell(t, d, db, leg)
	dest, err := db.GetNodeByDotName(leg.DeliveryNode)
	testutil.MustNoErr(t, err, "resolve leg destination "+leg.DeliveryNode)
	testutil.MustNoErr(t, db.MoveBinClearingStaging(*testdb.OnlyCart(t, leg), dest.ID, false), "land the leg's bin")
	_, err = db.TerminalizeOrder(leg.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "terminalize the leg")
}

// legsOf returns a compound's children in sequence order, reloaded.
func legsOf(t *testing.T, db *store.DB, parentID int64) []*orders.Order {
	t.Helper()
	legs, err := db.ListChildOrders(parentID)
	testutil.MustNoErr(t, err, "list child orders")
	return legs
}

// TestCrossFlow_TwoDigsOneLane_ANeverStarts pins right of way, two flows live:
//
//  1. dig B plans lane B, takes the group's only parking, and its first leg goes out;
//  2. dig A tries to plan lane A; the only other space is inside lane B, which dig
//     B holds, so right of way refuses it, naming lane B and dig B;
//  3. dig A holds nothing: no lane, no leg, no claim, no robot, under dig-holds-parking;
//  4. B's legs run out, the lane clears and the lock lifts;
//  5. A plans against a group with room, and both demands finish.
//
// MUTATION: in findShuffleSlots, use db.ListChildNodes(groupID) in place of
// db.ListChildNodesUnlocked(groupID, asker): dig A plans and step 2 fires.
func TestCrossFlow_TwoDigsOneLane_ANeverStarts(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	_, laneA, laneB, park, slotsA, slotsB, bp := twoDigsOneGroup(t, db, "XF")

	blockerA := testdb.CreateBinAtNode(t, db, bp.Code, slotsA[0].ID, "XF-A-BLK")
	targetA := testdb.CreateBinAtNode(t, db, bp.Code, slotsA[1].ID, "XF-A-TGT")
	// Lane B is [empty, blocker, target]: the mouth slot is what dig A can be
	// offered, and the bin behind it is what dig B has to move.
	testdb.CreateBinAtNode(t, db, bp.Code, slotsB[1].ID, "XF-B-BLK")
	targetB := testdb.CreateBinAtNode(t, db, bp.Code, slotsB[2].ID, "XF-B-TGT")
	lineA := lineNode(t, db, "XF-LINE-A")
	lineB := lineNode(t, db, "XF-LINE-B")

	inv := crossFlowInvariant{
		t: t, db: db,
		lanes: []*nodes.Node{laneA, laneB},
		slots: append(append([]*nodes.Node{park}, slotsA...), slotsB...),
	}
	inv.holds("before anything ran")

	mkDemand := func(uuid, delivery string) *orders.Order {
		return testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = uuid
			o.OrderType = OrderTypeRetrieve
			o.PayloadCode = bp.Code
			o.DeliveryNode = delivery
			o.Status = protocol.StatusPending
		})
	}
	demandA := mkDemand("xf-demand-a", lineA.Name)
	demandB := mkDemand("xf-demand-b", lineB.Name)

	// ── 1. DIG B PLANS AND ENTERS ─────────────────────────────────────────────
	if _, pe := d.planner.planBuriedReshuffle(demandB, &BuriedError{Bin: targetB, Slot: slotsB[2], LaneID: laneB.ID}); pe != nil {
		t.Fatalf("dig B must plan cleanly against a quiet group, got %s: %s", pe.Code, pe.Detail)
	}
	inv.holds("after dig B planned")

	legsB := legsOf(t, db, demandB.ID)
	if len(legsB) != 2 {
		t.Fatalf("dig B planned %d leg(s), want an unbury and a retrieve", len(legsB))
	}
	if legsB[0].VendorOrderID == "" {
		t.Fatalf("dig B's first leg was never dispatched (queue_cause %q) — the group was quiet", legsB[0].QueueCause)
	}
	// It is inside lane B, holding its blocker and its row: under the outbound
	// dwell the leg lifts and stays.
	occRaw, err := reservations.OccupantsOf(db.DB, laneB.ID)
	if occ := testutil.Must(t, occRaw, err, "reservations.OccupantsOf(db.DB, laneB.ID)"); len(occ) != 1 || occ[0] != legsB[0].ID {
		t.Fatalf("lane B occupants = %v, want exactly dig B's first leg (%d), which is dwelling in it",
			occ, legsB[0].ID)
	}
	// It takes the only parking when it is released, so B holds the group's
	// one direct-child spot and A has nothing but lane B. B's retrieve must
	// still be waiting when A asks (the slots in front of a bin being collected
	// are no parking), so the fleet refuses that one dispatch, as a busy fleet
	// does.
	backend.SetOnRelease(func() { backend.SetFail(true) })
	releasedB0 := releaseDwell(t, d, db, legsB[0])
	backend.SetOnRelease(nil)
	if r, rErr := db.GetOrder(legsB[1].ID); rErr != nil || r.VendorOrderID != "" {
		t.Fatalf("fixture: dig B's retrieve went out (err %v) while the fleet was refusing", rErr)
	}
	if releasedB0.DeliveryNode != park.Name {
		t.Fatalf("dig B's unbury was released onto %s, want the group's parking %s — the fixture's "+
			"premise is that B takes the only direct-child spot, leaving A nothing but lane B",
			releasedB0.DeliveryNode, park.Name)
	}
	legsB = legsOf(t, db, demandB.ID)

	// ── 2. DIG A IS REFUSED, AND THE REFUSAL NAMES WHOSE LANE IT IS ───────────
	//
	// The re-ask loop is kept from the old shape and matters as much: a rule that
	// refuses once and lets the second attempt through is not a rule. Every pass
	// must reach the same answer while lane B is B's.
	var pe *planningError
	for range 3 {
		_, pe = d.planner.planBuriedReshuffle(demandA, &BuriedError{Bin: targetA, Slot: slotsA[1], LaneID: laneA.ID})
		if pe == nil {
			t.Fatalf("dig A PLANNED while dig B holds lane %s — the only parking left in the group is "+
				"inside that lane, and a dig that plans into a lane another dig holds is the wedge this "+
				"rule exists to make unconstructable", laneB.Name)
		}
		inv.holds("while dig A is refused against dig B's lane")
	}
	var held *DigParkingHeldError
	if !errors.As(pe.Err, &held) {
		t.Fatalf("dig A was refused as %q (%s) — right of way must refuse with the typed error, because "+
			"a wait that cannot name the order it is waiting on has no releaser a reader can check "+
			"(law 8)", pe.Code, pe.Detail)
	}
	if held.Lane != laneB.Name {
		t.Errorf("the refusal names lane %q, want %q — the lane an operator has to look at is the one "+
			"that must free, not the one being dug", held.Lane, laneB.Name)
	}
	if held.HolderID != demandB.ID {
		t.Errorf("the refusal names dig %d, want demand B (%d) — planBuriedReshuffle re-parents the "+
			"demand, so the demand IS the dig that holds lane B", held.HolderID, demandB.ID)
	}

	// ── 3. AND DIG A HOLDS NOTHING ────────────────────────────────────────────
	// The refusal happens before the lock, any child or any claim, so A is no
	// party to a wait-for graph.
	if legs := legsOf(t, db, demandA.ID); len(legs) != 0 {
		t.Fatalf("dig A wrote %d leg(s) after being refused — a refused dig must hold nothing, and a "+
			"child order is a claim on a bin", len(legs))
	}
	if d.laneLock.IsLocked(laneA.ID) {
		t.Fatal("dig A took lane A after being refused — the plan precedes the lock precisely so this " +
			"refusal is free")
	}
	blkA, err := db.GetBin(blockerA.ID)
	testutil.MustNoErr(t, err, "reload dig A's blocker")
	if blkA.ClaimedBy != nil {
		t.Errorf("dig A's blocker is claimed by order %d after the dig was refused — an unclaimed bin "+
			"is what lets some other flow use it while A waits", *blkA.ClaimedBy)
	}
	occRaw, err = reservations.OccupantsOf(db.DB, laneA.ID)
	if occ := testutil.Must(t, occRaw, err, "reservations.OccupantsOf(db.DB, laneA.ID)"); len(occ) != 0 {
		t.Errorf("lane A has occupants %v after dig A was refused — nothing was ever dispatched", occ)
	}
	waitingA, err := db.GetOrder(demandA.ID)
	testutil.MustNoErr(t, err, "reload demand A")
	if protocol.IsTerminal(waitingA.Status) {
		t.Fatalf("demand A is %q — right of way is congestion and congestion never terminates anything",
			waitingA.Status)
	}
	if waitingA.QueueCause != string(CauseDigHoldsParking) {
		t.Errorf("demand A is parked under cause %q, want %q — %q would send a reader to look at a full "+
			"group, and the group is not full",
			waitingA.QueueCause, CauseDigHoldsParking, CauseNoShuffleSlot)
	}

	// ── 4. DIG B RUNS OUT ─────────────────────────────────────────────────────
	backend.SetFail(false)
	landLeg(t, d, db, legsB[0]) // the blocker reaches parking
	inv.holds("after dig B's unbury landed")
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demandB.ID), "re-drive dig B onto its retrieve")
	inv.holds("after dig B's retrieve was admitted")

	legsB = legsOf(t, db, demandB.ID)
	if legsB[1].VendorOrderID == "" {
		t.Fatalf("dig B's retrieve never went out (queue_cause %q) — its own lane is clear and the bin "+
			"in front of it has gone", legsB[1].QueueCause)
	}
	landLeg(t, d, db, legsB[1])
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demandB.ID), "close dig B")
	inv.holds("after dig B finished")

	doneB, err := db.GetOrder(demandB.ID)
	testutil.MustNoErr(t, err, "reload demand B")
	if doneB.Status != protocol.StatusConfirmed {
		t.Fatalf("demand B is %q, want confirmed — it is the flow that WON, and the winner completing "+
			"is the least this scenario owes", doneB.Status)
	}
	if d.laneLock.IsLocked(laneB.ID) {
		t.Fatal("lane B is still locked after its dig finished — dig A is waiting on exactly that " +
			"release, and nothing else would ever give it one")
	}
	atLine, err := db.GetBin(targetB.ID)
	testutil.MustNoErr(t, err, "reload demand B's bin")
	if atLine.NodeID == nil || *atLine.NodeID != lineB.ID {
		t.Errorf("demand B's bin is at node %v, want the line %d — the retrieve is what the dig was FOR",
			atLine.NodeID, lineB.ID)
	}

	// ── 5. AND NOW DIG A PLANS ────────────────────────────────────────────────
	// The releaser is real: a rule that refuses correctly and never lets the
	// refused party through is a wedge.
	if _, pe := d.planner.planBuriedReshuffle(demandA, &BuriedError{Bin: targetA, Slot: slotsA[1], LaneID: laneA.ID}); pe != nil {
		t.Fatalf("dig A is STILL refused (%s: %s) after dig B released lane %s — the wait named that "+
			"release as its releaser", pe.Code, pe.Detail, laneB.Name)
	}
	inv.holds("after dig A planned into the freed group")

	legsA := legsOf(t, db, demandA.ID)
	if len(legsA) != 2 {
		t.Fatalf("dig A planned %d leg(s), want an unbury and a retrieve", len(legsA))
	}
	releaseDwell(t, d, db, legsA[0])
	if legsA[0].VendorOrderID == "" {
		t.Fatalf("dig A's leg is STILL holding (queue_cause %q) after lane %s cleared — the wait had no "+
			"releaser, which makes it a stall wearing a queue reason", legsA[0].QueueCause, laneB.Name)
	}
	landLeg(t, d, db, legsA[0])
	inv.holds("after dig A's blocker landed in lane B")
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demandA.ID), "re-drive dig A onto its retrieve")
	inv.holds("after dig A's retrieve was admitted")

	legsA = legsOf(t, db, demandA.ID)
	if legsA[1].VendorOrderID == "" {
		t.Fatalf("dig A's retrieve never went out (queue_cause %q)", legsA[1].QueueCause)
	}
	landLeg(t, d, db, legsA[1])
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demandA.ID), "close dig A")
	inv.holds("after both flows finished")

	doneA, err := db.GetOrder(demandA.ID)
	testutil.MustNoErr(t, err, "reload demand A")
	if doneA.Status != protocol.StatusConfirmed {
		t.Fatalf("demand A is %q, want confirmed — it lost the race, which costs it time and must cost "+
			"it nothing else", doneA.Status)
	}

	// The blocker is where Core sent it, in lane B. Which slot is not pinned:
	// the choice is made after dig B finished, findShuffleSlots packs
	// deepest-first, and the assertion is the pair that matters: the lane the
	// flows converged on, and the bin at the node the leg's own row named.
	landed, err := db.GetBin(blockerA.ID)
	testutil.MustNoErr(t, err, "reload dig A's blocker")
	if landed.NodeID == nil {
		t.Fatalf("dig A's blocker is at no node at all after its leg landed")
	}
	landedLane, err := db.LaneForNode(*landed.NodeID)
	testutil.MustNoErr(t, err, "resolve the lane dig A's blocker landed in")
	if landedLane == nil || landedLane.ID != laneB.ID {
		t.Errorf("dig A's blocker ended in %s, want lane B — the convergence is the whole scenario",
			nodeName(landedLane))
	}
	aimed, err := db.GetNodeByDotName(legsA[0].DeliveryNode)
	testutil.MustNoErr(t, err, "resolve the slot dig A's leg was released onto")
	if aimed == nil || *landed.NodeID != aimed.ID {
		t.Errorf("dig A's blocker is at node %d but its leg was released onto %q — the row and the bin "+
			"disagree, which is the stale-binding failure the late choice exists to remove",
			*landed.NodeID, legsA[0].DeliveryNode)
	}

	// THE LEDGER IS CLEAN. Every hold released on every exit — an orphaned
	// occupancy row makes a lane look permanently busy to everything that follows.
	if d.laneLock.IsLocked(laneA.ID) {
		t.Error("lane A is still locked after its dig finished")
	}
	for _, lane := range []*nodes.Node{laneA, laneB} {
		occRaw, err := reservations.OccupantsOf(db.DB, lane.ID)
		if occ := testutil.Must(t, occRaw, err, "reservations.OccupantsOf(db.DB, lane.ID)"); len(occ) != 0 {
			t.Errorf("lane %s still has occupants %v after both flows completed", lane.Name, occ)
		}
	}
}
