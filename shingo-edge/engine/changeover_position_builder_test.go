package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// stepTrace renders a step list as "action@node" so an assertion failure shows
// the whole choreography instead of one mismatched index.
func stepTrace(steps []protocol.ComplexOrderStep) string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		n := s.Node
		if n == "" {
			n = "-"
		}
		out = append(out, string(s.Action)+"@"+n)
	}
	return strings.Join(out, " ")
}

// positionPress is a marked press's two claims, the leaving one marking its
// back, PRESS_B; the planner plans the position from the claims synthesized
// there (clearingAction).
func positionPress() (from, to *processes.NodeClaim) {
	from = &processes.NodeClaim{
		CoreNodeName:        "PRESS",
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "PART-A",
		PairedCoreNode:      "PRESS_B",
		OutboundDestination: "MARKET",
		ChangeoverEvacNodes: []string{"PRESS_B"},
	}
	to = &processes.NodeClaim{
		CoreNodeName:   "PRESS",
		Role:           protocol.ClaimRoleProduce,
		SwapMode:       protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:    "PART-B",
		PairedCoreNode: "PRESS_B",
		InboundSource:  "EMPTIES",
		InboundStaging: "IN-STAGE",
	}
	return from, to
}

func positionSteps(t *testing.T, from, to *processes.NodeClaim, position string) []protocol.ComplexOrderStep {
	t.Helper()
	a := clearingAction(from, to, position, "IN-STAGE")
	if a.SupplyOrder == nil || a.SupplyOrder.Complex == nil {
		t.Fatalf("position %s got no complex supply order", position)
	}
	return a.SupplyOrder.Complex.Steps
}

// The staged shape: lift the blocking bin off the position, get it off the line
// to the outgoing claim's ordinary destination, fetch the replacement, PARK AT
// STAGING holding it, and deliver on release. A tool change has no destination
// of its own: its clearance is the cell's ordinary setup.
func TestToolChangeTrip_Shape(t *testing.T) {
	t.Parallel()
	from, to := positionPress()
	a := clearingAction(from, to, "PRESS_B", "IN-STAGE")

	want := "pickup@PRESS_B dropoff@MARKET pickup@EMPTIES wait@IN-STAGE dropoff@PRESS_B"
	if got := stepTrace(a.SupplyOrder.Complex.Steps); got != want {
		t.Errorf("steps =\n  %s\nwant\n  %s", got, want)
	}
	if a.EvacOrder != nil {
		t.Error("a position's trip is one robot's one order; it has an evac order too")
	}
	// The order opens by lifting the OLD bin, so it must carry the from-style
	// payload — otherwise the pickup filters for the new payload and finds
	// nothing at the position (the ALN_001 shape).
	if got := a.SupplyOrder.Complex.PayloadCode; got != "PART-A" {
		t.Errorf("PayloadCode = %q, want the FROM-style PART-A", got)
	}
	if a.LogTag != "evacuate_staged_position" {
		t.Errorf("LogTag = %q, want evacuate_staged_position", a.LogTag)
	}
}

// A produce position's replacement is a fresh EMPTY carrier. Without the flag the
// dispatch hunts a full payload-matched bin in the empties pool and fails.
func TestToolChangeTrip_ProduceFetchesAnEmpty(t *testing.T) {
	t.Parallel()
	from, to := positionPress()
	var found bool
	for _, s := range positionSteps(t, from, to, "PRESS_B") {
		if s.Action == protocol.ActionPickup && s.Node == "EMPTIES" {
			found = true
			if !s.Empty {
				t.Error("the InboundSource pickup on a produce position must be flagged Empty")
			}
		}
	}
	if !found {
		t.Fatal("no pickup at the inbound source")
	}

	// A consume position pulls a full bin, so the flag must NOT be set — otherwise
	// it fetches an empty carrier onto a line that needs parts.
	toConsume := *to
	toConsume.Role = protocol.ClaimRoleConsume
	for _, s := range positionSteps(t, from, &toConsume, "PRESS_B") {
		if s.Action == protocol.ActionPickup && s.Node == "EMPTIES" && s.Empty {
			t.Error("a consume position must fetch a FULL bin, not an empty carrier")
		}
	}
}
