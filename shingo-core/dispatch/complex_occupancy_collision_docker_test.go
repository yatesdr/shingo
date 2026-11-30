//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// complex_occupancy_collision_docker_test.go — the pair, proved from the fleet's
// record (orders carrying a vendor order id, written by the handover) rather than
// from the occupancy rows under test: the defect was a missing row, and rows
// agreeing with themselves was never in question. What is asserted is that Core
// did not commit a second robot to a lane that had one; where a robot physically
// goes is the vendor's.
//
// The tests share one database and do not run in parallel: each builds two orders
// contending for one corridor, and SetupStandardData's shared STORAGE-A1 lets a
// parallel test's allocator reserve another's bin (ErrReservationConflict).

// committedInLane counts the orders the fleet is currently executing whose
// source or destination lies in this lane — the fleet's record of committed
// robots, deliberately NOT reservations. An order held at the lane's mark is not
// committed into it: its route stops at the waiting spot until the gate appends
// the rest.
func committedInLane(t *testing.T, db *store.DB, laneID int64) []int64 {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT DISTINCT o.id
		FROM orders o
		JOIN nodes s ON s.name IN (o.source_node, o.delivery_node)
		WHERE s.parent_id = $1
		  AND o.vendor_order_id <> ''
		  AND NOT (o.status = ANY($2))
		ORDER BY o.id`, laneID, terminalStatusArray())
	if err != nil {
		t.Fatalf("count committed orders in lane %d: %v", laneID, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, id)
	}
	inside := out[:0]
	for _, id := range out {
		if o, err := db.GetOrder(id); err == nil && o != nil && IsGateStaged(o) {
			continue
		}
		inside = append(inside, id)
	}
	return inside
}

func terminalStatusArray() []string {
	var out []string
	for _, s := range protocol.AllStatuses() {
		if protocol.IsTerminal(s) {
			out = append(out, string(s))
		}
	}
	return out
}

// TestCollision_PlainStoreIsRefusedFromACorridorAComplexOrderOccupies pins the
// direction the defect broke: a complex order executing in a corridor leaves its
// occupancy, so a plain store's admission does not find the lane empty.
//
// MUTATION: drop the entering nodes from complex_dispatch.go's commitToFleet
// call: two committed orders in one lane, the collision itself.
func TestCollision_PlainStoreIsRefusedFromACorridorAComplexOrderOccupies(t *testing.T) {
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	laneID, mouth := seamLane(t, db, "COLL-A")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// The complex order goes in first and is executing.
	testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "COLL-A-CPLX-BIN")
	cplx := &orders.Order{
		EdgeUUID: "coll-a-complex", StationUID: "line-1", OrderType: OrderTypeComplex,
		Status: StatusQueued, Quantity: 1, PayloadCode: bp.Code,
		SourceNode: srcNode.Name, DeliveryNode: mouth.Name, ProcessNode: srcNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + srcNode.Name + `"},` +
			`{"action":"dropoff","node":"` + mouth.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(cplx), "create the complex order")
	cplxRaw, err := db.GetOrder(cplx.ID)
	cplx = testutil.Must(t, cplxRaw, err, "db.GetOrder(cplx.ID)")
	testutil.MustNoErr(t, d.DispatchPreparedComplex(cplx), "the complex order dispatches")

	if got := committedInLane(t, db, laneID); len(got) != 1 {
		t.Fatalf("after the complex dispatch the lane has %v committed — the fixture needs exactly "+
			"one before the second order is tried", got)
	}

	// Now a plain store wants the same corridor.
	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "COLL-A-PLAIN-BIN")
	plain := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "coll-a-plain"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = mouth.Name
		o.Status = StatusPending
	})
	testdb.ReserveBin(t, db, plain.ID, bin.ID) // the soft hold the pointer is stamped with
	testdb.HoldCart(t, db, plain.ID, bin.ID)
	plainRaw, err := db.GetOrder(plain.ID)
	plain = testutil.Must(t, plainRaw, err, "db.GetOrder(plain.ID)")

	// Every lane is marked: the plain store is sent to the mark and held there
	// by the gate's valve, which reads the complex order's occupancy.
	held := heldAtTheMark(t, d, db, plain, srcNode, mouth)
	if got := committedInLane(t, db, laneID); len(got) != 1 {
		t.Fatalf("committed orders in the corridor: %v, want only the complex order %d. "+
			"The ledger said the lane was empty because the complex arm never wrote its page, so the "+
			"entry was lawful and two robots went into one single-file lane.", got, cplx.ID)
	}
	if held.QueueCause != string(CauseLaneOccupied) {
		t.Errorf("held with cause %q, want %q — the operator sentence has to say a robot is in "+
			"the lane, not something vaguer", held.QueueCause, CauseLaneOccupied)
	}
}

// TestCollision_ComplexIsRefusedFromACorridorAPlainStoreOccupies pins the other
// direction: a complex order asks admission about a corridor a plain store
// occupies. The pair lives in one file, so a break of either half fails beside
// the other.
func TestCollision_ComplexIsRefusedFromACorridorAPlainStoreOccupies(t *testing.T) {
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	laneID, mouth := seamLane(t, db, "COLL-B")
	// The valve is a release and asks the chooser, which places a store at its
	// lane's deepest reachable slot. Both orders aim at that one, so the plain
	// store keeps it and the complex order meets it in flight.
	deepest, sErr := db.GetNodeByDotName("COLL-B-S1")
	mouth = testutil.Must(t, deepest, sErr, "the lane's deepest slot")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "COLL-B-PLAIN-BIN")
	plain := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "coll-b-plain"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = mouth.Name
		o.Status = StatusPending
	})
	testdb.HoldCart(t, db, plain.ID, bin.ID)
	// And hold it, as dispatch's claim leaves a store it sends: the dropoff count
	// reads the bins an order holds, not its status.
	testdb.ClaimBinForTest(t, db, bin.ID, plain.ID)
	plainRaw, err := db.GetOrder(plain.ID)
	plain = testutil.Must(t, plainRaw, err, "db.GetOrder(plain.ID)")
	_, dErr := d.DispatchDirect(plain, srcNode, mouth)
	testutil.MustNoErr(t, dErr, "the plain store dispatches")

	testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "COLL-B-CPLX-BIN")
	cplx := &orders.Order{
		EdgeUUID: "coll-b-complex", StationUID: "line-1", OrderType: OrderTypeComplex,
		Status: StatusQueued, Quantity: 1, PayloadCode: bp.Code,
		SourceNode: srcNode.Name, DeliveryNode: mouth.Name, ProcessNode: srcNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + srcNode.Name + `"},` +
			`{"action":"dropoff","node":"` + mouth.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(cplx), "create the complex order")
	cplxRaw, err := db.GetOrder(cplx.ID)
	cplx = testutil.Must(t, cplxRaw, err, "db.GetOrder(cplx.ID)")
	_ = d.DispatchPreparedComplex(cplx)

	if got := committedInLane(t, db, laneID); len(got) != 1 || got[0] != plain.ID {
		t.Fatalf("committed orders in the corridor = %v, want only the plain store (%d) — the "+
			"complex order was let into a lane a robot is already in", got, plain.ID)
	}
	after, err := db.GetOrder(cplx.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(cplx.ID)")
	if protocol.IsTerminal(after.Status) {
		t.Errorf("the complex order is %q — a busy lane is congestion, so it waits rather than "+
			"dying of it", after.Status)
	}

	// A genuine slot refusal keeps its slot code: this order is stopped at the
	// dropoff-capacity gate before the lane is asked. The plain store is
	// dispatched and inbound, so the cause is CheckDropoffCapacity's in-flight
	// arm (dropoff-inflight), not dropoff-occupied: "an order is on its way" has
	// a different releaser from "a bin is sitting there".
	if after.QueueCause != string(CauseDropoffInflight) {
		t.Fatalf("queue_cause = %q, want %q — this fixture is refused at the capacity gate by the "+
			"IN-FLIGHT arm (the plain store is en route to this node, nothing is parked on it), "+
			"and the assertion below is about what a SLOT refusal is filed as",
			after.QueueCause, CauseDropoffInflight)
	}
	if after.QueueCode != string(protocol.QueueWaitingForSlot) {
		t.Errorf("queue_code = %q, want %q. A full destination IS a missing slot; only the lane "+
			"family moved to QueueStorageRearranging.", after.QueueCode, protocol.QueueWaitingForSlot)
	}
}

// TestSeamGuard_UnderDeclaringALaneRefusesTheDispatch pins the invariant where it
// is created: at the seam the blocks are the instruction and the declaration sits
// beside them, so the comparison is exact and an arm that under-declares does not
// dispatch. soakstat's checkPhantomEntrants finds the same fault after the fact,
// guessing the robot's place from the order's endpoint columns. The direct call
// is deliberate: this is the seam's contract with its callers, and the collision
// pair covers the arms.
func TestSeamGuard_UnderDeclaringALaneRefusesTheDispatch(t *testing.T) {
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	_, mouth := seamLane(t, db, "SEAMGUARD")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "SEAMGUARD-BIN")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "seamguard"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = mouth.Name
		o.Status = StatusPending
	})
	testdb.ReserveBin(t, db, order.ID, bin.ID) // the soft hold the pointer is stamped with
	testdb.HoldCart(t, db, order.ID, bin.ID)
	orderRaw, err := db.GetOrder(order.ID)
	order = testutil.Must(t, orderRaw, err, "db.GetOrder(order.ID)")

	// The blocks enter the lane; the declaration does not mention it.
	req := fleet.CreateOrderRequest{
		OrderID:    mintVendorOrderID(order.ID),
		ExternalID: order.EdgeUUID,
		Blocks: []fleet.OrderBlock{
			{BlockID: "1", Location: srcNode.Name},
			{BlockID: "2", Location: mouth.Name},
		},
	}
	err = d.commitToFleet(order, req, "test", Hand{}) // no entering nodes — the bug, in one argument

	if err == nil {
		t.Fatalf("the seam accepted a dispatch into lane %s that declared no lane. That order would "+
			"execute holding no occupancy row, and the next entrant would be admitted into the "+
			"corridor lawfully.", mouth.Name)
	}
	sent, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(order.ID)")
	if sent.VendorOrderID != "" {
		t.Errorf("a refused commit still reached the fleet as %q — the guard has to run BEFORE the "+
			"handover or it is a report rather than a guard", sent.VendorOrderID)
	}
	if got := occupants(t, db, mouthLaneOf(t, db, mouth)); len(got) != 0 {
		t.Errorf("occupants after a refused commit = %v, want none — nothing was sent, so any row "+
			"left behind wedges the lane with nothing alive to clear it", got)
	}
}

// mouthLaneOf resolves the lane a slot belongs to.
func mouthLaneOf(t *testing.T, db *store.DB, slot *nodes.Node) int64 {
	t.Helper()
	lane, err := db.LaneForNode(slot.ID)
	if err != nil || lane == nil {
		t.Fatalf("resolve lane for %s: %v", slot.Name, err)
	}
	return lane.ID
}

// TestSeamGuard_ASyntheticDestinationNeverReachesTheFleet pins that no create
// naming a synthetic node reaches the fleet by any route: a synthetic node names
// a set of positions, so SEER answers 50001 and the order dies holding a name
// nothing resolves. The guard is at the seam (SyntheticLocation, in
// commitToFleet's path) rather than in a resolver, because several arms and
// entry points reach commitToFleet. Asserted on the fleet record, not the error:
// a guard that errors after the create is a report.
func TestSeamGuard_ASyntheticDestinationNeverReachesTheFleet(t *testing.T) {
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// A node group named as the destination.
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP node type")
	grp := &nodes.Node{Name: "SYNGUARD-GROUP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create the group")

	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "SYNGUARD-BIN")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "synguard"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = grp.Name // the group name, as intake leaves it
		o.Status = StatusPending
	})
	testdb.ReserveBin(t, db, order.ID, bin.ID) // the soft hold the pointer is stamped with
	testdb.HoldCart(t, db, order.ID, bin.ID)
	orderRaw, err := db.GetOrder(order.ID)
	order = testutil.Must(t, orderRaw, err, "db.GetOrder(order.ID)")

	req := fleet.CreateOrderRequest{
		OrderID:    mintVendorOrderID(order.ID),
		ExternalID: order.EdgeUUID,
		Blocks: []fleet.OrderBlock{
			{BlockID: "1", Location: srcNode.Name},
			{BlockID: "2", Location: grp.Name},
		},
	}
	err = d.commitToFleet(order, req, "test", Hand{}, srcNode, grp)

	if err == nil {
		t.Fatalf("the seam accepted a dispatch to %s, a synthetic group and not a position any robot "+
			"can drive to — the fleet rejects that create and the order dies.", grp.Name)
	}
	if !IsSyntheticLocation(err) {
		t.Errorf("refusal did not classify as IsSyntheticLocation: %v\nThe callers pick their queue "+
			"reason from this; unclassified, the row reads fleet_unavailable and blames a robot "+
			"system that is not down.", err)
	}
	sent, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(order.ID)")
	if sent.VendorOrderID != "" {
		t.Errorf("a refused commit still reached the fleet as %q — the guard has to run BEFORE the "+
			"handover or it is a report rather than a guard", sent.VendorOrderID)
	}
}

// TestSeamGuard_AConcreteDestinationIsUntouched is the control. The predicate
// keys on IsSynthetic, which covers LANE as well as NGRP, and it sits in the
// last walk before the fleet — too wide there stops ordinary plant traffic.
//
// Deliberately narrow: it asserts the guard did not fire, not that the commit
// succeeded. Other arms refuse for their own reasons and have their own tests.
func TestSeamGuard_AConcreteDestinationIsUntouched(t *testing.T) {
	db := testDBShared(t)
	srcNode, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "SYNGUARD-OK-BIN")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "synguard-ok"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = lineNode.Name
		o.Status = StatusPending
	})
	testdb.ReserveBin(t, db, order.ID, bin.ID) // the soft hold the pointer is stamped with
	testdb.HoldCart(t, db, order.ID, bin.ID)
	orderRaw, err := db.GetOrder(order.ID)
	order = testutil.Must(t, orderRaw, err, "db.GetOrder(order.ID)")

	req := fleet.CreateOrderRequest{
		OrderID:    mintVendorOrderID(order.ID),
		ExternalID: order.EdgeUUID,
		Blocks: []fleet.OrderBlock{
			{BlockID: "1", Location: srcNode.Name},
			{BlockID: "2", Location: lineNode.Name},
		},
	}
	err = d.commitToFleet(order, req, "test", Hand{}, srcNode, lineNode)

	if IsSyntheticLocation(err) {
		t.Fatalf("the guard refused %s, a concrete node, as synthetic: %v\nThe predicate is too wide "+
			"— at this seam that stops ordinary plant traffic.", lineNode.Name, err)
	}
}
