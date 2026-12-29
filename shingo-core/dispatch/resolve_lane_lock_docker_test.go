//go:build docker

package dispatch

import (
	"errors"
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

// resolve_lane_lock_docker_test.go — the source-lane hold at resolve. An order
// that resolves onto a bin in a lane holds that lane outbound until the bin
// leaves by its mover, shared with the lane's other pulls and refusing a dig
// (several pulls from one lane are sent together). A bin still
// cannot be placed in front of a target a demand has resolved onto: the burial
// guard over the demand's claim keeps every put-away out of the slots in front
// of it, so nothing is paid to dig out what was just put in.

// TestResolveLock_APutAwayIsKeptOutOfAPulledLaneByTheBurialGuard pins that a
// put-away is still excluded from a lane a demand has resolved onto: the
// demand, sent through the hand as the scanner sends it, holds the
// lane outbound and locks nothing, and every slot in front of its cart is
// refused to a store by the burial guard over its claim (helpers.ComingForBinSQL
// in the store slot read the group resolver asks). A wait, not a wall: once
// the cart has left the lane, the slot is the store's.
//
// MUTATION (verified): FindStoreSlotInLaneExcluding passing guard=false to
// findStoreSlot: the store slot read gives the mouth slot in front of the cart.
func TestResolveLock_APutAwayIsKeptOutOfAPulledLaneByTheBurialGuard(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, mouth := gatedLane(t, db, "RLOCK-CHURN", "")
	deep, err := db.GetNodeByDotName("RLOCK-CHURN-S1")
	if err != nil || deep == nil {
		t.Fatalf("read RLOCK-CHURN-S1: %v", err)
	}
	line := lineNode(t, db, "RLOCK-CHURN-LINE")
	bp := &payloads.Payload{Code: "RLOCK-CHURN-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")
	cart := createTestBinAtNode(t, db, bp.Code, deep.ID, "RLOCK-CHURN-CART")

	// A demand resolves onto the deep cart, sent through the hand: soft-held
	// cart, then DispatchHand, which takes the bin's claim and the source hold
	// in one transaction and asks the fleet.
	pull := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "rlock-churn-pull"
		o.PayloadCode = bp.Code
		o.SourceNode = deep.Name
		o.DeliveryNode = line.Name
		o.Status = StatusPending
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, pull.ID), "soft-hold the cart")
	testdb.HoldCart(t, db, pull.ID, cart.ID)
	pull, err = db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the pull")
	if _, err := d.DispatchHand(pull, cart.ID, deep, line); err != nil {
		t.Fatalf("the pull was not sent: %v", err)
	}
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	if err != nil || len(rows) != 1 || rows[0].OrderID != pull.ID || rows[0].Mode != reservations.ModeOutbound {
		t.Fatalf("lane %d holds %+v (%v), want the pull %d's one outbound source hold", laneID, rows, err, pull.ID)
	}
	if d.laneLock.IsLocked(laneID) {
		t.Fatal("the pull locked its lane: a pull's source hold is shared with the lane's other pulls")
	}

	// THE PUT-AWAY: the mouth slot is in front of the cart the pull is coming
	// for, so no store may have it.
	if got, err := db.FindStoreSlotInLane(laneID); !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("the store slot read gave %v, %v; want ErrLaneClosedByClaim: a put-away into the lane "+
			"would land at %s in front of the cart the pull %d resolved onto, and a dig would be raised "+
			"to take back out what was just put in", got, err, mouth.Name, pull.ID)
	}

	// IT IS A WAIT, NOT A WALL. The cart leaves the lane, and the slot is the
	// store's.
	_, err = db.ApplyMultiBinArrival(pull.ID, []orders.BinArrivalInstruction{{BinID: cart.ID, ToNodeID: line.ID}}, nil)
	testutil.MustNoErr(t, err, "the pull delivers its cart")
	if got, err := db.FindStoreSlotInLane(laneID); err != nil || got == nil {
		t.Fatalf("the store slot read gave %v, %v after the pull's cart left the lane: a refusal with "+
			"no releaser is not a wait", got, err)
	}
}

// TestResolveLock_ThePullsSharedHoldClearsOnThePickupAndNotBefore pins the
// open-or-shallow half: the pull's outbound hold is shared (a
// second pull of the lane is admitted beside it), and it clears on the pickup
// and nothing else: not another order's exit from the same lane (the event
// that fires the release walk), and not the floor's pass while its bin still
// sits in the lane.
//
// MUTATION: drop the ReleaseLaneHandoff call from releaseOrderLaneFor: the
// hold outlives the pickup.
func TestResolveLock_ThePullsSharedHoldClearsOnThePickupAndNotBefore(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, slot := gatedLane(t, db, "RLOCK-PICKUP", "")
	deep, err := db.GetNodeByDotName("RLOCK-PICKUP-S1")
	if err != nil || deep == nil {
		t.Fatalf("read RLOCK-PICKUP-S1: %v", err)
	}
	line := lineNode(t, db, "RLOCK-PICKUP-LINE")
	bp := &payloads.Payload{Code: "RLOCK-PICKUP-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")
	bin := createTestBinAtNode(t, db, bp.Code, slot.ID, "RLOCK-PICKUP-BIN")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = slot.Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusInTransit
	})
	testdb.HoldCart(t, db, demand.ID, bin.ID)

	admitted, _, _, err := d.AcquireLanesForOrder(demand, slot, line, EntryFreshBin)
	testutil.MustNoErr(t, err, "acquire")
	if !admitted || !holdsMouth(t, db, laneID, demand.ID, reservations.ModeOutbound) {
		t.Fatalf("the demand must hold its source lane outbound (admitted=%v)", admitted)
	}

	// A second pull of the same lane shares the hold, and its exit, the event
	// that fires the release walk on every exit, frees its own row only.
	other := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = deep.Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusInTransit
	})
	if adm, cause, _, err := d.AcquireLanesForOrder(other, deep, line, EntryHeldBin); err != nil || !adm {
		t.Fatalf("a second pull of the lane was refused (%v %s): the pulls of one lane share its hold", err, cause)
	}
	d.HandleTransitForLaneGate(other.ID, deep.ID)
	if holdsMouth(t, db, laneID, other.ID, reservations.ModeOutbound) {
		t.Fatal("the second pull's exit left its own hold standing")
	}
	if !holdsMouth(t, db, laneID, demand.ID, reservations.ModeOutbound) {
		t.Fatal("the hold was dropped by another order's exit while the demand's bin was still in the lane")
	}

	// The floor's pass, while the bin still sits there: the demand still has
	// business in the lane.
	d.SweepLaneWaiters()
	if !holdsMouth(t, db, laneID, demand.ID, reservations.ModeOutbound) {
		t.Fatal("the floor's pass dropped the hold while the demand's bin was still in the lane")
	}

	// THE PICKUP. The bin leaves the lane by its mover, and its hold goes.
	testutil.MustNoErr(t, db.MoveBinToTransit(bin.ID, transitNode(t, db, "RLOCK-PICKUP-TRANSIT").ID),
		"the demand picks its bin up")
	d.HandleTransitForLaneGate(demand.ID, slot.ID)
	if holdsMouth(t, db, laneID, demand.ID, reservations.ModeOutbound) {
		t.Fatal("the hold outlived the pickup — the lane frees when the target leaves by its mover")
	}
}

// holdsMouth reports whether owner holds an active mouth row on laneID in mode.
func holdsMouth(t *testing.T, db *store.DB, laneID, owner int64, mode reservations.Mode) bool {
	t.Helper()
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	testutil.MustNoErr(t, err, "read the lane's mouth rows")
	for _, r := range rows {
		if r.OrderID == owner && r.Mode == mode {
			return true
		}
	}
	return false
}
