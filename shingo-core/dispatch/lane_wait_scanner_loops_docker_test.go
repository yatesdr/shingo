//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The two per-tick loops tell a lane wait (Core's) from an operator's wait:
// the splice inserts Core-owned waits into plans, and a loop keyed only on "is
// this step a wait" would change behaviour on every spliced plan.

// TestReResolve_LaneWaitIsExemptEvenWhenItsNameCollides: a gate point is an RDS
// map point, not a Core node, and its name is free text, so it can collide
// with an NGRP's name; reResolveComplexStepsFor exempts a lane wait by its
// WaitKind, or it would re-resolve the robot's dwell point into a storage slot
// and the gate would stop being a gate.
//
// MUTATION: remove the WaitKind exemption; the wait's node comes back rewritten
// to a storage slot.
func TestReResolve_LaneWaitIsExemptEvenWhenItsNameCollides(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// An NGRP whose name is ALSO what somebody configured as a gate point.
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	if err != nil {
		t.Fatalf("get NGRP type: %v", err)
	}
	grp := &nodes.Node{Name: "COLLIDE-GRP", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	if err := db.CreateNode(grp); err != nil {
		t.Fatalf("create group: %v", err)
	}
	child := &nodes.Node{Name: "COLLIDE-SLOT", Enabled: true, ParentID: &grp.ID}
	if err := db.CreateNode(child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: sd.StorageNode.Name},
		{Action: protocol.ActionWait, Node: grp.Name, WaitKind: WaitKindLane, WaitLane: 41},
		{Action: protocol.ActionDropoff, Node: sd.LineNode.Name},
	}
	out, _, err := d.pure.ReComplexSteps(steps, plan.Need{PayloadCode: sd.Payload.Code, Asker: reservations.Anyone})
	if err != nil {
		t.Fatalf("ReComplexSteps: %v", err)
	}
	if out[1].Node != grp.Name {
		t.Fatalf("the lane wait's node was re-resolved from %q to %q. A gate point is an RDS map "+
			"point, not a Core node — re-resolving it moves the robot's dwell point into the lane "+
			"and the gate stops gating", grp.Name, out[1].Node)
	}
	if out[1].WaitKind != WaitKindLane || out[1].WaitLane != 41 {
		t.Errorf("the wait lost its stamp in re-resolution: %+v", out[1])
	}
}

// TestReResolve_OperatorWaitStillPassesThrough is the narrowness half: the
// exemption is for LANE waits, and an ordinary bare or noded operator wait keeps
// whatever behaviour it had.
func TestReResolve_OperatorWaitStillPassesThrough(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: sd.StorageNode.Name},
		{Action: protocol.ActionWait},                         // bare
		{Action: protocol.ActionWait, Node: sd.LineNode.Name}, // drive-to-and-hold
		{Action: protocol.ActionDropoff, Node: sd.LineNode.Name},
	}
	out, changed, err := d.pure.ReComplexSteps(steps, plan.Need{PayloadCode: sd.Payload.Code, Asker: reservations.Anyone})
	if err != nil {
		t.Fatalf("ReComplexSteps: %v", err)
	}
	if changed {
		t.Error("a plan of concrete nodes reported changed; nothing here references an NGRP")
	}
	for i := range steps {
		if out[i].Action != steps[i].Action || out[i].Node != steps[i].Node {
			t.Errorf("step %d changed: %+v -> %+v", i, steps[i], out[i])
		}
	}
}

// TestWiden_DoesNotStopAtALaneWait: widenSupplyPickups re-anchors every
// full-material supply pickup each tick and stops at the first operator wait,
// since steps after it run against a world an operator is about to create. A
// lane wait is not that boundary (the pools on both sides are the same), so a
// supply pickup after one is still examined. A dry anchor makes "the loop
// reached the pickup" unambiguous: widening a dry need returns a hold, and a
// loop that broke at the wait returns none.
//
// MUTATION: drop the `&& step.WaitKind != WaitKindLane` term; hold comes back
// nil.
func TestWiden_DoesNotStopAtALaneWait(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// A concrete supply anchor with NO bin of the payload: a dry pool.
	dry := &nodes.Node{Name: "WIDEN-DRY", Enabled: true}
	if err := db.CreateNode(dry); err != nil {
		t.Fatalf("create anchor: %v", err)
	}
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "widen-lane-wait"
		o.StationUID = "line-1"
		o.PayloadCode = sd.Payload.Code
		o.ProcessNode = sd.LineNode.Name
		o.DeliveryNode = sd.LineNode.Name
	})

	// The supply pickup sits AFTER a lane wait.
	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: "WIDEN-GATE", WaitKind: WaitKindLane, WaitLane: 5},
		{Action: protocol.ActionPickup, Node: dry.Name},
		{Action: protocol.ActionDropoff, Node: sd.LineNode.Name},
	}
	_, _, hold := d.widenSupplyPickups(order, steps)
	if hold == nil {
		t.Fatal("the supply pickup after a LANE wait was never examined — widening broke at the " +
			"wait. A lane wait separates two states of one corridor, not two states of the world: " +
			"the pools on both sides are the same, and stopping here re-opens SPR-74379 on every " +
			"spliced plan")
	}
}

// TestWiden_StillStopsAtAnOperatorWait is the narrowness assertion: the boundary
// that exists for a real reason is untouched.
//
// Same dry anchor, same position — only the wait's kind differs. A station's wait
// really does separate two worlds, so the steps behind it must not be judged
// against pools that have not been filled yet.
func TestWiden_StillStopsAtAnOperatorWait(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	dry := &nodes.Node{Name: "WIDEN2-DRY", Enabled: true}
	if err := db.CreateNode(dry); err != nil {
		t.Fatalf("create anchor: %v", err)
	}
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "widen-operator-wait"
		o.StationUID = "line-1"
		o.PayloadCode = sd.Payload.Code
		o.ProcessNode = sd.LineNode.Name
		o.DeliveryNode = sd.LineNode.Name
	})

	steps := []resolvedStep{
		{Action: protocol.ActionWait}, // the operator's, bare
		{Action: protocol.ActionPickup, Node: dry.Name},
		{Action: protocol.ActionDropoff, Node: sd.LineNode.Name},
	}
	_, _, hold := d.widenSupplyPickups(order, steps)
	if hold != nil {
		t.Fatalf("a supply pickup after an OPERATOR wait was examined and held (%+v). Those steps "+
			"execute against a world the station has not created yet; judging them against current "+
			"pools parks orders whose conditions resolve mid-flight", hold)
	}
}

// TestReResolve_StationWaitAtAGroupKeepsItsKind: a station wait whose node is
// an NGRP goes through the group arm of the re-resolve, and the rebuilt step
// keeps WaitKind, so the wait stays the station's by its tag rather than by
// the drain-window default (complex_steps.go).
func TestReResolve_StationWaitAtAGroupKeepsItsKind(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	if err != nil {
		t.Fatalf("get NGRP type: %v", err)
	}
	grp := &nodes.Node{Name: "SYN-WAIT-GRP", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	if err := db.CreateNode(grp); err != nil {
		t.Fatalf("create group: %v", err)
	}
	child := &nodes.Node{Name: "SYN-WAIT-SLOT", Enabled: true, ParentID: &grp.ID}
	if err := db.CreateNode(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: sd.StorageNode.Name},
		{Action: protocol.ActionWait, Node: grp.Name, WaitKind: WaitKindStation},
		{Action: protocol.ActionDropoff, Node: sd.LineNode.Name},
	}
	out, _, err := d.pure.ReComplexSteps(steps, plan.Need{PayloadCode: sd.Payload.Code, Asker: reservations.Anyone})
	if err != nil {
		t.Fatalf("ReComplexSteps: %v", err)
	}
	if out[1].WaitKind != WaitKindStation {
		t.Errorf("the station wait lost its kind in re-resolution: %+v", out[1])
	}
}
