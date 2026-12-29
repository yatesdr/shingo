//go:build docker

package engine

import (
	"fmt"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The parked order's named releaser: a plain order that waits on a lane another
// robot is inside is un-parked by the lane-clearing event, not the 60 s sweep
// (StartPeriodicSweep), which would hold every waiting order up to a minute on
// a lane already free. Whether it parks is the dispatch package's to show; the
// assertion window here is seconds against that 60 s backstop, so a pass is
// the subscription's and not the ticker's.

// laneWithTwoSlots builds an NGRP + LANE + two depth-ordered slots, with the
// group marked.
func laneWithTwoSlots(t *testing.T, db *store.DB, name string) (laneID int64, slots []*nodes.Node) {
	t.Helper()
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE type")
	grp := &nodes.Node{Name: name + "-GRP", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	testdb.MarkGroup(t, db, grp.ID)
	lane := &nodes.Node{Name: name + "-LANE", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	d0, d1 := 0, 1
	s0 := &nodes.Node{Name: name + "-S0", Enabled: true, ParentID: &lane.ID, Depth: &d0}
	testutil.MustNoErr(t, db.CreateNode(s0), "create slot 0")
	s1 := &nodes.Node{Name: name + "-S1", Enabled: true, ParentID: &lane.ID, Depth: &d1}
	testutil.MustNoErr(t, db.CreateNode(s1), "create slot 1")
	return lane.ID, []*nodes.Node{s0, s1}
}

// TestUnification_LaneClearingEventRedrivesAParkedPlainOrder: a retrieve whose
// only source bin sits in a lane another order is inside is held at the lane's
// mark. The occupant then goes terminal, which releases its occupancy in the
// same transaction as the status write (reservations.ReleaseByOrder), and the
// terminal event re-drives the scanner.
//
// MUTATION (verified): remove EventOrderCancelled from the triggerFulfillment
// subscriptions in wiring.go. The order stays parked and this test times out;
// the sweep would take it 60 seconds later.
func TestUnification_LaneClearingEventRedrivesAParkedPlainOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	laneID, slots := laneWithTwoSlots(t, db, "REDRIVE")

	// The ONLY bin of this payload, in the lane's mouth slot — so the finder has
	// no other source and the order's path must run through this lane.
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, slots[0].ID, "REDRIVE-BIN")

	// Somebody is inside the lane, `dispatched`: out of the scanner's acquiring
	// set, so it does not fail on its own account, and still terminalizable
	// below. Its route ends in the lane, as an occupant's does: the terminal
	// event finds the lane through it (LaneIDsForOrder).
	occupant := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "redrive-occupant"
		o.DeliveryNode = slots[1].Name
	}, testdb.FleetHas("sg-redrive-occupant"))
	if _, err := reservations.AcquireOccupancy(db.DB, occupant.ID, laneID); err != nil {
		t.Fatalf("acquire occupancy: %v", err)
	}

	eng := newTestEngine(t, db, simulator.New())
	d := eng.Dispatcher()

	// The intake door acquires the order synchronously, so by the time this
	// returns the order has already been offered its lane once.
	d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID:    "redrive-1",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name,
		Quantity:     1,
	})

	// PRECONDITION, and the whole test rests on it: the order must genuinely be
	// held at the lane. Every lane is marked, so it is sent to the mark and the
	// gate holds it there. If it went in, the release below proves nothing.
	parked, err := db.GetOrderByUUID("redrive-1")
	if err != nil || parked == nil {
		t.Fatalf("reload parked order: %v", err)
	}
	if !dispatch.IsGateStaged(parked) {
		t.Fatalf("the order went into a lane another order occupies (status %s, wait index %d) — the "+
			"gate is not reaching this path, and the rest of this test is vacuous", parked.Status, parked.WaitIndex)
	}
	if parked.QueueCause != string(dispatch.CauseLaneOccupied) {
		t.Fatalf("queue_cause = %q, want %q — the park must say WHY on the row, or an operator "+
			"looking at a stalled order sees a blank", parked.QueueCause, dispatch.CauseLaneOccupied)
	}

	// ── The lane clears ───────────────────────────────────────────────────
	// Terminalizing releases the occupancy row in the same transaction as the
	// status write; the event is what tells the scanner to look again.
	if _, err := db.TerminalizeOrder(occupant.ID, protocol.StatusCancelled, "test: occupant leaves"); err != nil {
		t.Fatalf("terminalize occupant: %v", err)
	}
	if occ, err := reservations.OccupantsOf(db.DB, laneID); err != nil || len(occ) != 0 {
		t.Fatalf("fixture: lane still occupied by %v (err %v) — TerminalizeOrder should have "+
			"released the row in its own transaction", occ, err)
	}
	eng.Events.Emit(Event{Type: EventOrderCancelled, Payload: OrderCancelledEvent{
		OrderID:  occupant.ID,
		EdgeUUID: occupant.EdgeUUID,
	}})

	// Seconds, against a 60s sweep: this is the event's doing.
	waitUntilOffTheMark(t, db, "redrive-1", 10*time.Second)

	// End-of-scenario ledger sweep (testdb.AssertNoOrphanedHolds): beyond this
	// lane and occupant, the cancelled occupant and anything else that went
	// terminal on the way left no hold anywhere, which checks every release path
	// the scenario runs through.
	testdb.AssertNoOrphanedHolds(t, db)
}

// TestUnification_TheLiftLetsTheWaitingSecondPullIn: two empty pulls on a
// lane of two carts, both sent at once, the second for the cart behind (in
// turn) and waiting at the spot. The fleet reports the first pull's pickup
// done and nothing else happens; the second is let in within seconds, against
// the 60 s sweep. Under a shared source hold the finder wait the old pin built
// no longer arises; the lift's waker is the gate's pass (the occupancy half:
// TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops).
// MUTATION (verified): drop both the pickout (EventBinEnteredTransit) and the
// block-completed pass in wireLaneGateHandlers: this times out. Either alone
// wakes it.
func TestUnification_TheLiftLetsTheWaitingSecondPullIn(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	_, slots := laneWithTwoSlots(t, db, "LIFTWAKE")
	for i, s := range slots {
		landAt(t, db, sd.BinType.ID, s.ID, fmt.Sprintf("LIFTWAKE-CART-%d", i))
	}
	// One line position per pull, so the dropoff capacity gate parks neither.
	dests := make([]string, 2)
	for i := range dests {
		at := &nodes.Node{Name: fmt.Sprintf("LIFTWAKE-LINE-%d", i), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(at), "create "+at.Name)
		dests[i] = at.Name
	}

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	pullEmpty(eng, "liftwake-1", "LIFTWAKE-GRP", dests[0])
	pullEmpty(eng, "liftwake-2", "LIFTWAKE-GRP", dests[1])

	first := testdb.RequireOrder(t, db, "liftwake-1")
	if first.VendorOrderID == "" || first.SourceNode != slots[0].Name {
		t.Fatalf("the first pull was not sent for the mouth cart (status %s, source %q, cause %q)",
			first.Status, first.SourceNode, first.QueueCause)
	}
	// PRECONDITION: the second pull is sent for the cart behind and waits at the
	// spot, with the first in the lane.
	second := testdb.RequireOrder(t, db, "liftwake-2")
	if second.VendorOrderID == "" || !dispatch.IsGateStaged(second) || second.SourceNode != slots[1].Name {
		t.Fatalf("the second pull is %s with vendor %q, staged=%v, source %q, cause %q; want it sent for %s "+
			"and waiting at the spot, and the rest of this test is vacuous", second.Status,
			second.VendorOrderID, dispatch.IsGateStaged(second), second.SourceNode, second.QueueCause, slots[1].Name)
	}

	liftFrontCart(t, sim, first)

	// Seconds, against a 60 s sweep: this is the lift's doing.
	waitUntilOffTheMark(t, db, "liftwake-2", 10*time.Second)
}

// waitUntilOffTheMark polls until the order is no longer held at a lane's mark,
// bounded well under the 60s periodic sweep so a release cannot be the sweep's.
func waitUntilOffTheMark(t *testing.T, db *store.DB, uuid string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if o, err := db.GetOrderByUUID(uuid); err == nil && o != nil && !dispatch.IsGateStaged(o) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("order %s was not released from the mark within %s", uuid, within)
}

// waitUntilSent polls until the order has left the acquiring set with a vendor
// order (dispatched, or already in_transit once the gate appended), bounded well
// under the 60s periodic sweep so it cannot be the sweep's doing.
func waitUntilSent(t *testing.T, db *store.DB, uuid string, within time.Duration) *orders.Order {
	t.Helper()
	deadline := time.Now().Add(within)
	var last protocol.Status
	for time.Now().Before(deadline) {
		if o, err := db.GetOrderByUUID(uuid); err == nil && o != nil {
			last = o.Status
			if o.VendorOrderID != "" && !protocol.IsAcquiring(o.Status) {
				return o
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("order %s was not sent within %s (last status %s)", uuid, within, last)
	return nil
}
