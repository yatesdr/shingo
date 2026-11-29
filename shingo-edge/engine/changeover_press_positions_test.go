package engine

import (
	"strings"
	"testing"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// changeover_press_positions_test.go — every position of a press, either
// style's, planned by one rule: a position only the incoming style uses is a
// plain delivery unless a bin is known to stand there.

// plannedPress runs the changeover's press passes and the node-state pass as
// planChangeover runs them, and answers each node's situation.
func plannedPress(from, to []processes.NodeClaim, binTypes map[string]string,
	state func(string) NodeState) map[string]ChangeoverSituation {
	diffs := PlanPressPositions(DiffStyleClaims(from, to), binTypes, state)
	diffs = ApplyNodeState(diffs, state)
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

// TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound: a press
// moved to other nodes (the disjoint shape: the old style on one front and
// back, the new style on another). The new back has never had a carrier leave
// it, so its seat is unknown, and it is an Add: a swap there lifts first, and at
// Core a lift at a node with nothing on it holds the swap's reserve with no
// limit. Only a bin known to be bound there makes it the swap.
func TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound(t *testing.T) {
	t.Parallel()
	from := pressClaim("PLN_001", "PLN_002", "PART-A")
	to := pressClaim("PLN_005", "PLN_006", "PART-A")
	binTypes := map[string]string{"PART-A": "BIG"}
	for _, c := range []struct {
		name  string
		state func(string) NodeState
		back  ChangeoverSituation
		front ChangeoverSituation
	}{
		{"no seat read", nil, SituationAdd, SituationAdd},
		{"seats unknown: never a carrier recorded", seatOnly(SeatUnknown), SituationAdd, SituationAdd},
		{"the new back's carrier recorded gone", seatOnly(SeatEmpty, "PLN_006"), SituationAdd, SituationAdd},
		{"a bin bound on the new back", seatOnly(SeatBin, "PLN_006"), SituationSwap, SituationAdd},
		{"a bin bound on the new front", seatOnly(SeatBin, "PLN_005"), SituationAdd, SituationSwap},
	} {
		got := plannedPress([]processes.NodeClaim{from}, []processes.NodeClaim{to}, binTypes, c.state)
		want := map[string]ChangeoverSituation{"PLN_001": SituationDrop, "PLN_002": SituationDrop,
			"PLN_005": c.front, "PLN_006": c.back}
		if len(got) != len(want) {
			t.Errorf("%s: planned %v, want %v", c.name, got, want)
			continue
		}
		for n, s := range want {
			if got[n] != s {
				t.Errorf("%s: %s planned %s, want %s (all: %v)", c.name, n, got[n], s, got)
			}
		}
	}
}

// TestPressPositions_ANewPositionReadsCoresRecord (brief M, the owner's second
// answers 3a and 3b, 2026-11-28): a position only the entering style uses (an
// entering Index press's own front that no leaving claim stands on, and its
// back) is asked the one answer to "is there a bin on this node" (binOnNode,
// through the plan's node state): Core's record reading no bin plans the
// delivery, a bin the per-position swap, whatever the seat says. Where the
// Edge's copy cannot answer (no row, not current, a name Core's node list does
// not know) it plans as it did before, from the seat: the delivery, and the
// swap only when a bin is bound there (TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound).
//
// RED at 677442b9 for "Core: a bin, the carrier departed" (planned the
// delivery onto Core's bin) and "Core: no bin, a bin bound" (planned a lift at a
// node Core reads empty).
func TestPressPositions_ANewPositionReadsCoresRecord(t *testing.T) {
	t.Parallel()
	seats := []struct {
		name  string
		bound bool
		seat  func(t *testing.T, eng *Engine, nodeID int64)
	}{
		{"the carrier departed", false, func(t *testing.T, eng *Engine, nodeID int64) {
			binSeat(t, eng.db, nodeID, nil, string(domain.CarrierDeparted), 0)
		}},
		{"a bin bound", true, func(t *testing.T, eng *Engine, nodeID int64) {
			binSeat(t, eng.db, nodeID, domain.Ptr(int64(7)), "", 0)
		}},
	}
	for _, rec := range binRecords {
		t.Run(rec.name, func(t *testing.T) {
			t.Parallel()
			eng, _, processID, node := binOnNodeFixture(t, rec)
			for _, s := range seats {
				s.seat(t, eng, node.ID)
				want := SituationAdd
				if rec.answers && rec.rows[0].Occupied || !rec.answers && s.bound {
					want = SituationSwap
				}
				for _, at := range []struct{ name, front, back string }{
					{"its own front", "N", "N_B"}, {"its back", "M", "N"},
				} {
					if got := enteringOnlyPlan(t, eng.nodeStateAt(processID), at.front, at.back)["N"]; got != want {
						t.Errorf("%s, %s: the entering press's position N (%s) planned %s, want %s",
							rec.name, s.name, at.name, got, want)
					}
				}
			}
		})
	}
}

// TestPressPositions_TheNewBackGetsNoLift: the orders the planner builds for
// the disjoint shape with nothing known on the new back never pick up there.
func TestPressPositions_TheNewBackGetsNoLift(t *testing.T) {
	t.Parallel()
	from := pressClaim("PLN_001", "PLN_002", "PART-A")
	to := pressClaim("PLN_005", "PLN_006", "PART-A")
	plan := toolingTestPlanSeated(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
		map[string]string{"PART-A": "BIG"}, seatOnly(SeatUnknown), "PLN_001", "PLN_002", "PLN_005", "PLN_006")
	a := actionFor(t, plan, "PLN_006")
	if a.Situation != string(SituationAdd) {
		t.Errorf("PLN_006 planned %s, want add", a.Situation)
	}
	if got := allSteps(a); strings.Contains(got, "pickup@PLN_006") {
		t.Errorf("PLN_006's order lifts at a position nothing is known to stand on: %s", got)
	}
}
