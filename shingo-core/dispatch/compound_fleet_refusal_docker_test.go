//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestCompound_FleetRefusalParksTheLegAndKeepsTheDemand pins that a dig leg the
// fleet will not take waits rather than kill the line's demand: a failed leg fails
// its parent through HandleChildOrderFailure, and the parent is the demand. It
// asserts the recovery, not the park: (a) leg and parent not failed, (b) the leg
// not stranded at `dispatched`, (c) the fleet-refused cause, and (d) the dig goes
// out once the fleet is willing, since a test ending at "not failed" stays green
// while a leg sits unreachable.
//
// MUTATION: drop the DemoteAfterFleetRefusal call in parkLegOnFleetRefusal:
// (b) the leg strands and (d) never dispatches.
func TestCompound_FleetRefusalParksTheLegAndKeepsTheDemand(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "FLEETREFUSE")

	// The fleet is refusing everything, which is what a disconnected or saturated
	// RDS looks like from Core.
	backend := testdb.NewFailingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	if err := d.AdvanceCompoundOrder(parent.ID); err != nil {
		t.Fatalf("advance (fleet refusing): %v", err)
	}

	leg, err := db.GetOrder(children[0].ID)
	if err != nil {
		t.Fatalf("get leg: %v", err)
	}
	par, err := db.GetOrder(parent.ID)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}

	// (a) THE DEMAND SURVIVES. This is the whole finding: neither the leg nor the
	// parent may be terminal because a robot system was busy.
	if protocol.IsTerminal(leg.Status) {
		t.Errorf("leg status = %s — a fleet refusal terminated a dig leg. Congestion in the robot "+
			"system is not a fault in the plan, and a terminal leg fails the parent, which is the "+
			"line's demand", leg.Status)
	}
	if protocol.IsTerminal(par.Status) {
		t.Fatalf("parent status = %s — the demand was killed by a fleet refusal. This is the "+
			"wait-not-fail rule broken on the path that can least afford it", par.Status)
	}

	// (b) THE CLAIM IS UNDONE. handoverToFleet CASes the leg to `dispatched`
	// before it calls the fleet and leaves it there for its caller to dispose of.
	// A leg left at `dispatched` with no vendor order is tracked by nothing,
	// selected by no re-drive, and ended by no timer — it stays until a person
	// finds it.
	if leg.Status == StatusDispatched {
		t.Errorf("leg is stranded at `dispatched` with vendor %q — the fleet never took it, so the "+
			"claim must be rolled back or nothing will ever look at this leg again", leg.VendorOrderID)
	}
	if leg.VendorOrderID != "" {
		t.Errorf("leg carries vendor order %q after a refused create", leg.VendorOrderID)
	}

	// (c) THE WAIT IS READABLE. An engineer grouping by queue_cause must see this
	// as the same condition the plain path already reports, not as a new one.
	if leg.QueueCause != string(CauseFleetRefusedCreate) {
		t.Errorf("queue_cause = %q, want %q — the row must say the fleet refused, in the same "+
			"spelling fulfillment writes for the plain path", leg.QueueCause, CauseFleetRefusedCreate)
	}
	if leg.QueueCode != string(protocol.QueueFleetUnavailable) {
		t.Errorf("queue_code = %q, want %q", leg.QueueCode, protocol.QueueFleetUnavailable)
	}

	// (d) THE FLEET BECOMES WILLING AND THE DIG GOES OUT. The releaser is the one
	// that already exists — a lane-clearing event re-drives held legs — and it can
	// only find this leg because the re-drive population is "not yet handed to the
	// fleet" (orders.AwaitingFleetSQL) rather than `status='pending'`.
	backend.SetFail(false)
	d.RedriveHeldCompoundLegs(lane)

	if !inFlight(t, db, children[0].ID) {
		after, err := db.GetOrder(children[0].ID)
		testutil.MustNoErr(t, err, "db.GetOrder(children[0].ID)")
		t.Fatalf("the parked leg never went out after the fleet became willing — status %s, "+
			"vendor %q. A leg claimed but unsent is invisible to a re-drive keyed on `pending`",
			after.Status, after.VendorOrderID)
	}

	// The cause does not outlive the wait.
	out, err := db.GetOrder(children[0].ID)
	if err != nil {
		t.Fatalf("get dispatched leg: %v", err)
	}
	if out.QueueCode != "" || out.QueueCause != "" {
		t.Errorf("dispatched leg still carries queue_code=%q queue_cause=%q; want both cleared",
			out.QueueCode, out.QueueCause)
	}
}
