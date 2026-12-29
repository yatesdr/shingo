//go:build docker

package dispatch

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// dig_lane_held_for_order_docker_test.go: a dig's lane stays with the order it
// dug for until that order's bin has left the lane. A dig for an order that is
// still a plan used to let go of the lane at its last blocker's exit, on a soft
// hold a robot already sent may ignore, and a sent store re-buried the
// uncovered bin.

// dugForAPlan is a dig that ran for a coordinated demand not yet sent, at the
// moment its last blocker left the lane: the demand still reshuffling (its
// chapter not closed), its soft hold on the bin the dig uncovered at the
// wall's deep slot (the dig's aim), one finished leg under it, and its dig row
// on the wall. The exit event has not run yet. A reshuffling holder is not
// pre-dispatch, so its soft hold walls nothing (ComingForBinSQL): only the dig
// row keeps a store out of the slots in front of the bin.
type dugForAPlan struct {
	wall, park *nodes.Node
	w          []*nodes.Node
	demand     *orders.Order
	target     *bins.Bin
	line       *nodes.Node
}

func newDugForAPlan(t *testing.T, db *store.DB, d *Dispatcher, prefix string) dugForAPlan {
	t.Helper()
	wall, park, w, _, bp := clearLaneFixture(t, db, prefix)
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = prefix + "-demand"
		o.Coordinated = true
		o.PayloadCode = bp.Code
		o.Status = StatusReshuffling
	})
	testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = prefix + "-leg"
		o.ParentOrderID = &demand.ID
		o.Status = StatusConfirmed
	})
	target := createTestBinAtNode(t, db, bp.Code, w[2].ID, prefix+"-TGT")
	if !d.laneLock.TryLock(wall.ID, demand.ID) {
		t.Fatal("fixture: the demand could not take the lane its dig works")
	}
	testutil.MustNoErr(t, reservations.Acquire(db.DB, demand.ID, demand.ID, target.ID, "reserveForDispatch"),
		"fixture: the dig's soft hold on the bin it uncovers")
	return dugForAPlan{wall: wall, park: park, w: w, demand: demand, target: target,
		line: lineNode(t, db, prefix+"-LINE")}
}

// sentStore is a store already sent, standing at the wall group's mark: its
// pencil is the slot in front of the uncovered bin.
func (f dugForAPlan) sentStore(t *testing.T, db *store.DB, d *Dispatcher, apply func(*orders.Order)) *orders.Order {
	t.Helper()
	o := stageGatedStore(t, db, d, f.line, f.w[1], apply)
	markStaged(t, db, o.ID)
	d.EvaluateGroupReleases(*f.wall.ParentID)
	o, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload the store")
	return o
}

// TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin: the dig for an unsent
// order finishes, a store already sent asks the dug lane, and it is refused,
// naming the order the lane is held for, until that order has its bin. The
// order itself, still a plan, says on its own row that it holds the lane.
func TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	f := newDugForAPlan(t, db, d, "DLH1")
	d.maybeReleaseDigOnLastBlockerOut(f.wall.ID)

	if owner := d.laneLock.LockedBy(f.wall.ID); owner != f.demand.ID {
		t.Fatalf("after its last blocker left, lane %s is held by order %d, want the demand %d it was dug "+
			"for: its bin is still in the lane", f.wall.Name, owner, f.demand.ID)
	}
	store := f.sentStore(t, db, d, onlyItsLaneTakes(t, db, f.wall))
	holder := fmt.Sprintf("#%d", f.demand.ID)
	refusedNamingTheHolder := func(when string) {
		t.Helper()
		got, err := db.GetOrder(store.ID)
		testutil.MustNoErr(t, err, "reload the store")
		if !IsGateStaged(got) || got.QueueCause != string(CauseLaneDigActive) || !strings.Contains(got.QueueReason, holder) {
			t.Fatalf("%s: the sent store is staged=%v, cause %q (%q); want it at its mark under %s naming "+
				"order %s, the order the dug lane is held for", when, IsGateStaged(got), got.QueueCause,
				got.QueueReason, CauseLaneDigActive, holder)
		}
	}
	refusedNamingTheHolder("while the demand's chapter is open")

	// The chapter closes: the demand resumes, still a plan, and the close asks
	// the lane (AdvanceCompoundOrder's call). Its own row says it holds it.
	demand, err := db.GetOrder(f.demand.ID)
	testutil.MustNoErr(t, err, "reload the demand")
	testutil.MustNoErr(t, d.lifecycle.ResumeCompound(demand), "resume the demand")
	d.maybeReleaseDigOnLastBlockerOut(f.wall.ID)
	demand, err = db.GetOrder(f.demand.ID)
	testutil.MustNoErr(t, err, "reload the demand")
	if demand.QueueCause != string(CauseDugLaneHeld) || !strings.Contains(demand.QueueReason, f.wall.Name) {
		t.Errorf("the demand's own row says %q (%q), want %s naming lane %s: it holds a lane and has not "+
			"been sent", demand.QueueCause, demand.QueueReason, CauseDugLaneHeld, f.wall.Name)
	}
	d.EvaluateGroupReleases(*f.wall.ParentID)
	refusedNamingTheHolder("with the demand back in its acquire")

	// The order is sent and its pickup carries its bin out of the lane: the
	// exit event (HandleTransitForLaneGate) asks the lane again.
	testutil.MustNoErr(t, db.UpdateOrderVendor(f.demand.ID, "v-dlh1-demand", "RUNNING", ""), "send the demand")
	testdb.SeedOrderStatus(t, db, f.demand.ID, string(StatusInTransit), "test: the demand is sent")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(f.target.ID, f.line.ID, false), "the demand's pickup")
	d.maybeReleaseDigOnLastBlockerOut(f.wall.ID)

	if owner := d.laneLock.LockedBy(f.wall.ID); owner != 0 {
		t.Fatalf("the demand has its bin and lane %s is still held by order %d", f.wall.Name, owner)
	}
	after, err := db.GetOrder(store.ID)
	testutil.MustNoErr(t, err, "reload the store")
	if IsGateStaged(after) {
		t.Fatalf("the demand has its bin, the lane is free, and the store is still at its mark (cause %q)",
			after.QueueCause)
	}
}

// TestDugLane_ASentStoreRefusedTheHeldLaneTakesTheGroupsNextLane: a store
// already sent that the held lane refuses takes another lane of its group.
//
// MUTATION: make releaseStoreCandidate return a wait on the first lane that
// refuses instead of setting it aside: the store stays at its mark.
func TestDugLane_ASentStoreRefusedTheHeldLaneTakesTheGroupsNextLane(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	f := newDugForAPlan(t, db, d, "DLH2")
	d.maybeReleaseDigOnLastBlockerOut(f.wall.ID)

	// The store carries the uncovered bin's payload, so the wall is its group's
	// first answer (LKND consolidates): only the dig row turns it away.
	store := f.sentStore(t, db, d, func(o *orders.Order) { o.PayloadCode = f.target.PayloadCode })
	if IsGateStaged(store) {
		t.Fatalf("the store is still at its mark (cause %q) with lane %s free in its group",
			store.QueueCause, f.park.Name)
	}
	steps, ok := decodeSteps(store.StepsJSON)
	if !ok {
		t.Fatal("the store's plan does not read")
	}
	drop, err := db.GetNodeByDotName(steps[len(steps)-1].Node)
	testutil.MustNoErr(t, err, "resolve the store's drop")
	if drop == nil || drop.ParentID == nil || *drop.ParentID != f.park.ID {
		t.Fatalf("the store drops at %s, want a slot of lane %s: lane %s is held for order %d until it "+
			"has its bin", nodeName(drop), f.park.Name, f.wall.Name, f.demand.ID)
	}
	if protocol.IsTerminal(store.Status) {
		t.Fatalf("the store ended (%s)", store.Status)
	}
}

// TestDugLane_AnOrderThatResolvedElsewhereLetsGoOnTheFloor: the order a dug
// lane is held for resolves onto a bin in another lane. No exit event reaches
// the dug lane, and one floor pass (SweepLaneWaiters) drops its dig row.
func TestDugLane_AnOrderThatResolvedElsewhereLetsGoOnTheFloor(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	f := newDugForAPlan(t, db, d, "DLH3")
	d.maybeReleaseDigOnLastBlockerOut(f.wall.ID)
	if owner := d.laneLock.LockedBy(f.wall.ID); owner != f.demand.ID {
		t.Fatalf("fixture: lane %s is held by order %d, want the demand %d", f.wall.Name, owner, f.demand.ID)
	}

	elsewhere := createTestBinAtNode(t, db, f.target.PayloadCode, f.line.ID, "DLH3-ELSEWHERE")
	testutil.MustNoErr(t, db.ReleaseReservation(f.demand.ID, f.target.ID), "the demand lets go of the uncovered bin")
	testutil.MustNoErr(t, reservations.Acquire(db.DB, f.demand.ID, f.demand.ID, elsewhere.ID, "reserveForDispatch"),
		"the demand resolves onto a bin elsewhere")
	d.SweepLaneWaiters()

	if owner := d.laneLock.LockedBy(f.wall.ID); owner != 0 {
		t.Fatalf("after a floor pass lane %s is still held by order %d, which now comes for bin %d outside it",
			f.wall.Name, owner, elsewhere.ID)
	}
}

// TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor: a plain
// retrieve's source hold, taken by the hand (resolveOrderLaneHolds, outbound),
// whose bin leaves the lane with no exit event. One floor pass
// (SweepLaneWaiters) drops the row, as it drops a dig's: an order with nothing
// left in the lane keeps no dig out of it.
// MUTATION (verified): drop the sweepSourceRows call from SweepLaneWaiters: the
// outbound row stands after the pass, since the dig sweep reads dig rows only.
func TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	lane, _, w, _, bp := clearLaneFixture(t, db, "DLH4")
	line := lineNode(t, db, "DLH4-LINE")
	cart := createTestBinAtNode(t, db, bp.Code, w[0].ID, "DLH4-CART")
	pull := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dlh4-pull"
		o.PayloadCode = bp.Code
		o.SourceNode = w[0].Name
		o.DeliveryNode = line.Name
		o.Status = StatusPending
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, pull.ID), "soft-hold the cart")
	testdb.HoldCart(t, db, pull.ID, cart.ID)
	pull, err := db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the pull")
	if _, err := d.DispatchHand(pull, cart.ID, w[0], line); err != nil {
		t.Fatalf("the pull was not sent: %v", err)
	}
	if rows, err := reservations.ActiveMouthRows(db.DB, lane.ID); err != nil || len(rows) != 1 || rows[0].OrderID != pull.ID {
		t.Fatalf("fixture: lane %s holds %+v (%v), want the pull %d's source hold", lane.Name, rows, err, pull.ID)
	}

	// The bin arrives at the line and no exit event reached the lane.
	_, err = db.ApplyMultiBinArrival(pull.ID, []orders.BinArrivalInstruction{{BinID: cart.ID, ToNodeID: line.ID}}, nil)
	testutil.MustNoErr(t, err, "the bin leaves the lane unseen")
	d.SweepLaneWaiters()

	if rows, err := reservations.ActiveMouthRows(db.DB, lane.ID); err != nil || len(rows) != 0 {
		t.Fatalf("after a floor pass lane %s holds %+v (%v), want none: the pull %d has no bin in the lane, "+
			"owes it no drop and is coming for no bin in it", lane.Name, rows, err, pull.ID)
	}
}
