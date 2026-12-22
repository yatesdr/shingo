package engine

import (
	"maps"
	"testing"

	"shingoedge/store/processes"
)

// changeover_press_positions_test.go — every position of a press, either
// style's, planned by one rule: a position only the incoming style uses gets its
// own whole swap, whatever is known to stand there.

// plannedPress runs the changeover's press passes and the node-state pass as
// planChangeover runs them, and answers each node's situation.
func plannedPress(from, to []processes.NodeClaim, binTypes map[string]string,
	state func(string) NodeState) map[string]ChangeoverSituation {
	diffs := PlanPressPositions(DiffStyleClaims(from, to), ksCatalog(binTypes), state)
	diffs = ApplyAlreadyDone(diffs, state)
	out := map[string]ChangeoverSituation{}
	for _, d := range diffs {
		out[d.CoreNodeName] = d.Situation
	}
	return out
}

// seatOnly answers seat at the named nodes and SeatUnknown elsewhere.
func seatOnly(seat Seat, names ...string) func(string) NodeState {
	return func(n string) NodeState {
		for _, name := range names {
			if n == name {
				return NodeState{Seat: seat}
			}
		}
		return NodeState{}
	}
}

// TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays: a press moved to
// other nodes (the old style on one front and back, the new style on another).
// Each new position is swapped as its own, a bin known there or not: a stray is
// taken out, and Core leaves the take-away out at a bare one.
//
// Scar: a new position was delivered to unless a bin was known to stand there,
// and a copy that did not know of the stray sent a bin onto it.
func TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays(t *testing.T) {
	t.Parallel()
	from := pressClaim("PLN_001", "PLN_002", "PART-A")
	to := pressClaim("PLN_005", "PLN_006", "PART-A")
	binTypes := map[string]string{"PART-A": "BIG"}
	want := map[string]ChangeoverSituation{"PLN_001": SituationDrop, "PLN_002": SituationDrop,
		"PLN_005": SituationSwap, "PLN_006": SituationSwap}
	for _, c := range []struct {
		name  string
		state func(string) NodeState
	}{
		{"no seat read", nil},
		{"never a bin recorded", seatOnly(SeatUnknown)},
		{"Core reads no bin at either", func(n string) NodeState {
			return NodeState{Seat: SeatEmpty, Empty: n == "PLN_005" || n == "PLN_006"}
		}},
		{"a bin on the new back", seatOnly(SeatBin, "PLN_006")},
		{"a bin on the new front", seatOnly(SeatBin, "PLN_005")},
	} {
		if got := plannedPress([]processes.NodeClaim{from}, []processes.NodeClaim{to}, binTypes, c.state); !maps.Equal(got, want) {
			t.Errorf("%s: planned %v, want %v", c.name, got, want)
		}
	}
}
