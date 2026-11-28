package engine

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

func dispatchClaim(swapMode protocol.SwapMode) *processes.NodeClaim {
	return &processes.NodeClaim{
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            swapMode,
		PayloadCode:         "WIDGET-A",
		CoreNodeName:        "CORE-NODE",
		InboundSource:       "INBOUND-SRC",
		InboundStaging:      "IN-STAGING",
		OutboundStaging:     "OUT-STAGING",
		OutboundDestination: "OUT-DEST",
		PairedCoreNode:      "CORE-NODE-BACK",
	}
}

func dispatchNode() *processes.Node {
	return &processes.Node{ID: 1, Name: "CORE-NODE"}
}

// TestBuildSwapDispatch_ATypeWithNoSwapIsRefusedByName: a blank, the retired
// "simple", a loader's manual_swap and an unknown name have no swap of their
// own, and REQUEST refuses each in one sentence naming the type (owner,
// 2026-11-28, brief M answer 3). There is no bare-move fallback.
func TestBuildSwapDispatch_ATypeWithNoSwapIsRefusedByName(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{"", protocol.SwapModeSimple, protocol.SwapModeManualSwap, "unknown_mode"} {
		t.Run(string(mode), func(t *testing.T) {
			d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim(mode))
			want := fmt.Sprintf("the swap type %q has no swap of its own; set the line's swap type", mode)
			if err == nil || !strings.Contains(err.Error(), want) || d != nil {
				t.Errorf("BuildSwapDispatch(%q) = %+v, %v; want no dispatch and %q", mode, d, err, want)
			}
		})
	}
}

// TestBuildSwapDispatch_ProduceMarksInboundEmpty pins the produce-node empty
// flagging on the press-index dispatch. TWO kinds of pickup are empty: the
// InboundSource pickup (fetch a fresh carrier from the supermarket) and the
// index leg's on-deck pickups (hop A3: fetch the on-deck empty regardless of any
// stamped part). The CoreNode pickup that removes the produced FULL off the
// press must stay full — that is the invariant this test has always protected.
func TestBuildSwapDispatch_ProduceMarksInboundEmpty(t *testing.T) {
	t.Parallel()
	d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim("two_robot_press_index"))
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	emptyNodes := map[string]bool{}
	for _, steps := range [][]protocol.ComplexOrderStep{d.steps(0), d.steps(1)} {
		for _, s := range steps {
			if s.Action != "pickup" {
				continue
			}
			if s.Node == "CORE-NODE" && s.Empty {
				t.Errorf("the CoreNode removal pickup must stay full (it lifts the produced full off the press): %+v", s)
			}
			if s.Empty {
				emptyNodes[s.Node] = true
			}
		}
	}
	if !emptyNodes["INBOUND-SRC"] {
		t.Error("InboundSource pickup must be flagged Empty (fetch a fresh carrier to fill)")
	}
	if !emptyNodes["CORE-NODE-BACK"] {
		t.Error("index-leg on-deck pickup (CORE-NODE-BACK) must be flagged Empty (hop A3 — fetch the on-deck empty regardless of stamp)")
	}
}

// TestBuildSwapDispatch_ConsumeLeavesFullRetrieve is the dual: a consume node's
// inbound pickup fetches a FULL (to consume), so no leg may be flagged empty.
func TestBuildSwapDispatch_ConsumeLeavesFullRetrieve(t *testing.T) {
	t.Parallel()
	claim := dispatchClaim("two_robot_press_index")
	claim.Role = protocol.ClaimRoleConsume
	d, err := BuildSwapDispatch(dispatchNode(), claim)
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	for _, steps := range [][]protocol.ComplexOrderStep{d.steps(0), d.steps(1)} {
		for _, s := range steps {
			if s.Empty {
				t.Errorf("consume claim must not flag any empty leg; got %+v", s)
			}
		}
	}
}

func TestBuildSwapDispatch_Sequential(t *testing.T) {
	t.Parallel()
	d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim("sequential"))
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	if !d.Orders[0].AutoConfirm {
		t.Errorf("sequential's removal order is auto-confirmed; order A's AutoConfirm = false, want true")
	}
	if d.steps(1) != nil {
		t.Errorf("sequential is single-order; there should be no order B")
	}
	// Sequential's A-leg is the REMOVAL: it ends at the outbound destination, not
	// at the process node. order A's DeliveryNode is derived from the steps, so it names
	// where the leg actually ends. (The order row still stores "" — order A auto-confirms
	// blanks it in dispatchComplexLeg — but the dispatch must not claim the leg
	// delivers to the press.)
	if d.Orders[0].DeliveryNode != "OUT-DEST" {
		t.Errorf("sequential's A-leg is a removal ending at the outbound destination; order A's DeliveryNode = %q, want OUT-DEST", d.Orders[0].DeliveryNode)
	}
}

func TestBuildSwapDispatch_SingleRobot_OK(t *testing.T) {
	t.Parallel()
	d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim("single_robot"))
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	// The single-robot A-leg drops a fresh bin at the press MID-sequence but ENDS
	// at the outbound destination (it carries the spent bin out last). The old
	// assertion of CORE-NODE encoded the bug: it asserted the leg delivers to the
	// press, and wiring_delivered's gate believed it.
	if d.Orders[0].DeliveryNode != "OUT-DEST" {
		t.Errorf("single_robot's A-leg ends at the outbound destination; order A's DeliveryNode = %q, want OUT-DEST", d.Orders[0].DeliveryNode)
	}
	if d.steps(1) != nil {
		t.Errorf("single_robot is single-order; there should be no order B")
	}
}

func TestBuildSwapDispatch_SingleRobot_MissingStaging(t *testing.T) {
	t.Parallel()
	c := dispatchClaim("single_robot")
	c.InboundStaging = ""
	if _, err := BuildSwapDispatch(dispatchNode(), c); err == nil {
		t.Fatalf("expected error for missing inbound staging")
	}
	c = dispatchClaim("single_robot")
	c.OutboundStaging = ""
	if _, err := BuildSwapDispatch(dispatchNode(), c); err == nil {
		t.Fatalf("expected error for missing outbound staging")
	}
}

func TestBuildSwapDispatch_TwoRobot_OK(t *testing.T) {
	t.Parallel()
	d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim("two_robot"))
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	if d.Orders[0].DeliveryNode != "CORE-NODE" {
		t.Errorf("order A's DeliveryNode = %q, want CORE-NODE", d.Orders[0].DeliveryNode)
	}
	if d.steps(0) == nil || d.steps(1) == nil {
		t.Errorf("two_robot must produce both step lists")
	}
	if !d.Orders[1].AutoConfirm {
		t.Errorf("two_robot's removal (B) order is auto-confirmed; order B's AutoConfirm = false, want true")
	}
}

// TestBuildSwapDispatch_TwoRobot_NoStagingWaitsAtTheSource: a 2-Robot Swap with
// no staging is the pair a staging equal to the source builds, step for step:
// the supply waits under the new cart at its source and lifts it there
// (stageSteps' same-node arm). REQUEST still refuses a row with nowhere to
// wait, no staging and no source or no staging beside a keep-staged spot,
// which the save refuses too.
func TestBuildSwapDispatch_TwoRobot_NoStagingWaitsAtTheSource(t *testing.T) {
	t.Parallel()
	atSource := dispatchClaim("two_robot")
	atSource.InboundStaging = atSource.InboundSource
	want, err := BuildSwapDispatch(dispatchNode(), atSource)
	if err != nil || want == nil || len(want.steps(0)) == 0 {
		t.Fatalf("fixture drift: staging = source builds %+v, %v", want, err)
	}
	blank := dispatchClaim("two_robot")
	blank.InboundStaging = ""
	got, err := BuildSwapDispatch(dispatchNode(), blank)
	if err != nil {
		t.Fatalf("No staging refused at REQUEST: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("No staging builds\n %+v\nwant the pair staging = source builds\n %+v", got, want)
	}
	for name, unset := range map[string]func(*processes.NodeClaim){
		"no source":          func(c *processes.NodeClaim) { c.InboundSource = "" },
		"a keep-staged spot": func(c *processes.NodeClaim) { c.KeepStagedNode = "SPOT" },
	} {
		c := dispatchClaim("two_robot")
		c.InboundStaging = ""
		unset(c)
		if _, err := BuildSwapDispatch(dispatchNode(), c); err == nil {
			t.Errorf("No staging with %s was built; the supply has nowhere to wait", name)
		}
	}
}

// TestBuildSwapDispatch_TwoRobotPressIndex_OK is the happy path this mode never
// had — the gap that let the HK 2026-07-14 misbind ship. The R1 (A) leg clears
// the press and then stages a fresh carrier at the PAIRED INDEX node, so it ends
// at CORE-NODE-BACK. order A's DeliveryNode must say so: naming the press instead is what
// made wiring_delivered bind an empty tote to the press and drove its tile to 0.
func TestBuildSwapDispatch_TwoRobotPressIndex_OK(t *testing.T) {
	t.Parallel()
	d, err := BuildSwapDispatch(dispatchNode(), dispatchClaim("two_robot_press_index"))
	if err != nil {
		t.Fatalf("BuildSwapDispatch: %v", err)
	}
	if d.Orders[0].DeliveryNode != "CORE-NODE-BACK" {
		t.Errorf("R1 stages the fresh carrier at the paired index node; order A's DeliveryNode = %q, want CORE-NODE-BACK (naming the press is the misbind bug)", d.Orders[0].DeliveryNode)
	}
	if d.Orders[0].DeliveryNode == "CORE-NODE" {
		t.Errorf("order A's DeliveryNode must never be the process node for press-index — that is the HK misbind")
	}
	// R2 is the leg that actually puts a bin on the press.
	if got := finalDropoff(d.steps(1)); got != "CORE-NODE" {
		t.Errorf("R2 final dropoff = %q, want CORE-NODE (R2 indexes the staged bin onto the press)", got)
	}
	// THIS ROW MOVED (2026-09-03, derived confirm policy). It used to read
	// "R2 is auto-confirmed" — a positional literal. R2 is the leg that puts
	// the fresh carrier ON the press, so under the derived rule it is the leg
	// the operator signs for: CONFIRM belongs to the leg that made the cell
	// balanced, not to the other one. Same one tap per cycle, on the leg it
	// belongs to. See confirmPolicy.
	if d.Orders[1].AutoConfirm {
		t.Errorf("press-index R2 PLACES the fresh carrier on the press, so it needs the operator's receipt; order B's AutoConfirm = true, want false")
	}
}

func TestBuildSwapDispatch_TwoRobotPressIndex_MissingFields(t *testing.T) {
	t.Parallel()
	c := dispatchClaim("two_robot_press_index")
	c.PairedCoreNode = ""
	if _, err := BuildSwapDispatch(dispatchNode(), c); err == nil {
		t.Fatalf("expected error for missing paired_core_node")
	}
	c = dispatchClaim("two_robot_press_index")
	c.OutboundDestination = ""
	if _, err := BuildSwapDispatch(dispatchNode(), c); err == nil {
		t.Fatalf("expected error for missing outbound_destination")
	}
}

// TestBuildSwapDispatch_TwoLegModes_RejectBlankOutboundDestination pins the
// plan-time half of the pairing invariant, over EVERY two-leg mode rather than
// at one point, because the two modes disagreed about this and nothing noticed.
//
// The rule: a mode that emits two legs must validate every field BOTH legs need
// before it returns a dispatch at all. The apply step creates leg A, ships it to
// Core, and only then builds leg B; there is no rollback and none is available,
// because leg A is already committed at Core behind a durable outbox. So a field
// only leg B reads has to be checked HERE — the last place where refusing costs
// nothing — or its absence surfaces as a leg A that Core has accepted and can
// never pair.
//
// OutboundDestination is exactly such a field. Both two-leg builders route their
// evac leg to it via buildStep, which emits a dropoff with NO NODE when it is
// blank (material_orders.go). Core cannot reject that: a node-less dropoff is
// the legitimate deferred-destination form reserved for dedicated-loader
// placement (complex_steps.go, resolveComplexSteps). So a blank here is
// indistinguishable at Core from a deliberate deferral, and the check cannot be
// made downstream.
//
// SPRINGFIELD, 2026-06-23 17:34:38. Edge order 2207 (the supply leg) reached
// Core as order 2217 and lives there today with sibling_order_uuid=”. Its evac
// sibling, Edge order 2208, was built with steps
// [wait ALN_001, pickup ALN_001, dropoff <no node>] — a blank
// OutboundDestination on the ALN_001 claim — and has no Core row at all. Edge's
// sibling_order_id says the pair is intact; Core says the supply is a single
// leg. Nothing reconciles the two. Post-cutover that is 2 of 3,162 Core orders,
// and those 2 are the whole population of Core-side orphans: every other
// unpaired complex order in the dump is single-leg by design.
//
// Scoped to the two-leg modes, whose blank orphans a leg at Core. sequential
// and single_robot emit ONE order, so a blank there strands nothing, but it
// still sends the robot a dropoff with no node; since round 11 every mode
// refuses it with the same words (requireOutboundDestination), pinned by
// TestBuildSwapDispatch_EveryModeRefusesABlankOutboundDestination.
func TestBuildSwapDispatch_TwoLegModes_RejectBlankOutboundDestination(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{
		protocol.SwapModeTwoRobot,
		protocol.SwapModeTwoRobotPressIndex,
	} {
		mode := mode
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			// A blank OutboundDestination must be refused outright. Returning a
			// dispatch with a usable leg A and a malformed leg B is the failure
			// this exists to prevent: the caller has no way to decline half of it.
			c := dispatchClaim(mode)
			c.OutboundDestination = ""
			d, err := BuildSwapDispatch(dispatchNode(), c)
			if err == nil {
				t.Fatalf("blank outbound_destination accepted; the evac leg would carry a node-less dropoff and orphan leg A at Core")
			}
			if d != nil {
				t.Errorf("BuildSwapDispatch returned a dispatch alongside its error (%+v); a rejected plan must yield nothing to dispatch", d)
			}

			// And the property the error stands in for: whatever a validated
			// dispatch does return, no leg of it drops a bin nowhere. Asserted on
			// the accepted case so the check cannot go vacuous the day the error
			// message or the blank-field spelling changes.
			ok, err := BuildSwapDispatch(dispatchNode(), dispatchClaim(mode))
			if err != nil {
				t.Fatalf("fully-configured claim rejected: %v", err)
			}
			for name, steps := range map[string][]protocol.ComplexOrderStep{
				"order A": ok.steps(0), "order B": ok.steps(1),
			} {
				for i, s := range steps {
					if s.Action == protocol.ActionDropoff && s.Node == "" {
						t.Errorf("%s[%d] is a dropoff with no node; Core reads that as a deferred dedicated-loader destination, not as a misconfiguration", name, i)
					}
				}
			}
		})
	}
}

// TestFacts_AgreeWithTheDoor (brief M, M5): each configurable type's facts row
// says what its normal swap, built by the one door for a fully set claim, does:
// two orders exactly when it is released as a pair; a step at its paired
// position exactly when it works a second position (a Sequential partner is
// its own claim's, in no step of this one); a bin carried from that position
// to the line exactly when it feeds forward; a set-down on its outbound
// staging exactly when it parks the old bin.
func TestFacts_AgreeWithTheDoor(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, m := range protocol.ConfigurableSwapModes() {
			claim := dispatchClaim(m)
			claim.Role = role
			d, err := BuildSwapDispatch(dispatchNode(), claim)
			if err != nil || d == nil {
				t.Fatalf("%s/%s: a full claim builds no swap: %v", role, m, err)
			}
			f, _ := flowspec.FactsOf(m)
			var atBack, forward, parks bool
			for _, o := range d.Orders {
				held := ""
				for _, st := range o.Steps {
					atBack = atBack || st.Node == claim.PairedCoreNode
					parks = parks || (st.Action == protocol.ActionDropoff && st.Node == claim.OutboundStaging)
					switch st.Action {
					case protocol.ActionPickup:
						held = st.Node
					case protocol.ActionDropoff:
						forward = forward || (held == claim.PairedCoreNode && st.Node == claim.CoreNodeName)
					}
				}
			}
			for _, c := range []struct {
				fact, door bool
				what       string
			}{
				{f.ReleasedAsPair, len(d.Orders) == 2, "released as a pair / two orders"},
				{f.SecondPosition, atBack, "a second position / a step at the paired position"},
				{f.FeedsForward, forward, "feeds forward / a bin carried from the paired position to the line"},
				{f.ParksOldBin, parks, "parks the old bin / a set-down on the outbound staging"},
			} {
				if c.fact != c.door {
					t.Errorf("%s/%s: %s: the facts row says %v, the door builds %v", role, m, c.what, c.fact, c.door)
				}
			}
		}
	}
}
