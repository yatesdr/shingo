package engine

import (
	"reflect"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// A KEEP-STAGED NODE, IN EVERY MODE.
//
// A line that keeps a spot sends the same swap as one that does not, step for
// step: every new bin is fetched from the inbound source, and the fetch names
// the spot (SpareNode). Core takes the bin standing there as it sends the
// robots. Steady state and changeover, both roles, every refill and geometry.

const everyModeSpot = "KS-SPOT"

func withSpot(c *processes.NodeClaim) *processes.NodeClaim {
	k := *c
	k.KeepStagedNode = everyModeSpot
	return &k
}

// assertOnlyTheFetchNamesTheSpot compares the legs built for a claim with no
// spot with those built with one: the one pickup at the inbound source names the
// spot, and nothing else differs.
func assertOnlyTheFetchNamesTheSpot(t *testing.T, what string, plain, kept [][]protocol.ComplexOrderStep, claim *processes.NodeClaim) {
	t.Helper()
	want, named := make([][]protocol.ComplexOrderStep, len(plain)), 0
	for i, leg := range plain {
		want[i] = slices.Clone(leg)
		for j := range want[i] {
			if s := &want[i][j]; s.Action == protocol.ActionPickup && s.Node == claim.InboundSource {
				s.SpareNode = everyModeSpot
				named++
			}
		}
	}
	if named != 1 {
		t.Fatalf("%s: %d fetches from %s without a spot, want 1: %+v", what, named, claim.InboundSource, plain)
	}
	if !reflect.DeepEqual(kept, want) {
		t.Errorf("%s: with a spot named\n %+v\nwant\n %+v", what, kept, want)
	}
}

func TestKeepStagedNode_OnlyTheFetchNamesTheSpot(t *testing.T) {
	t.Parallel()
	node := processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			noHop := mode == protocol.SwapModeSequential || mode == protocol.SwapModeTwoRobotPressIndex
			for _, v := range goldenVariants(mode) {
				claim := func(payload string) *processes.NodeClaim {
					c := goldenClaim(role, mode, payload, v.flip)
					if noHop {
						c.InboundStaging, c.OutboundStaging = "", ""
					} else {
						c.InboundStaging = everyModeSpot
					}
					return c
				}
				what := string(role) + "/" + string(mode) + "/" + v.name
				steady := func(c *processes.NodeClaim) [][]protocol.ComplexOrderStep {
					d, err := BuildSwapDispatch(&node, c)
					testutil.MustNoErr(t, err, what)
					legs := [][]protocol.ComplexOrderStep{d.steps(0), d.steps(1)}
					if mode == protocol.SwapModeSequential {
						legs = append(legs, BuildSequentialBackfillSteps(c))
					}
					return legs
				}
				run := claim("P-RUN")
				assertOnlyTheFetchNamesTheSpot(t, what+" steady", steady(run), steady(withSpot(run)), run)

				changeover := func(to *processes.NodeClaim, tool toolingChangeover) [][]protocol.ComplexOrderStep {
					plan := BuildChangeoverPlan([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap,
						FromClaim: claim("P-FROM"), ToClaim: to}}, []processes.Node{node}, false, nil, tool, changeoverPlaces{})
					var legs [][]protocol.ComplexOrderStep
					for _, a := range plan.Actions {
						testutil.MustNoErr(t, a.Err, what)
						legs = append(legs, specSteps(a.SupplyOrder), specSteps(a.EvacOrder))
					}
					return legs
				}
				to := claim("P-TO")
				assertOnlyTheFetchNamesTheSpot(t, what+" changeover", changeover(to, toolingChangeover{}),
					changeover(withSpot(to), toolingChangeover{}), to)
			}
		}
	}
}

// THE SPOT COSTS NO ROUND TRIP, IN ANY MODE. A request does not read its spot,
// so a line that names one takes exactly the Core round trips the same line
// takes without one: on a line holding a bin and on a bare line, every swap
// mode, both roles.
func TestKeepStagedNode_TheSpotCostsNoRoundTrip(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			for _, vacantLine := range []bool{false, true} {
				name := string(role) + "/" + string(mode)
				if vacantLine {
					name += "/bare line"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					trips := map[bool]int{}
					for _, kept := range []bool{false, true} {
						w := newButtonWorld(t, role, mode)
						if vacantLine {
							w.bare(ksLine)
						}
						if kept {
							_, err := w.db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node=?`, ksSpot)
							testutil.MustNoErr(t, err, "name the spot")
						}
						door := doorMaterial
						if role == protocol.ClaimRoleProduce {
							door = doorProduce
						}
						got := w.press(door)
						if got.refused != "" {
							t.Fatalf("kept=%v: refused: %s", kept, got.refused)
						}
						trips[kept] = got.trips
						t.Logf("kept=%v: %d Core round trip(s), %d leg(s), %d to the line", kept, got.trips, got.legs, got.toLine)
					}
					if trips[true] != trips[false] {
						t.Errorf("Core round trips: %d with a spot, %d without", trips[true], trips[false])
					}
				})
			}
		}
	}
}
