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
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// Pins on a dig's plan-time verdict (plan.DigFits) and the shuffle pool's
// reading of the slot book.

// TestC2aPin_DigOneSlotShortParksUnderNoShuffleSlot holds that a dig short of
// parking because the only lane with room has a robot in it
// (LaneOccupiedParkingError) parks its demand under CauseNoShuffleSlot:
// plan.DigFits, asked by planUnbury, returns a DigShortError (ErrNoShuffleSlot)
// whatever made the count short.
//
// Scar: classifyPlanError had no arm for the occupied-parking error, so the
// demand parked under read-failed and parkPair mirrored that onto its partner,
// on every pass of the lane-stress rig. Nothing had failed to read.
func TestC2aPin_DigOneSlotShortParksUnderNoShuffleSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, _, bp := setupDwellGroup(t, db, "C2A1", 1, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "C2A1-BLK")
	target := createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "C2A1-TGT")

	// A robot from another order inside the only lane with room: the dig is one
	// slot short without it.
	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "c2a1-inside" })
	_, aErr := reservations.AcquireOccupancy(db.DB, inside.ID, sib.ID)
	testutil.MustNoErr(t, aErr, "occupy the sibling lane")

	demand := mkQueuedComplexParent(t, db, "c2a1-demand", bp.Code)
	d.planBuriedReshuffleAtIntake(demand, bp.Code, "line-1",
		&BuriedError{Bin: target, Slot: dugSlots[1], LaneID: dug.ID})

	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand back")
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("the demand is %q (%q): the fixture no longer reaches the park", after.Status, after.ErrorDetail)
	}
	if QueueCause(after.QueueCause) != CauseNoShuffleSlot {
		t.Errorf("demand %d parked under %q (%q) for a dig one slot short; the true cause is %q",
			demand.ID, after.QueueCause, after.QueueReason, CauseNoShuffleSlot)
	}
}

// TestC2aPin_DigPlanAndPoolDoNotCountAReservedSlot holds that a free slot under
// another order's pending slot reservation (as reserveComplexPlan writes it) is
// counted by neither the shuffle pool nor the dig's plan-time count: the pool
// reads the slot book through nodes.SlotTakeableSQL, as the leg's claim does.
//
// Scar: the pool once offered such a slot and the count took it while the
// leg's claim refused it (ErrReservationConflict at ReserveSlot): two books
// with two answers, 950 failed ReserveSlot transactions in one rig run.
func TestC2aPin_DigPlanAndPoolDoNotCountAReservedSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, _, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "C2A2", 1, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "C2A2-BLK")
	target := createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "C2A2-TGT")
	reserved := sibSlots[0]

	// A stranger's waiting complex order holding a pending reservation on the one
	// free slot, as reserveComplexPlan leaves it.
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "c2a2-holder"
		o.OrderType = OrderTypeComplex
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusQueued
		o.DeliveryNode = reserved.Name
	})
	testutil.MustNoErr(t, db.ReserveSlot(reserved.ID, holder.ID), "the holder's pending slot reservation")

	demand := mkQueuedComplexParent(t, db, "c2a2-demand", bp.Code)
	asker := digAskerFor(demand)

	slots, poolErr := findShuffleSlots(db, dug.ID, grp.ID, 1, asker, noClaimantYet, nil)
	for _, s := range slots {
		if s.ID == reserved.ID {
			t.Errorf("the shuffle pool offered %s, which order %d holds on the reservation book",
				s.Name, holder.ID)
		}
	}
	if !errors.Is(poolErr, ErrNoShuffleSlot) {
		t.Errorf("the pool answered %v (offered %v), want ErrNoShuffleSlot: the only free slot is spoken for",
			poolErr, nodeNames(slots))
	}

	target, err := db.GetBin(target.ID)
	testutil.MustNoErr(t, err, "reload the target")
	if _, _, planErr := planUnbury(db, target, dugSlots[1], dug, grp.ID, asker, asker.OrderID, domain.OwnDrop{}, nil); !errors.Is(planErr, ErrNoShuffleSlot) {
		t.Errorf("the plan-time count answered %v, want ErrNoShuffleSlot: the only free slot, %s, is "+
			"order %d's on the reservation book", planErr, reserved.Name, holder.ID)
	}
}

// TestC2aPin_SixDigsFourParks_TheFifthParksOnPaper holds the plan-time verdict
// across digs: six buried demands one blocker deep, four free parking slots.
// The first four digs start; the fifth and sixth start nothing and wait under
// CauseNoShuffleSlot, since len(blockers) plus what is owed must fit what is
// reachable, owed being the destination-less non-terminal legs of the group's
// dig-held lanes (store.DB.DigFitFacts).
//
// Scar: each dig once counted only its own blockers against the pool as it
// stood, and a planned dig parks nothing until its leg dwells, so all six
// started; on the rig two lifted and froze with nowhere to park.
func TestC2aPin_SixDigsFourParks_TheFifthParksOnPaper(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, lanes, bp := setupDigsAndParks(t, db, "C2A3", 6, 4)

	// Every lane is packed before the first dig plans, so the four parks are the
	// group's whole room for every dig. Seeded lane by lane inside the planning
	// loop, the lanes not yet seeded were empty parking for the digs before them.
	type buried struct {
		target *bins.Bin
		slot   *nodes.Node
	}
	var targets []buried
	for i, lane := range lanes {
		slots, err := db.ListLaneSlots(lane.ID)
		testutil.MustNoErr(t, err, "list lane slots")
		createTestBinAtNode(t, db, bp.Code, slots[0].ID, fmt.Sprintf("C2A3-BLK%d", i+1))
		target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, fmt.Sprintf("C2A3-TGT%d", i+1))
		targets = append(targets, buried{target, slots[1]})
	}
	var demands []*orders.Order
	for i, lane := range lanes {
		demand := mkQueuedComplexParent(t, db, fmt.Sprintf("c2a3-demand-%d", i+1), bp.Code)
		d.planBuriedReshuffleAtIntake(demand, bp.Code, "line-1",
			&BuriedError{Bin: targets[i].target, Slot: targets[i].slot, LaneID: lane.ID})
		demands = append(demands, demand)
	}

	started := func(o *orders.Order) (*orders.Order, bool) {
		after, err := db.GetOrder(o.ID)
		testutil.MustNoErr(t, err, "reload demand")
		kids, err := db.ListChildOrders(o.ID)
		testutil.MustNoErr(t, err, "list the dig's legs")
		return after, len(kids) > 0
	}

	for i, o := range demands[:4] {
		if after, ok := started(o); !ok {
			t.Fatalf("dig %d of the first four did not start (status %q, cause %q): the fixture has drifted",
				i+1, after.Status, after.QueueCause)
		}
	}
	for i, o := range demands[4:] {
		n := i + 5
		after, ok := started(o)
		switch {
		case ok:
			t.Errorf("dig %d (demand %d) started with %d blocker(s) already owed against a 4-park pool; "+
				"its own blocker has nowhere to go", n, o.ID, n-1)
		case QueueCause(after.QueueCause) == CauseNoShuffleSlot && !protocol.IsTerminal(after.Status):
			// waits on paper
		default:
			t.Fatalf("dig %d neither started nor waits under %q (status %q, cause %q): the fixture has drifted",
				n, CauseNoShuffleSlot, after.Status, after.QueueCause)
		}
	}

}

// setupDigsAndParks builds a group of `digs` two-deep lanes and `parks` free
// parking nodes directly under the group (Pass 1 of the shuffle pool). The dig
// lanes are the group's only lanes, so the parks are its whole room.
func setupDigsAndParks(t *testing.T, db *store.DB, prefix string, digs, parks int) (*nodes.Node, []*nodes.Node, *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "LANE type")

	bp := &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")
	grp := &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	var lanes []*nodes.Node
	for i := 1; i <= digs; i++ {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: fmt.Sprintf("%s-L%d", prefix, i), NodeTypeID: &lanType.ID,
			ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create dig lane")
		for depth := 1; depth <= 2; depth++ {
			at := depth
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", lane.Name, depth), ParentID: &lane.ID, Enabled: true, Depth: &at}
			testutil.MustNoErr(t, db.CreateNode(s), "create dig slot")
		}
		reloaded, err := db.GetNode(lane.ID)
		testutil.MustNoErr(t, err, "reload dig lane")
		lanes = append(lanes, reloaded)
	}
	for i := 1; i <= parks; i++ {
		p := &nodes.Node{Name: fmt.Sprintf("%s-PARK%d", prefix, i), ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(p), "create park")
	}
	grpRaw, err := db.GetNode(grp.ID)
	grp = testutil.Must(t, grpRaw, err, "reload group")
	return grp, lanes, bp
}

func nodeNames(ns []*nodes.Node) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.Name)
	}
	return out
}
