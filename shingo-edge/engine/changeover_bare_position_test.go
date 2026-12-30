package engine

import (
	"fmt"
	"maps"
	"testing"

	"shingo/protocol"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// changeover_bare_position_test.go — a press with a bare position, changed
// over.
//
// The plan is the press's own swap whatever stands at it. Core leaves out the
// take-away at a bare front as it sends the robots, and fetches for a bare back
// from where the index leg's lift says (ElseFrom).

func seatsAt(empty ...string) func(string) NodeState {
	bare := map[string]bool{}
	for _, n := range empty {
		bare[n] = true
	}
	return func(n string) NodeState {
		if bare[n] {
			// Empty by the seat and by Core's record.
			return NodeState{Seat: SeatEmpty, Empty: true}
		}
		return NodeState{Seat: SeatBin}
	}
}

func planPress(state func(string) NodeState) map[string]ChangeoverSituation {
	from := crossModeFromPressIndex("PART-A", "FRONT", "BACK")
	to := crossModeFromPressIndex("PART-B", "FRONT", "BACK")
	// A produce press: a consume one changing part never shifts (rule 9).
	from.Role, to.Role = protocol.ClaimRoleProduce, protocol.ClaimRoleProduce
	diffs := []ChangeoverNodeDiff{{CoreNodeName: "FRONT", Situation: SituationSwap, FromClaim: &from, ToClaim: &to}}
	binTypes := map[string]string{"PART-A": "T1", "PART-B": "T1"} // one carrier: no bin-type split
	diffs = PlanPressPositions(diffs, ksCatalog(binTypes), state)
	diffs = applyAlreadyDone(diffs, state)
	out := map[string]ChangeoverSituation{}
	for _, d := range diffs {
		out[d.CoreNodeName] = d.Situation
	}
	return out
}

// TestChangeoverPress_IsOneSwapWhateverStandsAtIt: a press that shifts into the
// entering style is changed over by its own swap on every floor, and the plan is
// the same one: where a bin is missing is Core's to see as it sends the robots.
func TestChangeoverPress_IsOneSwapWhateverStandsAtIt(t *testing.T) {
	t.Parallel()
	want := map[string]ChangeoverSituation{"FRONT": SituationSwap}
	for name, seat := range map[string]func(string) NodeState{
		"every position held": seatsAt(),
		"seats unknown":       func(string) NodeState { return NodeState{} },
		"back bare":           seatsAt("BACK"),
		"front bare":          seatsAt("FRONT"),
		"both bare":           seatsAt("FRONT", "BACK"),
	} {
		if got := planPress(seat); !maps.Equal(got, want) {
			t.Errorf("%s: planned %v, want the press's own swap %v", name, got, want)
		}
	}
}

// TestPressIndex_TheLiftAtTheBackNamesWhereToFetch: the index leg's lift off the
// back asks for the entering style's bin and names its source, at a steady swap
// and at a changeover, for both roles, whoever refills the back. It names no
// kept spot: the spare there is the back's refill.
func TestPressIndex_TheLiftAtTheBackNamesWhereToFetch(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, by := range []protocol.RefillBy{protocol.RefillByClearingRobot, protocol.RefillByIndexRobot, protocol.RefillByOwnRobot} {
			from, to := pressClaim("LINE", "B", "PART-A"), pressClaim("LINE", "B", "PART-B")
			from.Role, to.Role, from.RefillBy, to.RefillBy = role, role, by, by
			from.InboundSource, to.InboundSource, to.KeepStagedNode = "OLD-SOURCE", "NEW-SOURCE", "SPOT"
			for moment, c := range map[string]struct {
				s    swap
				want protocol.ComplexOrderStep
			}{
				"steady": {normalSwap(&to), protocol.ComplexOrderStep{Action: "pickup", Node: "B", ElseFrom: "NEW-SOURCE", Takes: protocol.TakesNew}},
				"changeover": {swap{from: &from, to: &to, wait: readyWait},
					protocol.ComplexOrderStep{Action: "pickup", Node: "B", ElseFrom: "NEW-SOURCE", PayloadCode: "PART-B", Takes: protocol.TakesNew}},
			} {
				c.want.Empty = role == protocol.ClaimRoleProduce
				_, r2 := c.s.pressIndex()
				if r2[1] != c.want {
					t.Errorf("%s, %s, refilled by %q: the lift at the back is\n %+v\nwant\n %+v", role, moment, by, r2[1], c.want)
				}
			}
		}
	}
}

// TestChangeoverPress_AVacantOnDeckIsBroughtACarrierCoreSeesComing, per
// press-index mode: a changeover into a press whose on-deck is vacant plans,
// for each vacant dependent position, an order Core reads as coming to it.
// Core's vacant-pickup fallback asks orders.CarrierComingTo before it fetches
// (protocol.OrderPlacesBinAt over each live row, the asker's partner left out),
// so with the index leg's on-deck pickup naming no part it fetches no second
// carrier. An on-deck both presses name, whose seat cannot say, gets no plain
// order (the press's own swap carries it); one only the incoming press names is
// always brought its carrier.
func TestChangeoverPress_AVacantOnDeckIsBroughtACarrierCoreSeesComing(t *testing.T) {
	t.Parallel()
	type shape struct {
		name    string
		from    func(role protocol.ClaimRole, flip bool) processes.NodeClaim
		carrier map[string]string
		// cross: the outgoing style is not a press, so the on-deck positions
		// are the incoming press's alone.
		cross bool
	}
	press := func(part string) func(protocol.ClaimRole, bool) processes.NodeClaim {
		return func(role protocol.ClaimRole, flip bool) processes.NodeClaim {
			c := pressClaim("PRESS", "DECK", part)
			c.Role, c.RefillBy = role, refillFor(flip)
			return c
		}
	}
	tooling := func(role protocol.ClaimRole, flip bool) processes.NodeClaim {
		c := press("PART-A")(role, flip)
		c.ChangeoverEvacNodes = c.Positions()
		return c
	}
	crossFrom := func(mode protocol.SwapMode) func(protocol.ClaimRole, bool) processes.NodeClaim {
		return func(role protocol.ClaimRole, _ bool) processes.NodeClaim {
			c := crossModeNonPressIndex("PRESS", "PART-A", mode)
			c.Role = role
			return c
		}
	}
	same := map[string]string{"PART-A": "T1", "PART-B": "T1"}
	other := map[string]string{"PART-A": "T1", "PART-B": "T2"}
	shapes := []shape{
		{"press to press, one carrier", press("PART-A"), same, false},
		{"press to press, another carrier", press("PART-A"), other, false},
		{"press to press, tooling", tooling, same, false},
		{"two_robot to press", crossFrom(protocol.SwapModeTwoRobot), same, true},
		{"single_robot to press", crossFrom(protocol.SwapModeSingleRobot), same, true},
	}
	for _, sh := range shapes {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
			for _, flip := range []bool{false, true} {
				from := sh.from(role, flip)
				to := press("PART-B")(role, flip)
				to.InboundStaging = "IN-STAGE"
				deps := to.DependentPositions()
				name := fmt.Sprintf("%s/%s/flip=%v/positions=%d", sh.name, role, flip, 1+len(deps))
				for _, vacant := range append([][]string{{}}, vacantSets(deps)...) {
					seat := map[string]Seat{"PRESS": SeatBin}
					for _, d := range deps {
						seat[d] = SeatUnknown
					}
					for _, v := range vacant {
						seat[v] = SeatEmpty
					}
					plan := toolingTestPlanSeated(t, []processes.NodeClaim{from}, []processes.NodeClaim{to},
						sh.carrier, seats(seat), append([]string{"PRESS"}, deps...)...)
					brought := vacant
					if sh.cross {
						brought = deps
					}
					assertVacantOnDeckBrought(t, fmt.Sprintf("%s/vacant=%v", name, vacant), plan, deps, brought)
				}
			}
		}
	}
}

// vacantSets is every non-empty subset of the dependent positions.
func vacantSets(deps []string) [][]string {
	var out [][]string
	for mask := 1; mask < 1<<len(deps); mask++ {
		var set []string
		for i, d := range deps {
			if mask&(1<<i) != 0 {
				set = append(set, d)
			}
		}
		out = append(out, set)
	}
	return out
}

// assertVacantOnDeckBrought says, of a changeover plan, that each dependent
// position in vacant (those to be brought a carrier) has an order Core reads as
// coming to it; with none to bring (a seat that cannot say on a press both
// styles run), that no plain order is brought to any of them.
func assertVacantOnDeckBrought(t *testing.T, name string, plan changeover.Plan, deps, vacant []string) {
	t.Helper()
	type row struct {
		orderType protocol.OrderType
		steps     []protocol.ComplexOrderStep
		delivery  string
	}
	var rows []row
	for _, a := range plan.Actions {
		if a.Err != nil {
			t.Fatalf("%s: %s: %v", name, a.CoreNodeName, a.Err)
		}
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			switch {
			case spec == nil:
			case spec.Retrieve != nil:
				ot := protocol.OrderTypeRetrieve
				if spec.Retrieve.RetrieveEmpty {
					ot = protocol.OrderTypeRetrieveEmpty
				}
				rows = append(rows, row{ot, nil, spec.Retrieve.DeliveryNode})
			case spec.Complex != nil:
				rows = append(rows, row{protocol.OrderTypeComplex, spec.Complex.Steps, spec.Complex.DeliveryNode})
			}
		}
	}
	for _, v := range vacant {
		coming := 0
		for _, r := range rows {
			if protocol.OrderPlacesBinAt(r.orderType, r.steps, r.delivery, v) {
				coming++
			}
		}
		if coming == 0 {
			t.Errorf("%s: nothing Core reads as coming to the vacant %s; the fallback would fetch one (orders %+v)",
				name, v, rows)
		}
	}
	if len(vacant) > 0 {
		return
	}
	for _, d := range deps {
		for _, r := range rows {
			if r.orderType != protocol.OrderTypeComplex && r.delivery == d {
				t.Errorf("%s: a seat that cannot say is brought a plain order at %s: an Add the press's own swap "+
					"would collide with", name, d)
			}
		}
	}
}
