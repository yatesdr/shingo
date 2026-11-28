package engine

import (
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
	// (followOnPositions), a sequential line's backfill. The plans count them
	// (OrderCount), so the episode expects them.
	FollowOns int `json:",omitempty"`
}

// SwapOrder is one order of a normal swap.
type SwapOrder struct {
	Steps []protocol.ComplexOrderStep
	// DeliveryNode is Order A's actual final dropoff, derived from its steps
	// (finalDropoff), never assumed to be the process node. It was once
	// hardcoded to claim.CoreNodeName, which is a lie for any mode whose first
	// order ends somewhere else: a press-index R1 ends at the paired INDEX node,
	// and a single-robot order ends at the outbound destination. Storing the
	// press there is what let wiring_delivered's gate bind the wrong bin (HK
	// 2026-07-14). Blank on Order B, whose destination Core derives from its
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
// claim says (rule 6 with the claim on both sides, normalWaitsAt), and a Sequential position's bring left for its
// take-away's release. A swap type with no swap of its own ("simple", a
// loader's manual_swap, blank, an unknown name) is refused by name
// (noSwapOfItsOwn; owner, 2026-11-28, brief M answer 3): there is no bare-move
// fallback. Pure: no DB or fleet calls.
//
// Its refusals are the normal swap's own (requireOutboundDestination,
// normalSwapNeeds), in the words REQUEST and the save preview show, asked
// before the door so the door's refusals are never reached: the changeover
// table's normal rows pin each.
//
// A produce claim's fetch (the fresh carrier from the supermarket) is an
// EMPTY pickup, the store dual of a consume node's full retrieve: each builder
// gets it from refillPickup, which sets the flag, so nothing here marks it.
func BuildSwapDispatch(node *processes.Node, claim *processes.NodeClaim) (*SwapDispatch, error) {
	return buildSwapDispatchWith(node, claim, domain.CoreNodeKinds{})
}

// buildSwapDispatchWith is BuildSwapDispatch with Core's node kinds as the
// request holds them (Deck.Kinds, Engine.CoreNodeKinds: derived once per node
// list, read from memory), which rule 6 reads; BuildSwapDispatch passes none,
// and an empty list reads every named source as one spot.
func buildSwapDispatchWith(node *processes.Node, claim *processes.NodeClaim, kinds domain.CoreNodeKinds) (*SwapDispatch, error) {
	if err := noSwapOfItsOwn(node, claim); err != nil {
		return nil, err
	}
	if err := requireOutboundDestination(node, claim); err != nil {
		return nil, err
	}
	waitsAt, waitErr := normalWaitsAt(claim, kinds)
	if err := normalSwapNeeds(node, claim, waitsAt, waitErr); err != nil {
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
		// Swap with nowhere to wait; brief M answer 2): one order, the take-away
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
// a blank or an unknown name. REQUEST asks it first, before a vacant line's
// delivery too (BuildConsumePlan, BuildProducePlan), so such a row is refused
// in one sentence whatever stands on the line (owner, 2026-11-28, brief M
// answer 3: the bare-move fallback and its type list are gone).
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
// (No staging, brief J; a group, brief M answer 1a); with none and no kept
// spot, its source when that is one spot; else nowhere. A 1-Robot or 2-Robot
// Swap with a kept spot and no staging is refused (brief M answer 1b).
func normalWaitsAt(claim *processes.NodeClaim, kinds domain.CoreNodeKinds) (string, error) {
	one := []processes.NodeClaim{*claim}
	return placesFor(one, one, kinds).newBinWaitsAt(claim, claim)
}

// directTripNeeds is the normal swap's refusal of rule 8's direct trip without
// its source, in REQUEST's words: one robot takes the old bin out, then
// fetches the new one from the inbound source. The outbound destination is
// requireOutboundDestination's.
func directTripNeeds(node *processes.Node, claim *processes.NodeClaim, what string) error {
	if claim.InboundSource == "" {
		return fmt.Errorf("node %s: %s is one robot's trip: it takes the old bin out, then fetches the new one "+
			"from the inbound source, and none is set", node.Name, what)
	}
	return nil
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
// says which carrier it fetches. The inbound-source pickup is the only leg
// that fetches a fresh carrier from the supermarket; the other pickups move
// bins already in the swap, so they keep their contents and must not be
// flagged. A steady swap's builders need no call: refillPickup sets the flag.
// A changeover's legs call it for carrierFor.
//
// carrierFor is what this leg SAYS about the carrier it fetches, and it is
// blank for almost every caller. Empty drops the full-bin content match, so
// this leg no longer hunts a full bin in the empty pool — but Core still
// resolves bin-type compatibility against a payload, and a silent step resolves
// against the ORDER's. That is the right answer everywhere except one place: a
// changeover swap carries the OUTGOING style's payload by necessity (its
// opening pickup has to find the bin on the line), so its refill leg was
// fetching a carrier of the type the cell was leaving (N1-c, sim 2026-08-24).
//
// Blank where the order already answers, so the wire is unchanged for every leg
// that does not need to disagree with it. refillCarrierPayload is the one
// function that decides.
func markInboundEmpty(steps []protocol.ComplexOrderStep, inboundSource, carrierFor string) {
	for i := range steps {
		if steps[i].Action == protocol.ActionPickup && steps[i].Node == inboundSource {
			steps[i].Empty = true
			steps[i].PayloadCode = carrierFor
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

// confirmPolicy answers "does this leg need a human receipt?" the only way that
// survives a new swap mode: a leg auto-confirms IFF it leaves no bin ON THE
// PROCESS NODE — the press itself, not the wider cell.
//
// CONFIRM means "a bin is on the machine and I signed for what is in it". The
// leg that put it there is the one the operator signs; a leg that only backfills
// an on-deck index position, or only takes a bin away, self-confirms. That is
// exactly one receipt per cycle in every STEADY-STATE mode and both flip states
// — pinned by TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement.
//
// IT DOES NOT HOLD ON THE CHANGEOVER PATH, and the doc used to say "every mode",
// which was not true. The changeover's packaging of the swap builders
// (assignSwap, in material_orders.go) never calls this function; it
// declares autoConfirm: true on legs that DO place a bin on the press.
//
// That is not an unreconciled disagreement with this predicate — it answers a
// different question. Steady state has no supervised moment, so the placement
// receipt is the only one there is. A changeover has one: the cutover, plus
// openPostCutoverVerify's live-CATID check after it. See assignSwap.
// Its one call site is BuildSwapDispatch, and it should stay that way.
//
// AutoConfirmA/AutoConfirmB were positional literals, and position is not what
// the operator signs for. The RefillBy flip (Robot 2) moves the supermarket trip
// between R1 and R2 without moving the press pickup or the press dropoff, so
// under the flip the leg carrying AutoConfirmA=false became the one ending at
// the SUPERMARKET. Springfield press trial 2026-09-02: the order landed
// `delivered` at the market and sat non-terminal until somebody at the press
// tapped CONFIRM for a tote they could not see, and until they did the card
// showed CONFIRM where REQUEST SWAP belonged.
//
// protocol.PlacesBinAt is the same predicate the supply/evac
// classifier, the delivered gate and Core's two dispatch predicates use, so all
// of them answer "which leg supplied the press" identically.
func confirmPolicy(claim *processes.NodeClaim, steps []protocol.ComplexOrderStep) bool {
	if len(steps) == 0 {
		return false
	}
	return !protocol.PlacesBinAt(steps, claim.CoreNodeName)
}

// requireOutboundDestination is the ONE refusal of a swap whose old carrier
// would leave for nowhere, for every mode whose steps drop it at the outbound
// destination: the modes flowspec requires the field for at save, so the save
// and the request ask the same question. Same words for every mode.
//
// WHY AT REQUEST, AND HERE. buildStep emits a dropoff with NO NODE for a blank
// field, and a node-less dropoff is the legitimate deferred destination
// reserved for dedicated-loader placement (Core's dispatch/complex_steps.go):
// Core cannot tell a missing setting from a deliberate deferral, so this is the
// last boundary that can. And it has to refuse the whole dispatch, not one leg:
// applyConsumePlan / applyProducePlan ship the supply leg to Core before they
// build the evac leg, behind a durable outbox with no compensating cancel.
//
// 2-Robot Swap learned it at Springfield, 2026-06-23 17:34:38: the ALN_001
// claim had no outbound_destination, the evac leg went out as [wait ALN_001,
// pickup ALN_001, dropoff <nowhere>] and never got a Core row, and its supply
// leg, Core order 2217, was left unpaired while the Edge's sibling_order_id
// said the pair was intact. Index Swap checked it since it was written.
// Sequential A/B and 1-Robot Swap did not (round 11): one order each, so
// nothing was stranded, but the robot was sent a dropoff with no node, a wedge
// the system is blamed for. The save refuses all four first; this is for a
// claim saved before that, or written around the save.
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

// normalSwapNeeds is what a normal swap refuses beyond its destination, in the
// words REQUEST and the save preview show: a 1-Robot Swap without both its
// stagings, a 2-Robot Swap with nowhere for the new cart to wait (rule 6,
// normalWaitsAt: its waitsAt and waitErr; a row with no staging and no source
// it can wait at, or with no staging beside a keep-staged spot, has nowhere),
// an Index Swap without its back position. With nowhere to wait (a 1-Robot
// Swap with No staging, a 2-Robot Swap rule 6 gives no place) the swap is rule
// 8's direct trip (brief M answer 2), which needs an inbound source: refused
// by name without one. The save refuses each first; this is for a claim saved
// before that, or written around the save.
//
// Every read of claim.OutboundDestination in the door is the evac leg's
// dropoff, "where does the carrier leaving this cell go", aimed at the
// requested claim's outbound whatever stands on the cell. A carrier of another
// part is Core's to send home: Core holds the bin and sends a carrier aimed at
// another part's outbound to its own claim's (dispatch's by-contents choice).
// InboundSource is the supply leg's: it fetches what was asked for.
func normalSwapNeeds(node *processes.Node, claim *processes.NodeClaim, waitsAt string, waitErr error) error {
	switch claim.SwapMode {
	case protocol.SwapModeSingleRobot:
		// A keep-staged claim's swap is this same swap: its carrier comes from the
		// spot (refillPickup), and where the spot is the inbound staging there is
		// no fetch to stage it (stageSteps). Decided by the claim's configuration,
		// never by what Core says is standing there. Both stagings, or neither:
		// No staging is the direct trip.
		if waitErr != nil {
			return fmt.Errorf("node %s: single-robot swap requires inbound and outbound staging nodes here: "+
				"it fetches its cart from its keep-staged spot, and a kept spot needs a staging node", node.Name)
		}
		if (claim.InboundStaging == "") != (claim.OutboundStaging == "") {
			return fmt.Errorf("node %s: single-robot swap requires inbound and outbound staging nodes, "+
				"or neither (No staging)", node.Name)
		}
		if claim.InboundStaging == "" {
			return directTripNeeds(node, claim, "single-robot swap with No staging")
		}
	case protocol.SwapModeTwoRobot:
		if waitErr != nil {
			return fmt.Errorf("node %s: two-robot swap has nowhere for the new cart to wait: "+
				"set an inbound staging node, or an inbound source it can wait at", node.Name)
		}
		if waitsAt == "" {
			return directTripNeeds(node, claim, "two-robot swap with nowhere for the new cart to wait")
		}
	case protocol.SwapModeTwoRobotPressIndex:
		if claim.PairedCoreNode == "" {
			return fmt.Errorf("node %s: two_robot_press_index requires paired_core_node (back position)", node.Name)
		}
	}
	return nil
}
