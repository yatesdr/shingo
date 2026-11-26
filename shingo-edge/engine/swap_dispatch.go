package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

// SwapDispatch describes the per-mode complex-order dispatch shape — what
// step lists, in what arity, with what flags. Direction-agnostic: produce
// and consume both consume this for sequential / single_robot / two_robot /
// two_robot_press_index. Modes that produce no complex orders (produce
// simple = ingest only; consume simple = bare move) bypass this entirely
// and the per-direction planner handles them.
//
// The robot doesn't care whether the bin is filling or emptying; the
// choreography is the same. SwapDispatch enforces that by being the single
// source of truth for "given this swap mode, which step lists at which
// arity with which flags?" — the produce and consume planners both call
// BuildSwapDispatch instead of duplicating the switch.
type SwapDispatch struct {
	CycleMode protocol.SwapMode

	// ProcessNode is the line node both legs belong to (= claim.CoreNodeName).
	// Threaded into ComplexOrderRequest.ProcessNode so Core can pick the
	// line bin for order.BinID at claim time and at release-time fallback.
	ProcessNode string

	StepsA []protocol.ComplexOrderStep
	// DeliveryNodeA is Leg A's actual final dropoff, derived from StepsA — never
	// assumed to be the process node. It was previously hardcoded to
	// claim.CoreNodeName, which is a lie for any mode whose A-leg ends somewhere
	// else: a press-index R1 ends at the paired INDEX node, and a single-robot
	// A-leg ends at the outbound destination. Storing the press there is what let
	// wiring_delivered's gate bind the wrong bin (HK 2026-07-14).
	DeliveryNodeA string

	// AutoConfirmA / AutoConfirmB are DERIVED, never positional — see
	// confirmPolicy. A leg auto-confirms iff it leaves no bin on the process
	// node; the leg that placed one there is the leg the operator signs for.
	AutoConfirmA bool

	// StepsB is the second leg of a pair, nil for a mode whose swap is one
	// order.
	StepsB       []protocol.ComplexOrderStep
	AutoConfirmB bool

	// FollowOns is how many orders the pair leaves to be made after a lift:
	// one per position its legs lift from and set nothing down on
	// (followOnPositions), a sequential line's backfill. The plans count them
	// (OrderCount), so the episode expects them.
	FollowOns int `json:",omitempty"`
}

// BuildSwapDispatch validates per-mode required fields and returns the
// dispatch for the four complex-order swap modes. Returns (nil, nil) for
// claim.SwapMode == "simple" / any unrecognised value — the per-
// direction planner is expected to handle those (consume issues a bare
// move order; produce issues an ingest-only order). Pure — no DB or fleet
// calls.
//
// Per-mode field validation matches the inline switches in
// RequestProduceSwap and requestNodeFromClaim verbatim, so error
// messages stay diff-stable across the refactor.
//
// A produce claim's fetch (the fresh carrier from the supermarket) is an
// EMPTY pickup, the store dual of a consume node's full retrieve: each builder
// gets it from refillPickup, which sets the flag, so nothing here marks it.
func BuildSwapDispatch(node *processes.Node, claim *processes.NodeClaim) (*SwapDispatch, error) {
	disp, err := buildSwapDispatch(node, claim)
	if err != nil || disp == nil {
		return disp, err
	}
	// Derive Leg A's delivery node from its own steps rather than asserting it is
	// the process node. The per-mode builders are the single source of truth for
	// where a leg ends; anything that restates it by hand can drift out of step
	// with them, and did — see DeliveryNodeA.
	disp.DeliveryNodeA = finalDropoff(disp.StepsA)
	disp.FollowOns = len(followOnPositions(claim.Positions(), disp.StepsA, disp.StepsB))
	return disp, nil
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
// which was not true. The changeover builders (buildTwoRobotChangeoverSwap,
// buildPressIndexChangeoverSwap in material_orders.go) never call this function;
// they hardcode autoConfirm: true on legs that DO place a bin on the press.
//
// That is not an unreconciled disagreement with this predicate — it answers a
// different question. Steady state has no supervised moment, so the placement
// receipt is the only one there is. A changeover has one: the cutover, plus
// openPostCutoverVerify's live-CATID check after it. See
// buildTwoRobotChangeoverSwap. This predicate's six call sites are all in
// buildSwapDispatch, and it should stay that way.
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
	switch claim.SwapMode {
	case protocol.SwapModeSequential, protocol.SwapModeSingleRobot,
		protocol.SwapModeTwoRobot, protocol.SwapModeTwoRobotPressIndex:
		return fmt.Errorf("node %s: %s requires an outbound destination (where the old bin goes)",
			node.Name, domain.SwapModeWord(claim.SwapMode))
	}
	return nil
}

// Every read of claim.OutboundDestination below is the evac leg's dropoff,
// "where does the carrier leaving this cell go", aimed at the requested claim's
// outbound whatever stands on the cell. A carrier of another part is Core's to
// send home: Core holds the bin and sends a carrier aimed at another part's
// outbound to its own claim's (dispatch's by-contents choice). InboundSource is
// the supply leg's: it fetches what was asked for.
func buildSwapDispatch(node *processes.Node, claim *processes.NodeClaim) (*SwapDispatch, error) {
	if err := requireOutboundDestination(node, claim); err != nil {
		return nil, err
	}
	switch claim.SwapMode {
	case protocol.SwapModeSequential:
		stepsA := BuildSequentialRemovalSteps(claim)
		return &SwapDispatch{
			CycleMode:   protocol.SwapModeSequential,
			ProcessNode: claim.CoreNodeName,
			StepsA:      stepsA,
			// Falls out of the derived rule: the removal leg places nothing.
			AutoConfirmA: confirmPolicy(claim, stepsA),
		}, nil

	case protocol.SwapModeSingleRobot:
		if claim.InboundStaging == "" || claim.OutboundStaging == "" {
			return nil, fmt.Errorf("node %s: single-robot swap requires inbound and outbound staging nodes", node.Name)
		}
		// A keep-staged claim's swap is this same swap: its carrier comes from the
		// spot (refillPickup), and where the spot is the inbound staging there is
		// no fetch to stage it (stageSteps). Decided by the claim's configuration,
		// never by what Core says is standing there.
		stepsA := BuildSingleSwapSteps(claim)
		return &SwapDispatch{
			CycleMode:    protocol.SwapModeSingleRobot,
			ProcessNode:  claim.CoreNodeName,
			StepsA:       stepsA,
			AutoConfirmA: confirmPolicy(claim, stepsA),
		}, nil

	case protocol.SwapModeTwoRobot:
		// No staging waits at the source (InboundWaitsAt); a row with neither,
		// or with no staging beside a keep-staged spot, has nowhere for the
		// supply to wait. The save refuses both.
		if claim.InboundWaitsAt() == "" {
			return nil, fmt.Errorf("node %s: two-robot swap has nowhere for the new cart to wait: "+
				"set an inbound staging node, or an inbound source it can wait at", node.Name)
		}
		// The outbound destination is checked above, for every mode
		// (requireOutboundDestination); this mode is where it started.
		stepsA, stepsB := BuildTwoRobotSwapSteps(claim)
		return &SwapDispatch{
			CycleMode:    protocol.SwapModeTwoRobot,
			ProcessNode:  claim.CoreNodeName,
			StepsA:       stepsA,
			StepsB:       stepsB,
			AutoConfirmA: confirmPolicy(claim, stepsA),
			AutoConfirmB: confirmPolicy(claim, stepsB),
		}, nil

	case protocol.SwapModeTwoRobotPressIndex:
		if claim.PairedCoreNode == "" {
			return nil, fmt.Errorf("node %s: two_robot_press_index requires paired_core_node (back position)", node.Name)
		}
		stepsR1, stepsR2 := BuildTwoRobotPressIndexSwapSteps(claim)
		return &SwapDispatch{
			CycleMode:    protocol.SwapModeTwoRobotPressIndex,
			ProcessNode:  claim.CoreNodeName,
			StepsA:       stepsR1,
			StepsB:       stepsR2,
			AutoConfirmA: confirmPolicy(claim, stepsR1),
			AutoConfirmB: confirmPolicy(claim, stepsR2),
		}, nil
	}
	return nil, nil
}
