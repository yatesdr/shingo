package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// deliverLegWithSteps creates a complex order carrying the given steps against
// nodeID and emits its OrderDelivered with NO per-bin id — the F1b backstop's
// entry condition. Returns the alarms the handler raised.
func deliverLegWithSteps(t *testing.T, steps []protocol.ComplexOrderStep) []DeliveredNotBoundEvent {
	t.Helper()
	return deliverLegWithStepsAndBin(t, steps, "", nil)
}

// deliverLegWithStepsAndBin is deliverLegWithSteps for a leg stored with
// deliveryNode whose delivered names binID (nil: no per-bin id), at an empty
// seat at PRESS.
func deliverLegWithStepsAndBin(t *testing.T, steps []protocol.ComplexOrderStep, deliveryNode string, binID *int64) []DeliveredNotBoundEvent {
	t.Helper()
	db := testEngineDB(t)
	nodeID, _, _ := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	alarms := captureDeliveredNotBound(eng)

	leg := mkSwapLeg(t, db, nodeID, "uuid-f1b-leg", steps, deliveryNode)

	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID:       leg.ID,
		OrderUUID:     leg.UUID,
		OrderType:     protocol.OrderTypeComplex,
		ProcessNodeID: &nodeID,
		BinID:         binID,
		DeliveryNode:  deliveryNode,
		FromNotice:    binID != nil,
	}})
	return *alarms
}

// TestF1bBackstop_PressIndexR1IsSilent is the false-alarm fix.
//
// A press-index R1 lifts the full tote off the press and sets its two carried
// bins down at OUT and at the index position — neither of them at the process
// node the order names. Core correctly ships BinID nil, and before this fix the
// backstop alarmed on it, telling the operator to "Record Count to bind" a bin
// that was never coming. Every produce swap the plant runs raised one.
func TestF1bBackstop_PressIndexR1IsSilent(t *testing.T) {
	t.Parallel()
	// wait(PRESS) pickup(PRESS) dropoff(MARKET) pickup(IN-STAGING) dropoff(INDEX-B)
	// — the builder's R1 shape. Nothing comes to rest at PRESS.
	r1 := []protocol.ComplexOrderStep{
		{Action: protocol.ActionWait, Node: "PRESS"},
		{Action: protocol.ActionPickup, Node: "PRESS"},
		{Action: protocol.ActionDropoff, Node: "MARKET"},
		{Action: protocol.ActionPickup, Node: "IN-STAGING"},
		{Action: protocol.ActionDropoff, Node: "INDEX-B"},
	}
	if alarms := deliverLegWithSteps(t, r1); len(alarms) != 0 {
		t.Fatalf("press-index R1 raised %d alarm(s), want 0 — the leg leaves no bin at PRESS, so a nil bin id is the plan working: %+v",
			len(alarms), alarms)
	}
}

// The other half, and the reason this cannot be a blanket silence: when the leg
// WAS going to leave a bin at the node and none resolved, that is the real
// SNF3-shaped gap the backstop exists for. It must still alarm.
func TestF1bBackstop_SupplyLegWithNoBinStillAlarms(t *testing.T) {
	t.Parallel()
	// wait(INDEX-B) pickup(INDEX-B) dropoff(PRESS) — the R2 supply shape. A bin
	// was due at PRESS and none resolved.
	r2 := []protocol.ComplexOrderStep{
		{Action: protocol.ActionWait, Node: "INDEX-B"},
		{Action: protocol.ActionPickup, Node: "INDEX-B"},
		{Action: protocol.ActionDropoff, Node: "PRESS"},
	}
	alarms := deliverLegWithSteps(t, r2)
	if len(alarms) != 1 {
		t.Fatalf("supply leg raised %d alarm(s), want 1 — a bin was due at PRESS and none resolved: %+v",
			len(alarms), alarms)
	}
	if alarms[0].CoreNodeName != "PRESS" {
		t.Errorf("alarm node = %q, want PRESS", alarms[0].CoreNodeName)
	}
}

// A flipped R2 sets a bin on the press and then carries on to refill the back,
// so its LAST dropoff is not the press. Keying the silence on "where does the
// leg end" instead of "where does the bin come to rest" would swallow this one
// — and this is the leg that genuinely supplies the press.
func TestF1bBackstop_AFlippedR2StillAlarms(t *testing.T) {
	t.Parallel()
	r2 := []protocol.ComplexOrderStep{
		{Action: protocol.ActionWait, Node: "INDEX-B"},
		{Action: protocol.ActionPickup, Node: "INDEX-B"},
		{Action: protocol.ActionDropoff, Node: "PRESS"},
		{Action: protocol.ActionPickup, Node: "MARKET-EMPTIES"},
		{Action: protocol.ActionDropoff, Node: "INDEX-B"},
	}
	if alarms := deliverLegWithSteps(t, r2); len(alarms) != 1 {
		t.Fatalf("a flipped R2 raised %d alarm(s), want 1 — it leaves a bin ON the press even though it ends at the back: %+v",
			len(alarms), alarms)
	}
}

// A leg that sets a bin down at the press and takes it away again leaves
// nothing there, so it is silent — the "no LATER pickup" half of the
// predicate, pinned so a simplification to "has any dropoff here" is caught.
func TestF1bBackstop_DropoffThenPickupIsSilent(t *testing.T) {
	t.Parallel()
	steps := []protocol.ComplexOrderStep{
		{Action: protocol.ActionDropoff, Node: "PRESS"},
		{Action: protocol.ActionPickup, Node: "PRESS"},
		{Action: protocol.ActionDropoff, Node: "MARKET"},
	}
	if alarms := deliverLegWithSteps(t, steps); len(alarms) != 0 {
		t.Fatalf("a bin set down and taken away again leaves nothing at PRESS; got %d alarm(s): %+v", len(alarms), alarms)
	}
}

// Every uncertain answer keeps the alarm. An order with no steps at all is a
// SIMPLE order, where a missing bin id is exactly the gap the backstop was
// written for — a check that cannot tell whether a bin was due must not report
// "nothing to see".
func TestF1bBackstop_NoStepsStillAlarms(t *testing.T) {
	t.Parallel()
	if alarms := deliverLegWithSteps(t, nil); len(alarms) != 1 {
		t.Fatalf("an order with no steps raised %d alarm(s), want 1 — undecidable must not silence: %+v",
			len(alarms), alarms)
	}
}

// TestDeliveredCheck_AComplexLegIsJudgedByItsStoredStepsLastDropoff: a complex
// leg's delivered that names a bin is checked against the seat only when the
// last dropoff of the steps this Edge stores is the seat (deliveredAtNode); its
// delivery_node is not read. An empty seat then raises the alarm (and the seat
// repair ask). The steps are the Edge's own copy, written at creation; a leg
// whose stored last dropoff is elsewhere is not checked, whatever its
// delivery_node says and whether or not it set a bin on the seat on the way.
//
// Scar: edge-engine-wiring-delivered-complex-dest
func TestDeliveredCheck_AComplexLegIsJudgedByItsStoredStepsLastDropoff(t *testing.T) {
	t.Parallel()
	bin := int64(7701)
	for _, c := range []struct {
		name         string
		steps        []protocol.ComplexOrderStep
		deliveryNode string
		alarms       int
	}{
		{"the stored steps end with a dropoff at the seat", []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "IN-STAGING"},
			{Action: protocol.ActionDropoff, Node: "PRESS"},
		}, "PRESS", 1},
		{"the stored steps end at the seat, the delivery_node blank", []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "IN-STAGING"},
			{Action: protocol.ActionDropoff, Node: "PRESS"},
		}, "", 1},
		{"the stored steps end elsewhere, the delivery_node the seat", []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "MARKET-EMPTIES"},
			{Action: protocol.ActionDropoff, Node: "IN-STAGING"},
			{Action: protocol.ActionWait, Node: "IN-STAGING"},
			{Action: protocol.ActionPickup, Node: "IN-STAGING"},
			{Action: protocol.ActionDropoff, Node: "MARKET"},
		}, "PRESS", 0},
		{"the stored steps set a bin on the seat, then end elsewhere", []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "INDEX-B"},
			{Action: protocol.ActionDropoff, Node: "PRESS"},
			{Action: protocol.ActionPickup, Node: "MARKET-EMPTIES"},
			{Action: protocol.ActionDropoff, Node: "INDEX-B"},
		}, "PRESS", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			alarms := deliverLegWithStepsAndBin(t, c.steps, c.deliveryNode, &bin)
			if len(alarms) != c.alarms {
				t.Fatalf("%d alarm(s), want %d: %+v", len(alarms), c.alarms, alarms)
			}
			for _, a := range alarms {
				if a.CoreNodeName != "PRESS" {
					t.Errorf("alarm node = %q, want PRESS", a.CoreNodeName)
				}
			}
		})
	}
}
