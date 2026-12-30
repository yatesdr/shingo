package domain

import (
	"testing"

	"shingo/protocol"
)

// TestHoldsBin: a wait for the station that a robot stands through with a bin on
// it takes the node, whoever wrote the plan. A wait in front of the lift, one after
// the bin was set down, and one Core releases do not.
// MUTATION: look for any lift before the wait and not the last thing done; the robot
// that set its bin down on the staging reads as holding one.
func TestHoldsBin(t *testing.T) {
	t.Parallel()
	const pick, drop, wait = protocol.ActionPickup, protocol.ActionDropoff, protocol.ActionWait
	for _, c := range []struct {
		name  string
		steps []PlanStep
		at    int
		want  bool
	}{
		{"fetched and held", []PlanStep{{Action: pick, Node: "IN"}, {Action: wait, Node: "S", WaitKind: protocol.WaitKindStation}}, 1, true},
		{"from a station that says no kind", []PlanStep{{Action: pick, Node: "IN"}, {Action: wait, Node: "S"}}, 1, true},
		{"held at a second wait", []PlanStep{{Action: pick, Node: "IN"}, {Action: wait, Node: "S"}, {Action: wait, Node: "S"}}, 2, true},
		{"before the lift", []PlanStep{{Action: wait, Node: "IN"}, {Action: pick, Node: "IN"}}, 0, false},
		{"after the set-down", []PlanStep{{Action: pick, Node: "IN"}, {Action: drop, Node: "S"}, {Action: wait, Node: "S"}}, 2, false},
		{"lifted again", []PlanStep{{Action: pick, Node: "IN"}, {Action: drop, Node: "S"}, {Action: pick, Node: "S"}, {Action: wait, Node: "S"}}, 3, true},
		{"at a lane's gate", []PlanStep{{Action: pick, Node: "IN"}, {Action: wait, Node: "S", WaitKind: protocol.WaitKindLane}}, 1, false},
		{"where it is, nowhere named", []PlanStep{{Action: pick, Node: "IN"}, {Action: wait}}, 1, false},
		{"no wait", []PlanStep{{Action: pick, Node: "IN"}, {Action: drop, Node: "S"}}, 1, false},
	} {
		if got := HoldsBin(c.steps, c.at); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
