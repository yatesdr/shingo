package engine

import (
	"encoding/json"
	"shingoedge/release"
	"shingoedge/store/orders"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// dependent_positions_test.go — "which positions does this swap depend on".
//
// NodeClaim.DependentPositions answers it for the sites that wrote "if the
// claim is press-index, its ExtensionPositions()", or the front plus that
// pair. Each site's answer is held here over the claims that tell a gated
// answer from an ungated one: a 3- and a 2-position press, a two_robot claim
// carrying a stale paired node, and a sequential claim (which must name its
// partner in PairedCoreNode).

func staleTwoRobotClaim() *processes.NodeClaim {
	return &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: protocol.SwapModeTwoRobot,
		PairedCoreNode: "B"}
}

func sequentialPartnerClaim() *processes.NodeClaim {
	return &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: protocol.SwapModeSequential, PairedCoreNode: "B"}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// TestDependentPositionSites_AnswerAsAtTheBase pins every replaced site's answer.
func TestDependentPositionSites_AnswerAsAtTheBase(t *testing.T) {
	t.Parallel()
	press := pressIndexClaim("LINE", "B")
	stale, seq := staleTwoRobotClaim(), sequentialPartnerClaim()

	t.Run("vacantPositions (vacant_line.go): a press's paired positions only", func(t *testing.T) {
		t.Parallel()
		vacant := map[string]bool{"LINE": false, "B": false}
		for _, c := range []struct {
			name  string
			claim *processes.NodeClaim
			want  []string
		}{{"press", press, []string{"B"}}, {"stale two_robot", stale, nil}, {"sequential", seq, nil}} {
			lineBare, paired := vacantPositions(c.claim, vacant)
			if !lineBare || !slices.Equal(paired, c.want) {
				t.Errorf("%s: lineBare=%v paired=%v, want true %v", c.name, lineBare, paired, c.want)
			}
		}
	})

	t.Run("claimOccupancy (operator_stations.go): the names asked", func(t *testing.T) {
		t.Parallel()
		eng := testEngine(t, testEngineDB(t))
		for _, c := range []struct {
			name  string
			claim *processes.NodeClaim
			want  []string
		}{{"press", press, []string{"B", "LINE"}}, {"stale two_robot", stale, []string{"LINE"}}, {"sequential", seq, []string{"LINE"}}} {
			occ := eng.claimOccupancy(c.claim).record
			if got := sortedKeys(occ); !slices.Equal(got, c.want) {
				t.Errorf("%s: asked %v, want %v", c.name, got, c.want)
			}
		}
	})

	t.Run("guardLineRequest (operator_guards.go, operator_produce.go): the inbound positions", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		eng := testEngine(t, db)
		id, err := db.CreateOrder("to-b", protocol.OrderTypeRetrieve, nil, true, 1, "B", "", "MARKET", protocol.Height{}, false, "", "", "")
		testutil.MustNoErr(t, err, "create")
		testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusDispatched)), "status")
		node := &processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
		for _, c := range []struct {
			name  string
			claim *processes.NodeClaim
			want  []string
		}{{"press", press, []string{"B"}}, {"stale two_robot", stale, nil}, {"sequential", seq, nil}} {
			inbound, err := eng.guardLineRequest(node, &processes.RuntimeState{}, c.claim)
			testutil.MustNoErr(t, err, c.name)
			var got []string
			for k, v := range inbound {
				if v {
					got = append(got, k)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s: inbound %v, want %v", c.name, got, c.want)
			}
		}
	})

	t.Run("buildParticipants (operator_changeover_plan.go): a press's positions are indexed over", func(t *testing.T) {
		t.Parallel()
		indexedOver := func(diffs []ChangeoverNodeDiff) []string {
			var out []string
			for _, p := range buildParticipants(diffs) {
				if p.Role == domain.ParticipantRoleIndexedOver {
					out = append(out, p.CoreNodeName)
				}
			}
			return out
		}
		if got := indexedOver([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: press, ToClaim: stale}}); !slices.Equal(got, []string{"B"}) {
			t.Errorf("press → stale two_robot: indexed over %v, want [B]", got)
		}
		if got := indexedOver([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: stale, ToClaim: seq}}); len(got) != 0 {
			t.Errorf("stale two_robot → sequential: indexed over %v, want none", got)
		}
	})

	t.Run("pressHasVacantPosition (changeover.go): the front and every extension are read", func(t *testing.T) {
		t.Parallel()
		d := ChangeoverNodeDiff{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: press, ToClaim: press}
		vacantAt := func(names ...string) func(string) NodeState {
			return func(n string) NodeState {
				if slices.Contains(names, n) {
					// Vacant by the one answer (binOnNode), as the seat says too.
					return NodeState{Seat: SeatEmpty, Empty: true}
				}
				return NodeState{Seat: SeatBin}
			}
		}
		for _, c := range []struct {
			vacant []string
			want   bool
		}{{nil, false}, {[]string{"LINE"}, true}, {[]string{"B"}, true}} {
			if got := pressHasVacantPosition(d, vacantAt(c.vacant...)); got != c.want {
				t.Errorf("vacant %v: %v, want %v", c.vacant, got, c.want)
			}
			evac := d
			evac.Situation = SituationEvacuate
			if got := pressHasVacantPosition(evac, vacantAt(c.vacant...)); got != c.want {
				t.Errorf("a tooling evacuation, vacant %v: %v, want %v", c.vacant, got, c.want)
			}
		}
	})

	t.Run("PlanPressPositions (changeover.go): a press's positions on either side", func(t *testing.T) {
		t.Parallel()
		situations := func(diffs []ChangeoverNodeDiff) map[string]ChangeoverSituation {
			out := map[string]ChangeoverSituation{}
			for _, d := range PlanPressPositions(diffs, nil, nil)[len(diffs):] {
				out[d.CoreNodeName] = d.Situation
			}
			return out
		}
		got := situations([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: press, ToClaim: stale}})
		if len(got) != 1 || got["B"] != SituationDrop {
			t.Errorf("press → stale two_robot: %v, want B dropped", got)
		}
		// An incoming-only position is an Add with no seat read: nothing says a
		// bin stands there (a bound bin makes it the per-position Swap).
		got = situations([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: stale, ToClaim: press}})
		if len(got) != 1 || got["B"] != SituationAdd {
			t.Errorf("stale two_robot → press: %v, want B planned as the Add", got)
		}
		if got = situations([]ChangeoverNodeDiff{{CoreNodeName: "LINE", Situation: SituationSwap, FromClaim: stale, ToClaim: seq}}); len(got) != 0 {
			t.Errorf("stale two_robot → sequential: %v, want nothing", got)
		}
	})

	t.Run("ToolChangePositions (domain): a press's whole geometry, every other mode its own node", func(t *testing.T) {
		t.Parallel()
		if got := press.ToolChangePositions(); !slices.Equal(got, []string{"LINE", "B"}) {
			t.Errorf("press: %v", got)
		}
		for _, c := range []*processes.NodeClaim{stale, seq} {
			if got := c.ToolChangePositions(); !slices.Equal(got, []string{c.CoreNodeName}) {
				t.Errorf("%+v: %v, want its own node", c, got)
			}
		}
		if got := (*processes.NodeClaim)(nil).ToolChangePositions(); got != nil {
			t.Errorf("nil: %v, want nil", got)
		}
	})
}

// TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing is E3. A live leg
// whose delivery_node is blank but whose steps set a carrier on the on-deck is a
// carrier coming to it, so the request primes nothing there; its swap is built
// and queues at Core behind the carrier coming (W6). Before PlacingAt answered
// REQUEST, the paired positions were read by delivery_node and the leg was
// invisible: the request sent a second empty to INDEX-B.
func TestRequestProduceSwap_ALegWithNoDeliveryNodeIsSeenComing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _, _ := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	eng := testEngine(t, db)
	holdPlaces(t, eng, occupiedAt("PRESS"))
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: "PRESS"}, {Name: "INDEX-B"}, {Name: "MARKET-EMPTIES"}}, false)
	seedRuntimeUOP(t, db, nodeID)

	steps := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "MARKET-EMPTIES"},
		{Action: protocol.ActionDropoff, Node: "INDEX-B"},
	}
	id, err := db.CreateOrder("blank-delivery-leg", protocol.OrderTypeComplex, nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create leg")
	facts, err := release.FactsFromSteps(steps, "PRESS").Encode()
	testutil.MustNoErr(t, err, "facts")
	raw, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "steps")
	testutil.MustNoErr(t, db.UpdateOrderStepsAndFacts(id, string(raw), facts), "store steps")
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusDispatched)), "status")

	res, err := eng.RequestProduceSwap(nodeID, 0)
	if err != nil {
		t.Fatalf("refused (%v); a carrier coming to INDEX-B queues the swap behind it", err)
	}
	if res.OrderA == nil || res.OrderB == nil || len(res.PrimeOrders) != 0 {
		t.Errorf("got %+v; want the swap's two legs and no prime", res)
	}
	all, err := db.ListOrders()
	testutil.MustNoErr(t, err, "list orders")
	for _, o := range all {
		if o.RetrieveEmpty && o.DeliveryNode == "INDEX-B" {
			t.Errorf("order %d primes INDEX-B a second time; the blank-delivery leg is already bringing one", o.ID)
		}
	}
}

// TestGuardLineRequest_TheLineIsReadByDeliveryNodeNotBySteps is E3's line
// half. The dependent positions are asked by what the steps place there
// (PlacingAt); the line itself is asked by the live rows whose delivery_node
// is the line, excused when departed or delivered. A complex leg's
// delivery_node is the one written at its creation, and its steps are not
// read here: a leg with a blank delivery_node whose steps set a bin on the
// line is not seen coming, and a leg named for the line whose steps set no
// bin there is.
func TestGuardLineRequest_TheLineIsReadByDeliveryNodeNotBySteps(t *testing.T) {
	t.Parallel()
	toLine := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "MARKET-EMPTIES"},
		{Action: protocol.ActionDropoff, Node: "PRESS"},
	}
	elsewhere := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "IN-STAGING"},
		{Action: protocol.ActionDropoff, Node: "MARKET"},
	}
	for _, c := range []struct {
		name         string
		steps        []protocol.ComplexOrderStep
		deliveryNode string
		status       protocol.Status
		departed     bool
		refused      bool
	}{
		{"named for the line, its steps set a bin there", toLine, "PRESS", protocol.StatusInTransit, false, true},
		{"named for the line, departed", toLine, "PRESS", protocol.StatusInTransit, true, false},
		{"named for the line, delivered", toLine, "PRESS", protocol.StatusDelivered, false, false},
		{"named for the line, its steps set no bin there", elsewhere, "PRESS", protocol.StatusInTransit, false, true},
		{"no delivery_node, its steps set a bin on the line", toLine, "", protocol.StatusInTransit, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			nodeID, node, claim := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
			_, err := db.EnsureProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "ensure runtime")
			eng := testEngine(t, db)

			// Another station's leg: no process node here, so no slot of this
			// line's runtime names it.
			id, err := db.CreateOrder("leg-at-the-line", protocol.OrderTypeComplex, nil, false, 1, c.deliveryNode, "", "",
				protocol.Height{}, false, "", "", "")
			testutil.MustNoErr(t, err, "create leg")
			facts, err := release.FactsFromSteps(c.steps, "PRESS").Encode()
			testutil.MustNoErr(t, err, "facts")
			raw, err := json.Marshal(c.steps)
			testutil.MustNoErr(t, err, "steps")
			testutil.MustNoErr(t, db.UpdateOrderStepsAndFacts(id, string(raw), facts), "store steps")
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(c.status)), "status")
			if c.departed {
				_, err := db.MarkOrderDeparted(id, time.Now().UTC())
				testutil.MustNoErr(t, err, "departed")
			}

			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "runtime")
			_, gerr := eng.guardLineRequest(node, rt, claim)
			if refused := gerr != nil; refused != c.refused {
				t.Fatalf("guardLineRequest = %v, want refused=%v", gerr, c.refused)
			}
			if c.refused && !strings.Contains(gerr.Error(), "is already bringing a bin to PRESS") {
				t.Errorf("refusal %q, want it to name the leg bringing a bin to PRESS", gerr)
			}
		})
	}
}

// TestRequestProduceSwap_DoubleTapWhileR1TravelsIsRefused pins why hasActiveSwap
// stays beside PlacingAt: they answer different questions. With R2 confirmed
// and R1 still travelling (it carries the old bin out and the backfill to
// INDEX-B), nothing is placing at the press, so "is a carrier coming to the
// line" says no; "is this cell mid-cycle" says yes, and a second pair would be
// a second refill to INDEX-B.
func TestRequestProduceSwap_DoubleTapWhileR1TravelsIsRefused(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _, _ := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	eng := testEngine(t, db)
	holdPlaces(t, eng, occupiedAt("PRESS", "INDEX-B"))
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: "PRESS"}, {Name: "INDEX-B"}, {Name: "MARKET-EMPTIES"}}, false)
	seedRuntimeUOP(t, db, nodeID)

	res, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "first request")
	if res.OrderA == nil || res.OrderB == nil {
		t.Fatalf("first request: want the pair, got %+v", res)
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(res.OrderB.ID, string(protocol.StatusConfirmed)), "R2 confirmed")
	testutil.MustNoErr(t, db.UpdateOrderStatus(res.OrderA.ID, string(protocol.StatusInTransit)), "R1 travelling")

	if p, err := db.LiveOrderPlacing("PRESS"); err != nil || p["PRESS"] != orders.PlacingNone {
		t.Fatalf("placing at PRESS = %v (%v), want none: the premise of the pin", p, err)
	}
	_, err = eng.RequestProduceSwap(nodeID, 0)
	if err == nil || !strings.Contains(err.Error(), "a swap is already in progress") {
		t.Errorf("second request: err = %v, want the in-progress refusal", err)
	}
}

// TestDependentPositions_AreTheBuildersNonLinePositions is DependentPositions'
// definition, pinned to the steady-state step builders (buildSwapDispatch) and
// not a call into them: for every mode they build, both roles, flipped and
// unflipped, the claim's own positions other than its line that the swap's
// steps lift from or set down on are exactly DependentPositions. Every claim
// names a paired node, so a mode whose builders never touch it (a sequential
// partner, a stale pairing) must answer none.
func TestDependentPositions_AreTheBuildersNonLinePositions(t *testing.T) {
	t.Parallel()
	node := &processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
	// Every type with a swap of its own; a type with none is refused by name
	// (TestBuildSwapDispatch_ATypeWithNoSwapIsRefusedByName) and builds nothing.
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot,
		protocol.SwapModeTwoRobot, protocol.SwapModeTwoRobotPressIndex, protocol.SwapModeSequential} {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
			for _, flipped := range []bool{false, true} {
				claim := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: role,
					PairedCoreNode: "B", RefillBy: refillFor(flipped),
					InboundSource: "IN", InboundStaging: "IN-STG", OutboundStaging: "OUT-STG",
					OutboundDestination: "OUT", PayloadCode: "PART"}
				d, err := BuildSwapDispatch(node, claim)
				testutil.MustNoErr(t, err, string(mode))
				positions := map[string]bool{}
				for _, p := range claim.Positions() {
					if p != claim.CoreNodeName {
						positions[p] = true
					}
				}
				worked := map[string]bool{}
				if d != nil {
					for _, s := range append(append([]protocol.ComplexOrderStep(nil), d.steps(0)...), d.steps(1)...) {
						if (s.Action == protocol.ActionPickup || s.Action == protocol.ActionDropoff) && positions[s.Node] {
							worked[s.Node] = true
						}
					}
				}
				want := claim.DependentPositions()
				slices.Sort(want)
				if got := sortedKeys(worked); !slices.Equal(got, want) {
					t.Errorf("%s %s flipped=%v: the steps work %v, DependentPositions = %v",
						mode, role, flipped, got, want)
				}
			}
		}
	}
}
