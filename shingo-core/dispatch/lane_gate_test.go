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
	"shingocore/store/reservations"
)

// TestLaneGateRelease_Outbound pins the early handoff: a retrieve's source hold
// frees when its bin transits out. A store takes no hold to free: every lane is
// marked, so its entry is the gate's tail append, not a dispatch-time hold.
func TestLaneGateRelease_Outbound(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, slot := gatedLane(t, db, "RELG", "")
	line := lineNode(t, db, "RELG-LINE")
	retrieve := testdb.CreateOrder(t, db)

	if adm, _, _, _ := d.AcquireLanesForOrder(retrieve, slot, line, EntryFreshBin); !adm {
		t.Fatal("retrieve must be admitted on a free lane")
	}
	if gateMouthRows(t, db, laneID) != 1 {
		t.Fatal("source row must exist after acquire")
	}
	d.HandleTransitForLaneGate(retrieve.ID, slot.ID)
	if n := gateMouthRows(t, db, laneID); n != 0 {
		t.Fatalf("source row not released on transit = %d, want 0", n)
	}
}

// TestLaneGateRelease_ChildRoutesToParent pins that a compound child's block
// progress releases the parent-owned mouth row (children never own rows).
func TestLaneGateRelease_ChildRoutesToParent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, slot := gatedLane(t, db, "RELG-CHILD", "")
	line := lineNode(t, db, "RELG-CHILD-LINE")
	parent := testdb.CreateOrder(t, db)
	child := testdb.CreateOrder(t, db, func(o *orders.Order) { o.ParentOrderID = &parent.ID })

	// The parent owns the source hold.
	if adm, _, _, _ := d.AcquireLanesForOrder(parent, slot, line, EntryFreshBin); !adm {
		t.Fatal("parent must be admitted")
	}
	if gateMouthRows(t, db, laneID) != 1 {
		t.Fatal("parent source row must exist")
	}
	// The CHILD carries the bin out; the release must route to the parent's row.
	d.HandleTransitForLaneGate(child.ID, slot.ID)
	if n := gateMouthRows(t, db, laneID); n != 0 {
		t.Fatalf("child transit did not release the parent-owned hold = %d, want 0", n)
	}
}

// gatedLane builds a group (NGRP), a LANE under it, and two depth-ordered slots
// (so the lane is not depth-1 exempt), and returns the group id, lane id and the
// shallow slot node. The group is always marked: a lane cannot exist without a
// waiting spot. waitPoint, when set, is the group's one wait point; otherwise
// testdb.MarkGroup's.
func gatedLane(t *testing.T, db *store.DB, name, waitPoint string) (groupID, laneID int64, slot *nodes.Node) {
	t.Helper()
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE type")
	grp := &nodes.Node{Name: name + "-GRP", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	if waitPoint != "" {
		testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, PropGroupWaitPoints, waitPoint), "set wait point")
	}
	testdb.MarkGroup(t, db, grp.ID)
	lane := &nodes.Node{Name: name + "-LANE", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	d0, d1 := 0, 1
	s0 := &nodes.Node{Name: name + "-S0", Enabled: true, ParentID: &lane.ID, Depth: &d0}
	testutil.MustNoErr(t, db.CreateNode(s0), "create slot0")
	s1 := &nodes.Node{Name: name + "-S1", Enabled: true, ParentID: &lane.ID, Depth: &d1}
	testutil.MustNoErr(t, db.CreateNode(s1), "create slot1")
	return grp.ID, lane.ID, s0
}

// TestLaneWaitPoints_ALanesOwnPoint: where a robot bound for a lane stands: at
// its group's points, whether or not the lane carries a lane_gate_point of its
// own.
func TestLaneWaitPoints_ALanesOwnPoint(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, ownID, _ := gatedLane(t, db, "OWNPT", "")
	testutil.MustNoErr(t, db.SetNodeProperty(ownID, "lane_gate_point", "OWNPT-OWN"), "the lane's own point, a retired key")
	_, groupsID, _ := gatedLane(t, db, "GRPPT", "")
	for _, c := range []struct {
		laneID     int64
		wantPoints string
	}{
		{ownID, "OWNPT-GRP-WAIT"},
		{groupsID, "GRPPT-GRP-WAIT"},
	} {
		lane, err := db.GetNode(c.laneID)
		testutil.MustNoErr(t, err, "read lane")
		target, ok, err := d.gateTargetForLane(lane)
		testutil.MustNoErr(t, err, "gateTargetForLane")
		if !ok || len(target.points) != 1 || target.points[0] != c.wantPoints {
			t.Errorf("lane %s: points %v (gated %v), want [%s]",
				lane.Name, target.points, ok, c.wantPoints)
		}
	}
}

func lineNode(t *testing.T, db *store.DB, name string) *nodes.Node {
	t.Helper()
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create line node")
	return n
}

func gateMouthRows(t *testing.T, db *store.DB, laneID int64) int {
	t.Helper()
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	testutil.MustNoErr(t, err, "ActiveMouthRows")
	return len(rows)
}

// TestLaneGate_ResolveHolds_EveryOrderSharesItsSourceLane pins what a plain order
// holds at dispatch: the lane it picks from, outbound, shared with the lane's
// other orders sourcing from it; a source outside any lane holds nothing. The
// hold is read off the source alone, so a move within one lane holds what a
// pull holds. A lane entry (a store's drop) is the gate's tail append and takes
// no hold here.
// MUTATION (verified): resolveOrderLaneHolds returning ModeDig for every source,
// the exclusive source lock it replaced: the pull's hold reads dig and the first
// assertion fires.
func TestLaneGate_ResolveHolds_EveryOrderSharesItsSourceLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, slot := gatedLane(t, db, "RES-MOUTH", "")
	deeper, err := db.GetNodeByDotName("RES-MOUTH-S1")
	if err != nil || deeper == nil {
		t.Fatalf("read RES-MOUTH-S1: %v", err)
	}
	line := lineNode(t, db, "RES-LINE")

	for _, src := range []*nodes.Node{slot, deeper} {
		holds, err := d.resolveOrderLaneHolds(src)
		testutil.MustNoErr(t, err, "resolve from "+src.Name)
		if len(holds) != 1 || holds[0].laneID != laneID || holds[0].mode != reservations.ModeOutbound {
			t.Fatalf("holds from %s = %+v, want one outbound hold on lane %d, shared with the lane's other "+
				"orders sourcing from it — a pull out of the lane and a move within it alike", src.Name, holds,
				laneID)
		}
	}

	holds, err := d.resolveOrderLaneHolds(line)
	testutil.MustNoErr(t, err, "resolve (store)")
	if len(holds) != 0 {
		t.Fatalf("store holds = %+v, want none — the store's entry is the gate's, at the tail append", holds)
	}
}

// TestLaneGate_SameLaneSourceAndDest_OneSharedHold pins that an order that picks
// a bin out of a lane and drops back into it (the operator bin-move door) takes
// one hold, the shared one, and it acquires: the destination takes no hold (the
// entry is the gate's).
//
// Scar: two holds for one owner on one lane, taken in two acquireOrderLanes calls,
// met in admitMouth's caller-bug arm, whose error does not wrap
// ErrReservationConflict; the rollback never fired and the order's own row wedged
// the lane it needed.
func TestLaneGate_SameLaneSourceAndDest_OneSharedHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, slot := gatedLane(t, db, "SAME-LANE", "")

	// Same node is both source and destination: the operator bin-move shape.
	holds, err := d.resolveOrderLaneHolds(slot)
	testutil.MustNoErr(t, err, "resolve")
	if len(holds) != 1 || holds[0].laneID != laneID || holds[0].mode != reservations.ModeOutbound {
		t.Fatalf("same-lane holds = %+v, want ONE shared hold on lane %d — two rows for one owner on "+
			"one lane is the incoherent state admitMouth refuses, and the refusal it raises never "+
			"triggers the conflict rollback", holds, laneID)
	}

	// And the acquire admits: one row, no self-conflict, no wedge.
	mover := testdb.CreateOrder(t, db, testdb.AskingFor(StatusPending, "sg-same-lane-mover")) // the hand takes its lanes inside its ask
	adm := d.acquireOrderLanes(mover.ID, holds)
	admitted, err := adm.admitted, adm.err
	if err != nil || !admitted {
		t.Fatalf("same-lane acquire: admitted=%v err=%v — the deduped hold set must acquire "+
			"cleanly; before the fix this was the wedge (the order's own committed row refusing "+
			"its own second mode)", admitted, err)
	}
	if n := gateMouthRows(t, db, laneID); n != 1 {
		t.Fatalf("lane rows after same-lane acquire = %d, want 1", n)
	}
}

func TestLaneGate_CauseDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, slot := gatedLane(t, db, "CAUSE-DIG", "")
	digger := testdb.CreateOrder(t, db)
	waiter := testdb.CreateOrder(t, db)

	// Tagged as an excavation, as every dig row written today is; the
	// classifier reads the mode alone, so the tag is not what this asserts.
	// The rest of the table is in lane_hold_kind_test.go.
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, digger.ID, reservations.ModeDig,
		reservations.ByExcavation, laneID), "digger acquire")
	holds, _ := d.resolveOrderLaneHolds(slot) // waiter wants the lane as its source, a pull
	if c := d.causeForLaneHolds(waiter.ID, holds); c != "lane-held-dig" {
		t.Errorf("cause = %q, want lane-held-dig", c)
	}
}

// TestLaneGate_ResolveHoldsRefusesAPlanThatRevisitsALaneItLeaves is the tripwire on
// a shape nothing builds: a pickup in lane L, a later dropoff back into L, and a
// final destination outside L. One mouth row cannot express it (held from dispatch
// to terminalization on a lane the robot leaves in between), so the plan is
// refused by name the first time a door builds one: a wait would hide it. The
// operator bin-move door's in-lane form has its DeliveryNode in the lane, and the
// relay parks its bin in the lane, claimed, with its dropoff before its pickup;
// later visits belong to the lane's own state.
func TestLaneGate_ResolveHoldsRefusesAPlanThatRevisitsALaneItLeaves(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, ghostLaneID, ghostS0 := gatedLane(t, db, "GHOST", "")
	ghostS1, err := db.GetNodeByDotName("GHOST-S1")
	if err != nil || ghostS1 == nil {
		t.Fatalf("read GHOST-S1: %v", err)
	}
	line := lineNode(t, db, "GHOST-LINE")

	t.Run("the ghost is refused", func(t *testing.T) {
		err := d.refuseLaneRevisit([]resolvedStep{
			{Action: protocol.ActionPickup, Node: ghostS0.Name},
			{Action: protocol.ActionDropoff, Node: ghostS1.Name},
			{Action: protocol.ActionPickup, Node: line.Name},
			{Action: protocol.ActionDropoff, Node: line.Name},
		}, nil)
		var revisit *LaneRevisitError
		if !errors.As(err, &revisit) {
			t.Fatalf("a plan that picks from lane %d, later drops BACK into it, and finishes somewhere "+
				"else was accepted (err=%v). No door builds that shape, and one mouth row cannot express "+
				"it honestly — the row would be held from dispatch to terminalization across a visit the "+
				"robot leaves in the middle. Refuse it by name, or the first producer of it silently "+
				"mis-holds a corridor forever.", ghostLaneID, err)
		}
		if revisit.Lane == "" || revisit.PickupNode == "" || revisit.DropoffNode == "" {
			t.Fatalf("the refusal is %+v — an operator has to be able to read which lane and which "+
				"steps, or the tripwire reports that something is wrong without saying what", revisit)
		}
	})

	t.Run("an in-lane move is NOT the ghost", func(t *testing.T) {
		// Pick from the lane, drop back into it, and FINISH there. This is the real
		// two-steps-one-lane shape, it is what the operator bin-move door emits, and
		// holderStillOwesTheLane's DeliveryNode arm covers it.
		err := d.refuseLaneRevisit([]resolvedStep{
			{Action: protocol.ActionPickup, Node: ghostS0.Name},
			{Action: protocol.ActionDropoff, Node: ghostS1.Name},
		}, nil)
		if err != nil {
			t.Fatalf("an in-lane move was refused (%v). Its final destination IS the lane, so the "+
				"whole-visit hold is exactly right and the DeliveryNode arm releases it at the drop.", err)
		}
	})

	t.Run("a relay is NOT the ghost", func(t *testing.T) {
		// Drop into the lane, then pick back up from it later, finishing elsewhere.
		// The parked bin stands IN the lane between the two visits, claimed, where
		// legStillNeedsLane sees it — so the lane's own state carries this one and
		// there is nothing for a tripwire to say about it.
		err := d.refuseLaneRevisit([]resolvedStep{
			{Action: protocol.ActionDropoff, Node: ghostS1.Name},
			{Action: protocol.ActionPickup, Node: ghostS1.Name},
			{Action: protocol.ActionDropoff, Node: line.Name},
		}, nil)
		if err != nil {
			t.Fatalf("a relay was refused (%v). Its bin is parked in the lane between visits, claimed, "+
				"which is the state the claim walk reads — the tripwire must not fire on it.", err)
		}
	})
}
