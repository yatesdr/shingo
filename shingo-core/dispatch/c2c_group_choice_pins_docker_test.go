//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The release chooses a drop across the whole node group: the plan targets the
// group; the drop is chosen by the group's configured store algorithm, hard
// rules first and no scoring; the gate is keyed by group; room is a group
// count; the stop is the group's waiting spot. A plan's hold on its pencilled
// slot is a pending slot row tagged reserved_by='groupRoom', and commitment
// wins over rank on a staged robot's paper.
//
// The fixture is one group G with two lanes, A and B, under G's own waiting
// spot (testdb.MarkGroup); a swap at that spot has its interior drop pencilled
// in lane A and stamped with G. Each pin runs one gate pass and reads the drop.

// c2cGroup is G: two lanes of slots, [0] the mouth, deeper as the index grows.
type c2cGroup struct {
	grp          *nodes.Node
	spot         string
	laneA, laneB *nodes.Node
	a, b         []*nodes.Node
}

// c2cTwoLaneGroup builds G with lanes A (depthA slots) and B (depthB slots),
// marked by the group's waiting spot.
func c2cTwoLaneGroup(t *testing.T, db *store.DB, prefix string, depthA, depthB int) c2cGroup {
	t.Helper()
	ngrp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "LANE type")
	grp := &nodes.Node{Name: prefix + "-GRP", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrp.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create the group")
	testdb.MarkGroup(t, db, grp.ID)
	mk := func(name string, depth int) (*nodes.Node, []*nodes.Node) {
		lane := &nodes.Node{Name: name, IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: &grp.ID}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+name)
		var slots []*nodes.Node
		for i := 0; i < depth; i++ {
			d := i
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, i), Enabled: true, ParentID: &lane.ID, Depth: &d}
			testutil.MustNoErr(t, db.CreateNode(s), "create a slot of "+name)
			slots = append(slots, s)
		}
		return lane, slots
	}
	g := c2cGroup{grp: grp, spot: grp.Name + "-WAIT"}
	g.laneA, g.a = mk(prefix+"-LA", depthA)
	g.laneB, g.b = mk(prefix+"-LB", depthB)
	return g
}

// c2cSwapPlan is a coordinated swap: the press's full to a drop pencilled at
// pencil (stamped with G), then a carrier from fetchAt, then press2. The lane
// wait names lane A; a later step in lane A carries no wait of its own.
func c2cSwapPlan(g c2cGroup, press, pencil, fetchAt, press2 string, fetchEmpty bool) []resolvedStep {
	return []resolvedStep{
		{Action: protocol.ActionWait, Node: press, WaitKind: WaitKindStation},
		{Action: protocol.ActionPickup, Node: press},
		{Action: protocol.ActionWait, Node: g.spot, WaitKind: WaitKindLane, WaitLane: g.laneA.ID},
		{Action: protocol.ActionDropoff, Node: pencil, Group: g.grp.Name},
		{Action: protocol.ActionPickup, Node: fetchAt, Empty: fetchEmpty},
		{Action: protocol.ActionDropoff, Node: press2},
	}
}

// c2cAtSpot stages the swap at G's waiting spot: dispatched (a vendor order),
// staged, and indexed at the lane wait (wait index 1: the station wait is 0),
// the committed robot of the model. priority ranks it by DemandRank.
func c2cAtSpot(t *testing.T, db *store.DB, uuid, payload string, priority int, steps []resolvedStep) *orders.Order {
	t.Helper()
	planJSON, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal the plan of "+uuid)
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.StationUID = "line-1"
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.PayloadCode = payload
		o.SourceNode = steps[1].Node
		o.DeliveryNode = steps[len(steps)-1].Node
		o.Status = protocol.StatusStaged
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(o.ID, string(planJSON)), "persist the plan of "+uuid)
	testutil.MustNoErr(t, db.UpdateOrderVendor(o.ID, strings.ToUpper(uuid)+"-V1", "WAITING", "AMR-1"), "set the vendor order")
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(o.ID, 0, 1), "stand it at the group's spot")
	if priority != 0 {
		_, err := db.Exec(`UPDATE orders SET priority = $1 WHERE id = $2`, priority, o.ID)
		testutil.MustNoErr(t, err, "rank "+uuid)
	}
	o, err = db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload "+uuid)
	if !IsGateStaged(o) {
		t.Fatalf("fixture: %s must be gate-staged at %s (wait index %d)", uuid, steps[2].Node, o.WaitIndex)
	}
	return o
}

// c2cPaper writes the plan's hold on its pencilled slot: one pending slot row
// tagged reserved_by='groupRoom'.
func c2cPaper(t *testing.T, db *store.DB, orderID int64, slot *nodes.Node) {
	t.Helper()
	testutil.MustNoErr(t, reservations.AcquireSlot(db.DB, orderID, slot.ID, "groupRoom"),
		"pencil the paper on "+slot.Name)
}

// c2cGatePass is one gate pass over G's waiters: EvaluateLaneReleases on lane A
// runs the pass of A's group.
func c2cGatePass(d *Dispatcher, g c2cGroup) {
	d.EvaluateLaneReleases(g.laneA.ID)
}

// c2cReload re-reads o and its plan.
func c2cReload(t *testing.T, db *store.DB, o *orders.Order) (*orders.Order, []resolvedStep) {
	t.Helper()
	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(after.StepsJSON), &steps), "read the plan")
	return after, steps
}

// c2cInteriorDrop is the swap's first drop, wherever a wait was spliced around it.
func c2cInteriorDrop(steps []resolvedStep) (int, resolvedStep) {
	for i, s := range steps {
		if s.Action == protocol.ActionDropoff {
			return i, s
		}
	}
	return -1, resolvedStep{}
}

// c2cLaneOf is the lane a slot stands in, or 0.
func c2cLaneOf(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	n, err := db.GetNodeByDotName(name)
	if err != nil || n == nil {
		return 0
	}
	lane, err := db.LaneForNode(n.ID)
	if err != nil || lane == nil {
		return 0
	}
	return lane.ID
}

// c2cSlotRowsIn counts the order's live slot rows on slots of one lane.
func c2cSlotRowsIn(t *testing.T, db *store.DB, orderID, laneID int64) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM reservations r JOIN nodes n ON n.id = r.node_id
		WHERE r.order_id = $1 AND r.resource_kind = 'slot' AND r.state <> 'released' AND n.parent_id = $2`,
		orderID, laneID).Scan(&n), "count slot rows in a lane")
	return n
}

// TestC2cPin_OrderTwoSixtySixsShapePassesAtTheGroupsSpot: the drop is pencilled
// at A's mouth, in front of the empty the same swap fetches next from A1. The
// hard rule "never bury the order's own later pickup" sets A aside before the
// group's algorithm runs, so the drop lands in B; the later pickup in A keeps a
// lane wait of its own; the delivery stays the press. It is
// TestC2bPin_AMidTripDropThatWouldWallItsOwnPickupIsWidened built on the
// group's spot; TestC2cPin_OneChooserNoWidenArm holds that no widen arm exists.
func TestC2cPin_OrderTwoSixtySixsShapePassesAtTheGroupsSpot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CP1A", 2, 2)
	press, press2 := lineNode(t, db, "C2CP1A-PRESS"), lineNode(t, db, "C2CP1A-PRESS2")
	testdb.CreateBinAtNode(t, db, "", g.a[1].ID, "C2CP1A-EMPTY")
	swap := c2cAtSpot(t, db, "c2cp1a-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[0].Name, g.a[1].Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[0])

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	if lane := c2cLaneOf(t, db, drop.Node); lane != g.laneB.ID {
		t.Fatalf("the interior drop is at %q (lane %d), want lane B (%d): A is walled by the swap's own "+
			"later pickup at %s, and B has room (order 266 stood at the mark for the rest of a run)",
			drop.Node, lane, g.laneB.ID, g.a[1].Name)
	}
	if after.WaitIndex < 2 {
		t.Fatalf("the swap is still at G's spot (wait index %d, cause %q)", after.WaitIndex, after.QueueCause)
	}
	for i, s := range steps {
		if s.Action == protocol.ActionPickup && s.Node == g.a[1].Name {
			if i == 0 || steps[i-1].Action != protocol.ActionWait || steps[i-1].WaitKind != WaitKindLane ||
				steps[i-1].WaitLane != g.laneA.ID {
				t.Errorf("the later pickup in lane A (step %d) has no lane-A wait in front of it: the robot "+
					"would drive into A ungated (ruling 6)", i)
			}
		}
	}
	if after.DeliveryNode != press2.Name {
		t.Errorf("delivery_node = %q, want the trip's end %s: a mid-trip choice moves the drop, not the delivery",
			after.DeliveryNode, press2.Name)
	}
	if red := selfBurial(t, db, steps); len(red) != 0 {
		t.Errorf("%v", red)
	}
	if err := d.assertEachWaitGatesItsEntry(steps); err != nil {
		t.Errorf("the released plan no longer holds: %v", err)
	}
}

// TestC2cPin_TheReleaseChoosesAcrossTheGroupNotInsideThePencilledLane: nothing
// is wrong with lane A (its deepest slot A1 is free, reachable, walls nothing,
// and the plan pencilled it), but B holds a bin of the same payload and the
// group's algorithm is like-kind (the default; hasMatch ranks first), so asked
// across G it answers B's mouth. The release answers what the group answers:
// the pencil is paper, not a destination.
func TestC2cPin_TheReleaseChoosesAcrossTheGroupNotInsideThePencilledLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CP1T", 2, 2)
	press, press2 := lineNode(t, db, "C2CP1T-PRESS"), lineNode(t, db, "C2CP1T-PRESS2")
	elsewhere := lineNode(t, db, "C2CP1T-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2CP1T-EMPTY")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, g.b[1].ID, "C2CP1T-SAMEKIND")
	swap := c2cAtSpot(t, db, "c2cp1t-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	if drop.Node != g.b[0].Name {
		t.Fatalf("the interior drop is at %q, want %s: the group's like-kind answer is B (it holds the "+
			"payload), and the release must ask the group, not re-bind inside the pencilled lane",
			drop.Node, g.b[0].Name)
	}
	if after.WaitIndex < 2 {
		t.Errorf("the swap is still at G's spot (wait index %d, cause %q)", after.WaitIndex, after.QueueCause)
	}
	if n := c2cSlotRowsIn(t, db, swap.ID, g.laneA.ID); n != 0 {
		t.Errorf("the swap still holds %d slot row(s) in lane A after its drop was chosen in B: the paper "+
			"moves with the choice (ruling 3: armor on the chosen slot)", n)
	}
}

// TestC2cPin_ADropPlannedOnAFullLaneLandsInASiblingWithNoWait: the drop is
// pencilled at A1; before the release, A's only free slot is walled by an
// unclaimed bin at A's mouth, so a dig would help, and B is empty. "Reachable"
// makes A1 no candidate, and a refused lane is the next candidate, not a wait,
// while the group has one: released into B on this pass, with no queue cause,
// the wait index advanced, and no dig summoned. Heal first holds only for a
// group with no candidate
// (TestWiden_ADigIsSummonedOnlyWhenNoLaneOfTheGroupCanTakeTheDrop).
func TestC2cPin_ADropPlannedOnAFullLaneLandsInASiblingWithNoWait(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CP2", 2, 2)
	press, press2 := lineNode(t, db, "C2CP2-PRESS"), lineNode(t, db, "C2CP2-PRESS2")
	elsewhere := lineNode(t, db, "C2CP2-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2CP2-EMPTY")
	swap := c2cAtSpot(t, db, "c2cp2-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])
	wall := testdb.CreateBinAtNode(t, db, sd.Payload.Code, g.a[0].ID, "C2CP2-WALL")
	if wall.ClaimedBy != nil {
		t.Fatal("fixture: the wall must be UNCLAIMED, or no dig would help and this is P3's arm")
	}

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	var red []string
	if lane := c2cLaneOf(t, db, drop.Node); lane != g.laneB.ID {
		red = append(red, fmt.Sprintf("the interior drop is at %q (lane %d), want lane B (%d): A's only free "+
			"slot is unreachable, so it is not a candidate, and B has room", drop.Node, lane, g.laneB.ID))
	}
	if after.WaitIndex < 2 {
		red = append(red, fmt.Sprintf("the swap is still at G's spot (wait index %d)", after.WaitIndex))
	}
	if after.QueueCause != "" {
		red = append(red, fmt.Sprintf("the swap carries queue cause %q; a drop the group can take never waits",
			after.QueueCause))
	}
	if dig := digParentFor(t, db, g.a[0].Name); dig != nil {
		red = append(red, fmt.Sprintf("a dig (order %d) was summoned out of lane A for a drop its group "+
			"could take elsewhere", dig.ID))
	}
	if n := c2cSlotRowsIn(t, db, swap.ID, g.laneA.ID); n != 0 {
		red = append(red, fmt.Sprintf("the swap still holds %d slot row(s) in lane A", n))
	}
	if len(red) != 0 {
		t.Fatalf("P2: %v", red)
	}
}

// TestC2cPin_ATurnedAwayPassTakesNothing: a gate pass turned away because
// another releaser holds the order's claim at the same wait takes nothing: no
// armor, no stranger's paper, no plan change, no occupancy, no destination, no
// append. The claim is taken before the pass reads anything it would decide on
// (waitClaim). Turned away at the append instead, it had armored a slot and
// moved the plan the other robot was not driving to. The test holds the claim
// itself: the engineer's release, which held it here, now runs this pass.
//
// serial: the package logger (captureDispatchLog), read for the claim's line.
func TestC2cPin_ATurnedAwayPassTakesNothing(t *testing.T) {
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, backend := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CTA", 2, 2)
	press, press2 := lineNode(t, db, "C2CTA-PRESS"), lineNode(t, db, "C2CTA-PRESS2")
	elsewhere := lineNode(t, db, "C2CTA-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2CTA-EMPTY")
	swap := c2cAtSpot(t, db, "c2cta-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])
	logs := captureDispatchLog(t)
	appends := len(backend.ReleaseCalls())

	held := mustClaim(t, d, swap)
	before := releaseBooks(t, db, swap.ID)
	c2cGatePass(d, g)
	during := releaseBooks(t, db, swap.ID)
	held.release()

	after, _ := c2cReload(t, db, swap)
	var red []string
	if n := len(backend.ReleaseCalls()) - appends; n != 0 {
		red = append(red, fmt.Sprintf("the fleet was sent %d appends while another releaser held the wait, want 0", n))
	}
	if after.WaitIndex != swap.WaitIndex {
		red = append(red, fmt.Sprintf("the swap is at wait index %d, want %d: no advance", after.WaitIndex, swap.WaitIndex))
	}
	if turned := fmt.Sprintf("order %d: another releaser holds wait 1", swap.ID); !strings.Contains(logs.String(), turned) {
		red = append(red, "the gate pass was not turned away at its claim (no line saying so)")
	}
	if during != before {
		red = append(red, fmt.Sprintf("the turned-away pass wrote the swap's books:\nbefore %s\nafter  %s", before, during))
	}
	if len(red) != 0 {
		t.Fatalf("a gate pass turned away by another releaser: %v", red)
	}
}

// releaseBooks is what a release can write for an order before its append, as
// one comparable string: its plan and destination, its slot, mouth and
// occupancy rows, and the nodes claimed in its name.
func releaseBooks(t *testing.T, db *store.DB, orderID int64) string {
	t.Helper()
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload the order")
	var b strings.Builder
	fmt.Fprintf(&b, "plan=%s dest=%q rows=[", o.StepsJSON, o.DeliveryNode)
	rows, err := db.DB.Query(`SELECT resource_kind, node_id, state, COALESCE(mode,''), reserved_by FROM reservations
		WHERE order_id=$1 AND resource_kind <> 'bin' ORDER BY resource_kind, node_id, state`, orderID)
	testutil.MustNoErr(t, err, "read the order's rows")
	defer rows.Close()
	for rows.Next() {
		var kind, state, mode, by string
		var node int64
		testutil.MustNoErr(t, rows.Scan(&kind, &node, &state, &mode, &by), "scan a row")
		fmt.Fprintf(&b, " %s@%d/%s/%s/%s", kind, node, state, mode, by)
	}
	testutil.MustNoErr(t, rows.Err(), "walk the rows")
	var claimed string
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COALESCE(string_agg(name, ',' ORDER BY name), '')
		FROM nodes WHERE claimed_by=$1`, orderID).Scan(&claimed), "read the claimed nodes")
	fmt.Fprintf(&b, " ] claimed=%s", claimed)
	return b.String()
}

// A plain store into a group is a group drop; a flat child of a laned group is
// a candidate.

// c2cPlainStore is a station's plain move of the full at press into dest —
// with no origin class given, a demand-side order, so Core, not a person,
// chooses its slot — holding its bin softly, as the scanner leaves it before
// the hand.
func c2cPlainStore(t *testing.T, db *store.DB, uuid, payload string, press, dest *nodes.Node, bin int64,
	originClass string) *orders.Order {
	t.Helper()
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.StationUID = "line-1"
		o.OrderType = OrderTypeMove
		o.SourceIntent = SourceIntentLocal
		o.PayloadCode = payload
		o.SourceNode = press.Name
		o.DeliveryNode = dest.Name
		o.Status = protocol.StatusPending
		o.OriginClass = originClass
	})
	testdb.ReserveBin(t, db, o.ID, bin)
	testdb.HoldCart(t, db, o.ID, bin)
	o, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload "+uuid)
	return o
}

// c2cSlotRow is the order's slot row on slot: its state and its tag ("" for none).
func c2cSlotRow(t *testing.T, db *store.DB, orderID, slotID int64) (state, tag string) {
	t.Helper()
	err := db.DB.QueryRow(`SELECT state, COALESCE(reserved_by, '') FROM reservations
		WHERE order_id = $1 AND node_id = $2 AND resource_kind = 'slot'`, orderID, slotID).Scan(&state, &tag)
	if err != nil {
		return "", ""
	}
	return state, tag
}

// c2cOccupy puts another order's robot inside lane; it returns that order.
func c2cOccupy(t *testing.T, db *store.DB, uuid string, lane, away *nodes.Node) *orders.Order {
	t.Helper()
	occupant := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.DeliveryNode = away.Name
		o.Status = "in_transit"
	})
	if ok, err := reservations.AcquireOccupancy(db.DB, occupant.ID, lane.ID); err != nil || !ok {
		t.Fatalf("fixture: put a robot inside %s: ok=%v err=%v", lane.Name, ok, err)
	}
	return occupant
}

// c2cLastDrop is the plan's last dropoff.
func c2cLastDrop(steps []resolvedStep) (int, resolvedStep) {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Action == protocol.ActionDropoff {
			return i, steps[i]
		}
	}
	return -1, resolvedStep{}
}

// TestC2cPin_APlainStoreIntoAGroupIsAGroupDrop: a plain store into a group is a
// group drop: its plan keeps the group it chose from, its slot is paper until
// the release (the hand does not confirm it), and its release is the group's
// pass. The store is aimed at G; like-kind puts it in A (A holds the payload).
// Then both lanes hold another robot and the store waits at G's spot. B's robot
// leaves and the group's pass releases the store into B, though A, the lane it
// was pencilled in, is still taken.
func TestC2cPin_APlainStoreIntoAGroupIsAGroupDrop(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CPS", 2, 2)
	press, away := lineNode(t, db, "C2CPS-PRESS"), lineNode(t, db, "C2CPS-AWAY")
	full := testdb.CreateBinAtNode(t, db, sd.Payload.Code, press.ID, "C2CPS-FULL")
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, g.a[1].ID, "C2CPS-SAMEKIND")
	order := c2cPlainStore(t, db, "c2cps-store", sd.Payload.Code, press, g.grp, full.ID, "")

	var red []string
	dest := d.ReserveStorageDropoff(order)
	if dest.Refused() || dest.Node.ID != g.a[0].ID {
		t.Fatalf("fixture: acquiring must settle A's mouth %s (like-kind), got %v (%v)",
			g.a[0].Name, dest.Node, dest.Err)
	}
	if _, tag := c2cSlotRow(t, db, order.ID, g.a[0].ID); tag != reservations.GroupRoomTag {
		red = append(red, fmt.Sprintf("the store's row on %s is tagged %q, want %q: the plain path keeps the "+
			"group it chose from, and its hold is the group's paper (ruling 2)",
			g.a[0].Name, tag, reservations.GroupRoomTag))
	}

	c2cOccupy(t, db, "c2cps-in-a", g.laneA, away)
	inB := c2cOccupy(t, db, "c2cps-in-b", g.laneB, away)
	order, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the store")
	_, err = d.DispatchHand(order, full.ID, press, dest.Node)
	testutil.MustNoErr(t, err, "dispatch the store")
	waiting, steps := c2cReload(t, db, order)
	if !IsGateStaged(waiting) {
		t.Fatalf("fixture: with both lanes taken the store must wait at G's spot, got %s wait index %d cause %q",
			waiting.Status, waiting.WaitIndex, waiting.QueueCause)
	}
	if _, drop := c2cLastDrop(steps); drop.Group != g.grp.Name {
		red = append(red, fmt.Sprintf("the store's drop carries group %q, want %q: the plan keeps the group it "+
			"chose from, so the release asks it", drop.Group, g.grp.Name))
	}
	if state, _ := c2cSlotRow(t, db, order.ID, g.a[0].ID); state != string(reservations.StatePending) {
		red = append(red, fmt.Sprintf("the store's row on %s is %q at the spot, want pending: a group drop's "+
			"slot stays paper until its release (rulings 2 and 3)", g.a[0].Name, state))
	}
	if n, nErr := db.GetNode(g.a[0].ID); nErr == nil && n.ClaimedBy != nil {
		red = append(red, fmt.Sprintf("%s is claimed by order %d while the store waits at the spot",
			g.a[0].Name, *n.ClaimedBy))
	}

	testutil.MustNoErr(t, reservations.ReleaseOccupancy(db.DB, inB.ID, g.laneB.ID), "B's robot leaves")
	d.EvaluateGroupReleases(g.grp.ID)

	after, steps := c2cReload(t, db, order)
	_, drop := c2cLastDrop(steps)
	if drop.Node != g.b[1].Name || after.WaitIndex < 1 {
		red = append(red, fmt.Sprintf("after B's robot left, the store's drop is %q at wait index %d (cause %q), "+
			"want it released into %s: A is taken, B has room, and the group's pass asks every lane",
			drop.Node, after.WaitIndex, after.QueueCause, g.b[1].Name))
	}
	if len(red) != 0 {
		t.Fatalf("a plain store into a group: %v", red)
	}
	if after.DeliveryNode != g.b[1].Name {
		t.Errorf("delivery_node = %q, want %s (the store's drop is its last)", after.DeliveryNode, g.b[1].Name)
	}
	if n := c2cSlotRowsIn(t, db, order.ID, g.laneA.ID); n != 0 {
		t.Errorf("the store still holds %d slot row(s) in lane A: its paper moves with the choice", n)
	}
}

// TestC2cPin_APersonNamedPlainStoreStaysInItsLane is the control: a slot a
// person named (a no-demand order naming the slot) is lane-scoped. A is taken
// and B is empty; the person's store waits in A, its slot confirmed at
// dispatch.
func TestC2cPin_APersonNamedPlainStoreStaysInItsLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CPN", 2, 2)
	press, away := lineNode(t, db, "C2CPN-PRESS"), lineNode(t, db, "C2CPN-AWAY")
	full := testdb.CreateBinAtNode(t, db, sd.Payload.Code, press.ID, "C2CPN-FULL")
	order := c2cPlainStore(t, db, "c2cpn-store", sd.Payload.Code, press, g.a[1], full.ID, protocol.OriginClassNoDemand)

	dest := d.ReserveStorageDropoff(order)
	if dest.Refused() || dest.Node.ID != g.a[1].ID {
		t.Fatalf("fixture: the named slot %s must be reserved, got %v (%v)", g.a[1].Name, dest.Node, dest.Err)
	}
	c2cOccupy(t, db, "c2cpn-in-a", g.laneA, away)
	_, err := d.DispatchHand(order, full.ID, press, dest.Node)
	testutil.MustNoErr(t, err, "dispatch the person's store")
	d.EvaluateGroupReleases(g.grp.ID)

	after, steps := c2cReload(t, db, order)
	_, drop := c2cLastDrop(steps)
	if drop.Node != g.a[1].Name || !IsGateStaged(after) || after.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("the person's store is at %q (staged=%v, cause %q), want it waiting for %s in lane A: a slot "+
			"a person named is not re-chosen", drop.Node, IsGateStaged(after), after.QueueCause, g.a[1].Name)
	}
	if drop.Group != "" {
		t.Errorf("the person's drop carries group %q: a named slot has none", drop.Group)
	}
	if state, _ := c2cSlotRow(t, db, order.ID, g.a[1].ID); state != string(reservations.StateConfirmed) {
		t.Errorf("the person's slot row is %q, want confirmed at dispatch (unchanged)", state)
	}
}

// TestC2cPin_AFlatChildOfALanedGroupIsACandidateAtRelease: the chooser
// considers every child of the group. G has lanes A and B and one flat child
// F; the swap waits at G's spot pencilled in A; A holds another robot, B is
// full, F is free. The release takes F.
func TestC2cPin_AFlatChildOfALanedGroupIsACandidateAtRelease(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2CFC", 2, 2)
	flat := &nodes.Node{Name: "C2CFC-F", Enabled: true, ParentID: &g.grp.ID}
	testutil.MustNoErr(t, db.CreateNode(flat), "create the group's flat child")
	press, press2 := lineNode(t, db, "C2CFC-PRESS"), lineNode(t, db, "C2CFC-PRESS2")
	elsewhere, away := lineNode(t, db, "C2CFC-EMPTYSRC"), lineNode(t, db, "C2CFC-AWAY")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2CFC-EMPTY")
	fillLaneSlots(t, db, sd.Payload.Code, "C2CFC-B", g.b...)
	c2cOccupy(t, db, "c2cfc-in-a", g.laneA, away)
	swap := c2cAtSpot(t, db, "c2cfc-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	if drop.Node != flat.Name || after.WaitIndex < 2 {
		t.Fatalf("the interior drop is at %q at wait index %d (cause %q), want it released onto the group's "+
			"flat child %s: A is taken, B is full, and the chooser considers every child of the group",
			drop.Node, after.WaitIndex, after.QueueCause, flat.Name)
	}
	if state, _ := c2cSlotRow(t, db, swap.ID, flat.ID); state != string(reservations.StateConfirmed) {
		t.Errorf("the swap's row on %s is %q, want confirmed: the release takes the chosen child as armor",
			flat.Name, state)
	}
	for _, lane := range []*nodes.Node{g.laneA, g.laneB} {
		if occ, err := reservations.OccupantsOf(db.DB, lane.ID); err == nil && slices.Contains(occ, swap.ID) {
			t.Errorf("the swap occupies %s: a drop onto a flat child enters no lane", lane.Name)
		}
	}
	if err := d.assertEachWaitGatesItsEntry(steps); err != nil {
		t.Errorf("the released plan no longer holds: %v", err)
	}
}

// TestC2cPin_ARefusedOccupancyAtTheAppendGivesTheSlotBack: lane occupancy is
// taken at the tail append, not in the release transaction, so the append can
// be refused after the release took the chosen slot as armor. The order does
// not strand: it is back at G's spot with a cause, holding its slot as paper
// again (no hard claim, its row pending), and the next pass releases it. The
// refusal is real: a trigger on this test's database refuses the swap's
// occupancy row.
//
// Scar: the release's armor once stayed after a refused append, a claimed and
// confirmed slot no robot was driving to, until a pass re-chose the same slot.
func TestC2cPin_ARefusedOccupancyAtTheAppendGivesTheSlotBack(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, backend := newTestDispatcherWithResolver(t, db)
	g := c2cTwoLaneGroup(t, db, "C2COC", 2, 2)
	press, press2 := lineNode(t, db, "C2COC-PRESS"), lineNode(t, db, "C2COC-PRESS2")
	elsewhere := lineNode(t, db, "C2COC-EMPTYSRC")
	testdb.CreateBinAtNode(t, db, "", elsewhere.ID, "C2COC-EMPTY")
	swap := c2cAtSpot(t, db, "c2coc-swap", sd.Payload.Code, 0,
		c2cSwapPlan(g, press.Name, g.a[1].Name, elsewhere.Name, press2.Name, true))
	c2cPaper(t, db, swap.ID, g.a[1])

	_, err := db.Exec(fmt.Sprintf(`CREATE FUNCTION c2c_refuse_occupancy_%[1]d() RETURNS trigger AS $$
		BEGIN
		  IF NEW.resource_kind = 'occupancy' AND NEW.order_id = %[1]d THEN
		    RAISE EXCEPTION 'test: the lane refuses order %[1]d''s occupancy';
		  END IF;
		  RETURN NEW;
		END $$ LANGUAGE plpgsql`, swap.ID))
	testutil.MustNoErr(t, err, "create the refusal")
	_, err = db.Exec(fmt.Sprintf(`CREATE TRIGGER c2c_refuse_occupancy_%[1]d BEFORE INSERT ON reservations
		FOR EACH ROW EXECUTE FUNCTION c2c_refuse_occupancy_%[1]d()`, swap.ID))
	testutil.MustNoErr(t, err, "install the refusal")
	appends := len(backend.ReleaseCalls())

	c2cGatePass(d, g)

	after, steps := c2cReload(t, db, swap)
	_, drop := c2cInteriorDrop(steps)
	var red []string
	if !IsGateStaged(after) || after.WaitIndex != 1 {
		red = append(red, fmt.Sprintf("the swap is %s at wait index %d, want it still at G's spot: its append "+
			"was refused", after.Status, after.WaitIndex))
	}
	if after.QueueCause == "" {
		red = append(red, "the swap waits with no cause: a refused append is a wait, and the row says why")
	}
	if n := len(backend.ReleaseCalls()) - appends; n != 0 {
		red = append(red, fmt.Sprintf("%d append(s) reached the fleet after the occupancy was refused", n))
	}
	slot, err := db.GetNodeByDotName(drop.Node)
	testutil.MustNoErr(t, err, "read the chosen slot")
	if slot.ClaimedBy != nil {
		red = append(red, fmt.Sprintf("%s is still claimed by order %d after the refused append: the release's "+
			"armor must be given back", slot.Name, *slot.ClaimedBy))
	}
	if state, tag := c2cSlotRow(t, db, swap.ID, slot.ID); state != string(reservations.StatePending) ||
		tag != reservations.GroupRoomTag {
		red = append(red, fmt.Sprintf("the swap's row on %s is %q/%q, want pending/%s: back to the paper it "+
			"held before the release", slot.Name, state, tag, reservations.GroupRoomTag))
	}
	if len(red) != 0 {
		t.Fatalf("a refused occupancy at the append: %v", red)
	}

	_, err = db.Exec(fmt.Sprintf(`DROP TRIGGER c2c_refuse_occupancy_%d ON reservations`, swap.ID))
	testutil.MustNoErr(t, err, "lift the refusal")
	c2cGatePass(d, g)
	if again, _ := c2cReload(t, db, swap); again.WaitIndex < 2 {
		t.Fatalf("with the refusal lifted the swap is still at wait index %d (cause %q): the next pass must "+
			"release it", again.WaitIndex, again.QueueCause)
	}
}
