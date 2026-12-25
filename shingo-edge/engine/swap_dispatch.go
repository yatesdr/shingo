package engine

import (
	"cmp"
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

// SwapDispatch is a normal swap's orders as REQUEST creates them, in order:
// Order A, then Order B for a swap of two (a 2-Robot Swap's supply and evac, an
// Index Swap's Robot 1 and Robot 2). Direction-agnostic: the produce and consume
// requests both send it. BuildSwapDispatch makes it from the one door
// (swapAt), so a normal swap and a changeover are the same builders.
type SwapDispatch struct {
	// ProcessNode is the line node both legs belong to (= claim.CoreNodeName).
	// Threaded into ComplexOrderRequest.ProcessNode so Core can pick the
	// line bin for order.BinID at claim time and at release-time fallback.
	ProcessNode string

	// Orders is the swap's orders in creation order: two for a pair, one for a
	// 1-Robot Swap, and a Sequential position's take-away alone (its bring is
	// made at the take-away's release, a follow-on).
	Orders []SwapOrder

	// FollowOns is how many orders the pair leaves to be made after a lift:
	// one per position its legs lift from and set nothing down on
	// (followOnPositions), a sequential line's backfill. sendSwap counts
	// them (orderCount), so the episode expects them.
	FollowOns int `json:",omitempty"`
}

// orderCount is how many orders the swap makes in the end, 0 for none.
func (d *SwapDispatch) orderCount() int {
	if d == nil {
		return 0
	}
	return len(d.Orders) + d.FollowOns
}

// SwapOrder is one order of a normal swap.
type SwapOrder struct {
	Steps []protocol.ComplexOrderStep
	// DeliveryNode is Order A's actual final dropoff, derived from its steps
	// (finalDropoff), never assumed to be the process node. It was once
	// hardcoded to claim.CoreNodeName, which is a lie for any mode whose first
	// order ends somewhere else: a press-index R1 ends at the paired INDEX node,
	// and a single-robot order ends at the outbound destination. Storing the
	// press there is what let wiring_delivered's gate bind the wrong bin.
	// Blank on Order B, whose destination Core derives from its
	// steps.
	DeliveryNode string
	// AutoConfirm is DERIVED, never positional: see confirmPolicy. An order
	// auto-confirms iff it leaves no bin on the process node; the one that
	// placed one there is the one the operator signs for.
	AutoConfirm bool
}

// steps is order i's steps, nil when the swap has no such order.
func (d *SwapDispatch) steps(i int) []protocol.ComplexOrderStep {
	if d == nil || i >= len(d.Orders) {
		return nil
	}
	return d.Orders[i].Steps
}

// BuildSwapDispatch is the normal swap's ask of the one door (swapAt): the
// claim swapped with itself, the Swap release, the new bin waiting where the
// claim says (rule 6 with the claim on both sides, normalWaitsAt), and a
// Sequential position's bring left for its take-away's release. A swap type
// with no swap of its own ("simple", a loader's manual_swap, blank, an unknown
// name) is refused by name (noSwapOfItsOwn); there is no bare-move fallback.
// Its refusals are the normal swap's own (requireOutboundDestination,
// requireInboundSource, normalSwapNeeds), asked before the door, in the words
// REQUEST and the save preview show. A produce fetch is an Empty pickup, set by
// refillPickup. Pure: no DB or fleet calls.
func BuildSwapDispatch(node *processes.Node, claim *processes.NodeClaim) (*SwapDispatch, error) {
	return buildSwapDispatchWith(node, claim, domain.CoreNodeKinds{})
}

// buildSwapDispatchWith is BuildSwapDispatch with Core's node kinds as the
// request holds them (Engine.CoreNodeKinds: derived once per node list, read from
// memory), which rule 6 reads; BuildSwapDispatch passes none,
// and an empty list reads every named source as one spot.
func buildSwapDispatchWith(node *processes.Node, claim *processes.NodeClaim, kinds domain.CoreNodeKinds) (*SwapDispatch, error) {
	if err := noSwapOfItsOwn(node, claim); err != nil {
		return nil, err
	}
	if err := requireOutboundDestination(node, claim); err != nil {
		return nil, err
	}
	if err := requireInboundSource(node, claim); err != nil {
		return nil, err
	}
	waitsAt, waitErr := normalWaitsAt(claim, kinds)
	if err := normalSwapNeeds(node, claim, waitErr); err != nil {
		return nil, err
	}
	sw, err := swapAt(claim, claim, swapAsk{wait: swapWait,
		waitsAt: func(_, _ *processes.NodeClaim) (string, error) { return waitsAt, waitErr }})
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", node.Name, err)
	}
	legs := sw.legs
	switch {
	case sw.noPlace:
		// Rule 8's direct trip (a 1-Robot Swap with No staging, or a 2-Robot
		// Swap with nowhere to wait): one order, the take-away
		// then the bring, chained as a changeover chains it, released by the
		// line's Swap.
		legs = []swapLeg{{steps: append(append([]protocol.ComplexOrderStep{}, legs[0].steps...), legs[1].steps...),
			carriesLeaving: true}}
	case sw.trip:
		legs = legs[:1] // a Sequential position: the take-away now, the bring at its release
	}
	d := &SwapDispatch{ProcessNode: claim.CoreNodeName}
	for i, l := range legs {
		o := SwapOrder{Steps: l.steps, AutoConfirm: confirmPolicy(claim, l.steps)}
		if i == 0 {
			o.DeliveryNode = finalDropoff(l.steps)
		}
		d.Orders = append(d.Orders, o)
	}
	d.FollowOns = len(followOnPositions(claim.Positions(), d.steps(0), d.steps(1)))
	return d, nil
}

// noSwapOfItsOwn refuses, by name, a claim whose swap type has no swap of its
// own: flowspec's facts table has a row for every type the door has an arm for
// (TestFacts_AgreeWithTheDoor), and none for "simple", a loader's manual_swap,
// a blank or an unknown name. REQUEST asks it first (planSwap), so such a
// row is refused in one sentence.
func noSwapOfItsOwn(node *processes.Node, claim *processes.NodeClaim) error {
	if _, ok := flowspec.FactsOf(claim.SwapMode); ok {
		return nil
	}
	return fmt.Errorf("node %s: the swap type %q has no swap of its own; set the line's swap type", node.Name, claim.SwapMode)
}

// normalWaitsAt is where a normal swap's new bin waits: rule 6 with the claim
// on both sides (changeoverPlaces.newBinWaitsAt), the one answer a changeover
// gives the same claim: its inbound staging; with none, on a 2-Robot Swap with
// no kept spot, its source when that is one spot or a group by Core's list
// (No staging; a group); with none and no kept spot, its source when that is
// one spot; else nowhere. A 1-Robot or 2-Robot Swap with a kept spot and no
// staging is refused.
func normalWaitsAt(claim *processes.NodeClaim, kinds domain.CoreNodeKinds) (string, error) {
	one := []processes.NodeClaim{*claim}
	return placesFor(one, one, kinds).newBinWaitsAt(claim, claim)
}

// finalDropoff returns the node of the LAST dropoff step, i.e. where a
// single-bin order's bin comes to rest. Shared with wiring_delivered's
// finalDropoffNode so the producer and the delivery gate can't disagree about
// what "this leg's destination" means. Empty when there are no dropoff steps.
func finalDropoff(steps []protocol.ComplexOrderStep) string {
	dest := ""
	for _, s := range steps {
		if s.Action == protocol.ActionDropoff && s.Node != "" {
			dest = s.Node
		}
	}
	return dest
}

// markInboundEmpty flags every pickup at inboundSource as an empty leg and
// says which carrier it fetches: the inbound-source pickup is the only leg that
// fetches a fresh carrier from the supermarket, and the other pickups move bins
// already in the swap. A steady swap's builders need no call (refillPickup sets
// the flag); a changeover's legs call it for carrierFor, what the leg says of
// its carrier: blank where the order's payload answers, so the wire is
// unchanged, else the entering style's (refillCarrierPayload decides). A leg
// that names its carrier already keeps it.
func markInboundEmpty(steps []protocol.ComplexOrderStep, inboundSource, carrierFor string) {
	for i := range steps {
		if steps[i].Action == protocol.ActionPickup && steps[i].Node == inboundSource {
			steps[i].Empty = true
			steps[i].PayloadCode = cmp.Or(steps[i].PayloadCode, carrierFor)
		}
	}
}

// refillCarrierPayload is what a CHANGEOVER's refill leg should say about the
// carrier it fetches: nothing when the order's own payload already answers, the
// incoming style's payload when it does not.
//
// Saying nothing is not a micro-optimisation. It keeps the wire byte-identical
// for every changeover that does not change carrier type, which is most of
// them, so a Core that predates the field behaves exactly as before except in
// the one case where its answer was wrong anyway.
func refillCarrierPayload(fromClaim, toClaim *processes.NodeClaim) string {
	if toClaim == nil {
		return ""
	}
	if fromClaim != nil && fromClaim.PayloadCode == toClaim.PayloadCode {
		return ""
	}
	return toClaim.PayloadCode
}

// confirmPolicy answers "does this leg need a human receipt?" the way that
// survives a new swap mode: a leg auto-confirms iff it leaves no bin on the
// process node (the press itself), by protocol.PlacesBinAt, the predicate the
// supply/evac classifier, the delivered gate and Core's dispatch read too.
// CONFIRM means a bin is on the machine and the operator signed for it, so
// exactly one receipt per cycle in every steady-state mode and both flip
// states, whichever robot carries the trip (the RefillBy flip moves the
// supermarket trip between the legs). The changeover does not ask it: its
// receipt is the cutover (assignSwap). Its one call site is BuildSwapDispatch.
// PIN: TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement
func confirmPolicy(claim *processes.NodeClaim, steps []protocol.ComplexOrderStep) bool {
	if len(steps) == 0 {
		return false
	}
	return !protocol.PlacesBinAt(steps, claim.CoreNodeName)
}

// requireOutboundDestination is the one refusal of a swap whose old carrier
// would leave for nowhere, in the same words for every mode whose steps drop
// it at the outbound destination (the modes flowspec requires it for at save).
// It is at REQUEST because buildStep emits a node-less dropoff for a blank
// field, which Core reads as the deliberate deferred destination of a
// dedicated-loader placement, and it refuses the whole dispatch because the
// supply leg ships before the evac is built, behind a durable outbox with no
// compensating cancel. The save refuses the field first; this covers a claim
// saved before that or written around the save.
// Scar: edge-engine-evac-to-nowhere
func requireOutboundDestination(node *processes.Node, claim *processes.NodeClaim) error {
	if claim.OutboundDestination != "" {
		return nil
	}
	if flowspec.Steady(claim.Role, claim.SwapMode)[flowspec.OutboundDestination] != flowspec.Required {
		return nil
	}
	return fmt.Errorf("node %s: %s requires an outbound destination (where the old bin goes)",
		node.Name, domain.SwapModeWord(claim.SwapMode))
}

// requireInboundSource is the one refusal of an order of the line's that would
// fetch its new carrier from nowhere, in the shape of
// requireOutboundDestination: a row saved before the save asked for a source,
// or written around the save. Core refuses such an order at intake, after the
// station has sent it, so the station holds it and says which place is
// missing. Asked by every maker of an order that fetches for a line: the swap,
// a Sequential position's Order B, Robot 3's follow-on and SEND BACK; a
// changeover's plan and the kept spot's keeper ask the field in their own words
// (planNodeActionIn, keepSpotShowing).
// PIN: TestBuildSwapDispatch_EveryModeRefusesABlankRoutingEnd, TestABlankSource_HoldsEveryOrderTheLineMakes
func requireInboundSource(node *processes.Node, claim *processes.NodeClaim) error {
	if claim.InboundSource != "" {
		return nil
	}
	return fmt.Errorf("node %s: %s requires an inbound source (where the new bin comes from)",
		node.Name, domain.SwapModeWord(claim.SwapMode))
}

// normalSwapNeeds is what a normal swap refuses beyond its two ends, in the
// words REQUEST and the save preview show: a 1-Robot Swap without both its
// stagings, a 2-Robot Swap with nowhere for the new cart to wait (rule 6,
// normalWaitsAt), an Index Swap without its back position. Every
// read of claim.OutboundDestination in the door is the evac leg's dropoff,
// aimed at the requested claim's outbound; Core sends a carrier of another part
// to its own claim's outbound. InboundSource is the supply leg's.
func normalSwapNeeds(node *processes.Node, claim *processes.NodeClaim, waitErr error) error {
	switch claim.SwapMode {
	case protocol.SwapModeSingleRobot:
		// A keep-staged claim's swap is this same swap, its fetch naming the spot
		// (refillPickup). Both stagings, or neither: No staging is the direct trip.
		if waitErr != nil {
			return fmt.Errorf("node %s: single-robot swap requires inbound and outbound staging nodes here: "+
				"it fetches its bin from its keep-staged spot, and a kept spot needs a staging node", node.Name)
		}
		if (claim.InboundStaging == "") != (claim.OutboundStaging == "") {
			return fmt.Errorf("node %s: single-robot swap requires inbound and outbound staging nodes, "+
				"or neither (No staging)", node.Name)
		}
	case protocol.SwapModeTwoRobot:
		if waitErr != nil {
			return fmt.Errorf("node %s: two-robot swap has nowhere for the new bin to wait: "+
				"set an inbound staging node, or an inbound source it can wait at", node.Name)
		}
	case protocol.SwapModeTwoRobotPressIndex:
		if claim.PairedCoreNode == "" {
			return fmt.Errorf("node %s: two_robot_press_index requires paired_core_node (back position)", node.Name)
		}
	}
	return nil
}
