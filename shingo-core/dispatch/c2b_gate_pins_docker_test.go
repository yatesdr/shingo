//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The lane gate's valve records its refusal on the row and names whom the
// order waits behind, and stagedAtMarkByLane counts only orders standing
// outside the lane.

// c2bDeeperPending builds a marked lane with a deeper store still owed and a
// shallow store about to be dispatched into the same lane, so the shallow one is
// refused at the gate under lane-deeper-pending.
func c2bDeeperPending(t *testing.T, prefix string) (*Dispatcher, *orders.Order, *orders.Order, *nodes.Node, *nodes.Node) {
	t.Helper()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, s0 := gatedLane(t, db, prefix, prefix+"-WAIT")
	line := lineNode(t, db, prefix+"-LINE")
	slots, err := db.ListLaneSlots(laneID)
	testutil.MustNoErr(t, err, "list slots")
	var s1 *nodes.Node
	for _, s := range slots {
		if s.ID != s0.ID {
			s1 = s
		}
	}
	// The deeper store is waiting to be dispatched: a store bound to a deeper
	// slot of the lane, not yet sent, still blocks a shallower entrant (the
	// second half of TestLaneEntry_ADeeperStoreThatHoldsNothingIsAPlanNotAPresence).
	deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = strings.ToLower(prefix) + "-deep"
		o.SourceNode = line.Name
		o.DeliveryNode = s1.Name
		o.Status = "queued"
	})
	// It holds its slot: a parked order that only names one walls nothing.
	testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deep.ID), "the deeper store holds its slot")
	shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = strings.ToLower(prefix) + "-shallow"
		o.StationUID = "line-1"
		o.SourceNode = line.Name
		o.DeliveryNode = s0.Name
		o.Status = "queued"
	})
	return d, deep, shallow, line, s0
}

// TestC2bPin_AGatedCreateTheValveRefusesSaysWhoItWaitsBehind: a create the
// gate's valve refuses at lane wait 0 records the refusal on the row through
// the evaluator's own write (recordLaneWait), naming the deeper store.
//
// Scar: the valve once logged "awaiting release" and wrote nothing: the row
// carried no cause, nothing named the deeper store, and the floor freed the
// order 1.5 s later with no blocker on record to find the missed event by.
func TestC2bPin_AGatedCreateTheValveRefusesSaysWhoItWaitsBehind(t *testing.T) {
	t.Parallel()
	d, deep, shallow, line, s0 := c2bDeeperPending(t, "C2BG1")

	if _, err := d.DispatchDirect(shallow, line, s0); err != nil {
		t.Fatalf("fixture: the shallow store's gated create failed: %v", err)
	}
	after, err := d.db.GetOrder(shallow.ID)
	testutil.MustNoErr(t, err, "reload the shallow store")
	if after.VendorOrderID == "" || !IsGateStaged(after) {
		t.Fatalf("fixture: the shallow store is %s (vendor %q) — the pin needs it created gated and held at the mark",
			after.Status, after.VendorOrderID)
	}
	var violations []string
	if after.QueueCause != string(CauseLaneDeeperPending) {
		violations = append(violations, fmt.Sprintf("F2: the valve's refusal left the row under %q, want %q",
			after.QueueCause, CauseLaneDeeperPending))
	}
	if !strings.Contains(after.QueueReason, fmt.Sprint(deep.ID)) {
		violations = append(violations, fmt.Sprintf("F5: the wait %q does not name the deeper store, order %d",
			after.QueueReason, deep.ID))
	}
	if len(violations) != 0 {
		t.Fatalf("%v", violations)
	}
}

// TestC2bPin_AnUnliftedDigLegIsNotStandingOutside: "who is standing outside"
// has one spelling, waitingAtLane, which stagedAtMarkByLane asks. A dwelling dig
// leg ([pickup, wait]) is gate-staged from dispatch (IsGateStaged reads the
// plan, not the robot), but until it lifts, its robot is driving to the blocker
// inside the lane, so waitingAtLane leaves it out (digLegNotYetLifted). A leg
// whose wait comes before its pickup stands at the mark and is counted
// (TestWaitingAtLane_ADigLegAtItsMarkBeforeItsPickupIsReleased).
// Counting the unlifted leg would tell a dig on a sibling lane that its robot
// is out of the way when it is not.
//
// Scar: the event path and the periodic lane check once each kept their own
// answer to who is waiting, and the event path released a dig leg before its
// lift that the periodic check had learned to leave alone.
func TestC2bPin_AnUnliftedDigLegIsNotStandingOutside(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, laneID, s0 := gatedLane(t, db, "C2BS", "C2BS-WAIT")
	sd := testdb.SetupStandardData(t, db)
	blocker := testdb.CreateBinAtNode(t, db, sd.Payload.Code, s0.ID, "C2BS-BLK")
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "c2bs-parent"; o.Status = StatusReshuffling })

	// The dwell plan: lift the blocker, then wait in the lane for Core to choose
	// where it goes (dig_dwell.go). Nothing follows the wait.
	plan := []resolvedStep{
		{Action: protocol.ActionPickup, Node: s0.Name},
		{Action: protocol.ActionWait, Node: s0.Name, WaitKind: WaitKindLane, WaitLane: laneID},
	}
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal the leg's plan")
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "c2bs-leg"
		o.OrderType = OrderTypeMove
		o.ParentOrderID = &parent.ID
		o.SourceNode = s0.Name
		o.Status = StatusInTransit
		o.HoldFromBirth(blocker.ID)
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(leg.ID, string(planJSON)), "persist the leg's plan")
	testutil.MustNoErr(t, db.UpdateOrderVendor(leg.ID, "C2BS-V1", "RUNNING", "AMR-1"), "the leg's vendor order")

	fresh, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if !IsGateStaged(fresh) {
		t.Fatal("fixture: the leg must read gate-staged at its lane wait")
	}
	var red []string
	if staged := stagedAtMarkByLane(db, laneID); staged[laneID][leg.ID] {
		red = append(red, fmt.Sprintf("dig leg %d, its blocker still at %s, is counted as standing outside lane %d",
			leg.ID, s0.Name, laneID))
	}
	if len(red) != 0 {
		t.Fatalf("%v", red)
	}
}

// TestWaitingAtLane_ADigLegAtItsMarkBeforeItsPickupIsReleased: a dig leg whose
// lane wait comes before its pickup ([wait at the mark, pickup, dwell]) stands
// at the mark with its blocker still in the slot, because nothing has sent it
// in to lift it. It is a waiter: counted as standing outside, and released by
// its group's pass, which appends the lift. The leg the pin above leaves out
// has its pickup before its wait.
func TestWaitingAtLane_ADigLegAtItsMarkBeforeItsPickupIsReleased(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	groupID, laneID, s0 := gatedLane(t, db, "C2BM", "C2BM-WAIT")
	sd := testdb.SetupStandardData(t, db)
	blocker := testdb.CreateBinAtNode(t, db, sd.Payload.Code, s0.ID, "C2BM-BLK")
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "c2bm-parent"; o.Status = StatusReshuffling })
	plan := []resolvedStep{
		{Action: protocol.ActionWait, Node: "C2BM-WAIT", WaitKind: WaitKindLane, WaitLane: laneID, WaitGroup: groupID},
		{Action: protocol.ActionPickup, Node: s0.Name},
		{Action: protocol.ActionWait, Node: s0.Name, WaitKind: WaitKindLane, WaitLane: laneID},
	}
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal the leg's plan")
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "c2bm-leg"
		o.OrderType = OrderTypeMove
		o.ParentOrderID = &parent.ID
		o.SourceNode = s0.Name
		o.Status = StatusStaged
		o.HoldFromBirth(blocker.ID)
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(leg.ID, string(planJSON)), "persist the leg's plan")
	testutil.MustNoErr(t, db.UpdateOrderVendor(leg.ID, "C2BM-V1", "WAITING", "AMR-1"), "the leg's vendor order")

	var red []string
	if staged := stagedAtMarkByLane(db, laneID); !staged[laneID][leg.ID] {
		red = append(red, fmt.Sprintf("dig leg %d, at its mark before its pickup, is not counted as standing "+
			"outside lane %d", leg.ID, laneID))
	}
	d.EvaluateGroupReleases(groupID)
	after, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if after.WaitIndex != 1 {
		red = append(red, fmt.Sprintf("the pass left dig leg %d at its mark (wait_index %d, cause %q): nothing "+
			"else sends it in to lift its blocker", leg.ID, after.WaitIndex, after.QueueCause))
	}
	if len(red) != 0 {
		t.Fatalf("%v", red)
	}
}
