package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// Material movement step builders.
// These are pure functions that return ComplexOrderStep sequences from a
// StyleNodeClaim's routing config. They are used by both routine
// replenishment and changeover order construction.

// buildStep constructs a single ComplexOrderStep. Core auto-detects whether
// the node is a group (NGRP) and resolves it. Empty node triggers global
// fallback via payloadCode.
func buildStep(action, node string) protocol.ComplexOrderStep {
	if node != "" {
		return protocol.ComplexOrderStep{Action: action, Node: node}
	}
	return protocol.ComplexOrderStep{Action: action}
}

// stationWait builds a wait this station owns and advances, stamped with its
// kind and purpose. Every wait the step builders write is one: the swap's gates
// (the line has cleared, the tooling is done, the operator is ready, the
// changeover may cut over) are station facts Core cannot observe. It is a
// constructor so that no builder writes an unstamped wait.
// PIN: TestEveryEdgeAuthoredWaitIsStamped
//
// node may be empty: a bare wait is a split point with no drive-to, and is
// still station-owned.
func stationWait(node string, purpose release.Purpose) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{
		Action:   "wait",
		Node:     node,
		WaitKind: waitKindStation,
		Purpose:  string(purpose),
	}
}

// waitKindStation is orders.WaitKindStation, which is protocol.WaitKindStation:
// the one definition, which Core's dispatch.WaitKindStation aliases too.
// PIN: TestWaitKindStation_TheWireValue
const waitKindStation = orders.WaitKindStation

// stagingDropoff builds a dropoff at a staging node: it holds one bin and is
// reserved before a robot is sent (ExclusiveSlot). Only the cell config knows a
// station is a staging; Core sees a parentless station and its destination gates
// stand down, so unflagged, a second order takes the node while the first robot
// is on its way with a bin it then cannot put down. A tool change's carry-over
// trip sets down at staging without it (setCarryoverRoundTrip), undeclared.
// PIN: TestEveryStagingDropoffIsDeclared
//
// Not for line nodes: Core checks an exclusive dropoff before the sources are
// acquired, so an exclusive line node would hold the supply while its evac
// waits on the supply, a mutual wait no event ends (Core's Allocator.slotNeedsOver).
func stagingDropoff(node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{
		Action:        "dropoff",
		Node:          node,
		ExclusiveSlot: true,
	}
}

// BuildReleaseSteps builds steps to remove material from a node and send it
// to the configured outbound destination.
func BuildReleaseSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	return []protocol.ComplexOrderStep{
		{Action: "pickup", Node: claim.CoreNodeName},
		buildStep("dropoff", claim.OutboundDestination),
	}
}

// BuildStagedReleaseSteps is a drop's leg: a swap's out with the Ready wait,
// that is BuildReleaseSteps behind a wait at the source. The robot parks at the
// line and the order reaches staged before the pickup, so the operator can enter
// the partial bin's remaining count at the release prompt; after the release the
// bin goes to the outbound destination. The drop planner uses it, so a partial
// bin a changeover removes gets the same release-with-count gate as a swap's evac.
func BuildStagedReleaseSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	return swap{from: claim, wait: readyWait}.out()
}

// refillPickup is the one way to build "fetch a fresh carrier from the inbound
// source": every builder that opens a leg at InboundSource uses it, so the
// produce/consume question is answered where the step is built, never by a pass
// over the step list afterwards.
// PIN: TestArch_InboundPickupUsesRefillPickup, TestEveryChangeoverRefillFetchesAnEmpty
//
// Empty drops Core's full-bin content match but not bin-type compatibility,
// which resolves against the order's payload: the leaving style's on a
// changeover. So the step names the entering claim's payload when the two
// claims' payloads differ (refillCarrierPayload). A nil fromClaim names none:
// the callers that read only where the carrier comes from pass it.
func refillPickup(fromClaim, toClaim *processes.NodeClaim) protocol.ComplexOrderStep {
	// A keep-staged claim's carrier comes from its spot, in every swap mode:
	// one more node the full or the empty comes from instead of the market,
	// and every builder that fetches a fresh carrier asks here.
	if spotNode(toClaim) != "" {
		return spotPickup(toClaim)
	}
	step := buildStep("pickup", toClaim.InboundSource)
	// A produce node refills with an empty carrier, a consume node with a
	// payload-matched full, and this flag is the difference, with or without a
	// source (a blank one lets Core choose the bin).
	// PIN: TestRefill_AProduceRefillAsksForAnEmptyWithOrWithoutASource
	step.Empty = toClaim.Role == protocol.ClaimRoleProduce
	// Both roles name the payload on the step: a changeover's order carries the
	// leaving style's payload for its lift off the line (ALN_001), and a refill
	// that inherited it would fetch the outgoing part.
	// PIN: TestRefillPickup_ConsumeChangeoverAsksForTheIncomingPayload
	if fromClaim != nil {
		step.PayloadCode = refillCarrierPayload(fromClaim, toClaim)
	}
	return step
}

// stageSteps is how a swap that stages its incoming carrier gets it: prefix
// fetches it to at, where the new cart waits (rule 6,
// changeoverPlaces.newBinWaitsAt), and collect lifts it from there later. relay
// is the builder's own collect for a bin this order parked at at. fromClaim is
// the leaving claim, so a changeover's fetch can name its carrier's style; the
// normal swap passes its claim as both.
//
// A fetch at at itself builds no set-down: the carrier already stands where the
// swap collects it, so the fetch is the collect (a keep-staged claim naming its
// spot as its staging; a 2-Robot Swap with No staging, waiting at its source).
func stageSteps(fromClaim, toClaim *processes.NodeClaim, at string, relay protocol.ComplexOrderStep) (prefix []protocol.ComplexOrderStep, collect protocol.ComplexOrderStep) {
	if at == "" {
		return nil, relay
	}
	fetch := refillPickup(fromClaim, toClaim)
	if fetch.Node == at {
		return nil, fetch
	}
	return []protocol.ComplexOrderStep{fetch, stagingDropoff(at)}, relay
}

// relayPickup re-collects the bin this same order parked at node, where the new
// cart waits, a few steps earlier. It names nothing: Core reads a pickup at a
// node its own plan dropped on as a relay, not as a source.
func relayPickup(node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: "pickup", Node: node}
}

// spotPickup lifts the spare standing on a keep-staged claim's spot. It is a
// real source, not a relay, so it names the part and Core judges the bin as
// what the spare carries (carriesEmpty). On a consume line the spare is a full
// of the part; a full of another part, one counted to nothing, or an empty
// holds the leg. On a produce line the pickup is Empty and asks for an empty the
// part may ride (an empty of another type holds the leg, which is how a
// changeover's supply waits while the outgoing style's spare stands there), or
// a partial of the part when the part has a partial home. Core binds what the
// step says it lifts, so without Empty a produce spot pickup takes no empty.
// PIN: TestSpotPickup_HowTheStepFlagJudgesTheBin
func spotPickup(claim *processes.NodeClaim) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: spotNode(claim), PayloadCode: claim.PayloadCode,
		Empty: carriesEmpty(claim)}
}

// swap is the work at one position, the one shape the normal swap and the
// changeover are built from (rule 14): the old bin leaves on the leaving
// claim's settings and the new one comes on the entering claim's. The normal
// swap is a claim swapped with itself (normalSwap); a changeover swaps the
// leaving style's claim for the entering style's (buildChangeoverSwap). A
// swap is at one position: both claims name the same line node
// (DiffStyleClaims pairs claims by node; pressPosition synthesizes both at its
// position).
type swap struct {
	from, to *processes.NodeClaim
	// at is where the new bin waits for the line: a staging, a keep-staged
	// spot, or the node it is fetched from. park is where a one-robot swap
	// sets the old bin down while it brings the new one in.
	at, park string
	// wait builds the swap's waits, and is the one step a normal swap and a
	// changeover build differently: the Swap release (swapWait) or a
	// changeover's Ready (readyWait). It is a function so that each purpose is
	// named where its wait is written (TestStationWaitsNameAPurpose).
	wait func(node string) protocol.ComplexOrderStep
}

// normalSwap is the swap a claim makes in steady state: the claim on both
// sides, the new bin waiting where rule 6 says with no node list
// (normalWaitsAt), the old one parked where a changeover from it would park it
// (oldBinParksAt), and the Swap release.
func normalSwap(claim *processes.NodeClaim) swap {
	at, _ := normalWaitsAt(claim, domain.CoreNodeKinds{})
	return swap{from: claim, to: claim, at: at, park: oldBinParksAt(claim), wait: swapWait}
}

// swapWait is a normal swap's wait: hold at node for the Swap release.
func swapWait(node string) protocol.ComplexOrderStep {
	return stationWait(node, release.PurposeSwap)
}

// readyWait is a changeover's wait, and a drop's: hold at node for Ready.
func readyWait(node string) protocol.ComplexOrderStep {
	return stationWait(node, release.PurposeReady)
}

// out takes the old bin away: hold at the position, lift, take it to the
// leaving claim's outbound destination. It is a 2-Robot Swap's evac, an Index
// Swap's Robot 1 before its refill, a Sequential position's removal (Order A)
// and a drop's release.
func (s swap) out() []protocol.ComplexOrderStep {
	pos := s.from.CoreNodeName
	return []protocol.ComplexOrderStep{
		s.wait(pos),                   // drive to the position and hold
		{Action: "pickup", Node: pos}, // lift the old bin
		buildStep("dropoff", s.from.OutboundDestination), // to its destination
	}
}

// in brings the new bin: fetch it (refillPickup: an empty on a produce
// position, a payload-matched full on a consume one, from the keep-staged spot
// when there is one) and set it down on the position. A Sequential position's
// normal swap makes it a second order, Order B, at the release of its out
// (ensureSequentialBackfill), so it never passes through BuildSwapDispatch; a
// changeover and rule 8's direct trip chain it after out in one order.
func (s swap) in() []protocol.ComplexOrderStep {
	return []protocol.ComplexOrderStep{
		refillPickup(s.from, s.to),
		{Action: "dropoff", Node: s.to.CoreNodeName},
	}
}

// singleRobot is a 1-Robot Swap's one order:
//
//	1 fetch the new bin                 refillPickup
//	2 set it down where it waits (at)   none when it is fetched there
//	3 wait at the line
//	4 lift the old bin
//	5 park it (park)
//	6 collect the new bin from at
//	7 set it down on the line
//	8 lift the old bin from park
//	9 take it to the leaving claim's outbound destination
//
// When at is the node the new bin is fetched from, nothing stages it: the
// fetch comes after the park and is the collect (stageSteps). The collect is a
// relay (relayPickup), so Core reads it as the carrier this plan set down,
// never a stray bin on the node. The fetch names the entering part, because a
// changeover's order carries the leaving payload for its lift off the line.
// PIN: TestScenario_KeepStagedSingleRobot_TheCollectNeverTakesAStray
func (s swap) singleRobot() []protocol.ComplexOrderStep {
	stage, collect := stageSteps(s.from, s.to, s.at, relayPickup(s.at))
	return append(stage,
		s.wait(s.from.CoreNodeName), // 3
		protocol.ComplexOrderStep{Action: "pickup", Node: s.from.CoreNodeName}, // 4
		stagingDropoff(s.park), // 5
		collect,                // 6
		protocol.ComplexOrderStep{Action: "dropoff", Node: s.to.CoreNodeName}, // 7
		protocol.ComplexOrderStep{Action: "pickup", Node: s.park},             // 8
		buildStep("dropoff", s.from.OutboundDestination),                      // 9
	)
}

// twoRobot is a 2-Robot Swap's two orders. Robot 1, the supply, fetches the
// new bin, sets it down where it waits (at) and holds there, or holds under it
// at the node it is fetched from (No staging), then lifts it and sets it on
// the line. Robot 2 is out: it holds at the line and takes the old bin away.
// The Edge releases the evac first, then the supply.
//
// The supply's wait names the node where the new bin waits, so RDS reports
// WAITING and the order reaches "staged" on the Edge. A bare wait relies on
// the fleet reporting WAITING on an incremental order, and such an order can
// stay in_transit while parked, so the release would take two taps.
func (s swap) twoRobot() (supply, evac []protocol.ComplexOrderStep) {
	prefix, collect := stageSteps(s.from, s.to, s.at, relayPickup(s.at))
	supply = append(prefix,
		s.wait(s.at), // hold where the new bin waits until the line clears
		collect,      // lift it there
		protocol.ComplexOrderStep{Action: "dropoff", Node: s.to.CoreNodeName}, // set it on the line
	)
	return supply, s.out()
}

// pressIndex is an Index Swap's pair, on the leaving claim's press: the front
// is the line (CoreNodeName), the back its paired position.
//
//	R1: out: wait(front) → pickup(front) → dropoff(outbound) [→ fetch → dropoff(back)]
//	R2: wait(back) → pickup(back) → dropoff(front) [→ fetch → dropoff(back)]
//
// The refill (bracketed) goes by the leaving claim's RefillBy, a changeover
// included: on Robot 1, on Robot 2 after its last move, or on neither when
// Robot 3 brings it and the back is owed a follow-on (followOnPositions). Both
// legs open with a wait; the release layer orders the two lifts (release.PlanAct).
// A produce press's Robot 2 lifts an on-deck empty (Empty), a consume press's a
// full; the flag is only ever set, so the fetch's own flag composes with it.
// PIN: TestPressIndexSteadyState_IndexLegPicksUpEmpty, TestPressIndexFlipped_BothEmptyFlaggersCompose
func (s swap) pressIndex() (r1, r2 []protocol.ComplexOrderStep) {
	front, back := s.from.CoreNodeName, s.from.PairedCoreNode
	refill := []protocol.ComplexOrderStep{refillPickup(s.from, s.to), {Action: "dropoff", Node: back}}
	r1 = s.out()
	r2 = []protocol.ComplexOrderStep{
		s.wait(back),
		{Action: "pickup", Node: back, Empty: s.from.Role == protocol.ClaimRoleProduce},
		{Action: "dropoff", Node: front},
	}
	switch s.from.RefillBy.OrDefault() {
	case protocol.RefillByIndexRobot:
		r2 = append(r2, refill...)
	case protocol.RefillByOwnRobot:
		// Robot 3: neither leg fetches.
	default:
		r1 = append(r1, refill...)
	}
	return r1, r2
}

// BuildSingleSwapSteps is the normal 1-Robot Swap (swap.singleRobot), nil for
// a claim without both stagings, which buildSwapDispatch refuses first.
func BuildSingleSwapSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	if claim.InboundStaging == "" || claim.OutboundStaging == "" {
		return nil
	}
	return normalSwap(claim).singleRobot()
}

// BuildTwoRobotSwapSteps is the normal 2-Robot Swap (swap.twoRobot): Order A
// the supply, Order B the evac. Nil for a claim with nowhere for the new bin to
// wait, which buildSwapDispatch refuses first.
func BuildTwoRobotSwapSteps(claim *processes.NodeClaim) (orderA, orderB []protocol.ComplexOrderStep) {
	if at, err := normalWaitsAt(claim, domain.CoreNodeKinds{}); err != nil || at == "" {
		return nil, nil
	}
	return normalSwap(claim).twoRobot()
}

// BuildTwoRobotPressIndexSwapSteps is the normal Index Swap (swap.pressIndex).
// Nil for a claim without its back position or outbound destination, which
// buildSwapDispatch refuses first.
func BuildTwoRobotPressIndexSwapSteps(claim *processes.NodeClaim) (orderR1, orderR2 []protocol.ComplexOrderStep) {
	if claim.PairedCoreNode == "" || claim.OutboundDestination == "" {
		return nil, nil
	}
	return normalSwap(claim).pressIndex()
}

// BuildSequentialRemovalSteps is a Sequential position's normal Order A, its
// out: hold at the position, lift the old bin, take it to the destination.
func BuildSequentialRemovalSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	return normalSwap(claim).out()
}

// BuildSequentialBackfillSteps is a Sequential position's normal Order B, its
// in, created when the station's release of Order A at the line goes out
// (ensureSequentialBackfill), not before.
func BuildSequentialBackfillSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	return normalSwap(claim).in()
}

// The one door: swapAt picks the swap at a position for a normal swap and a
// changeover, by the leaving claim's swap type, and returns its legs. A normal
// swap is a claim swapped with itself (BuildSwapDispatch); a changeover is the
// leaving claim against the entering one (buildChangeoverSwap). Each caller
// keeps what the floor does differently at the two moments: the release
// (swapAsk.wait), the receipt (confirmPolicy, or the cutover), when a
// one-robot trip's bring is made (swapAsk.bringNow), and a refusal's words.

// swapLeg is one order of the swap at a position: whether it brings the new
// bin or takes the old one away, its steps, and what its order says beyond
// them.
type swapLeg struct {
	// brings: the leg sets the new bin on the line, a changeover's supply; else
	// it takes the old bin away, a changeover's evac. Declared by the type's arm,
	// never read off the steps: a 1-Robot Swap's one order and rule 8's direct
	// trip both lift the old bin and then set the new one down, and a changeover
	// gives them opposite slots (a drop's release and advanceEvacDropOnPickup
	// read the evac slot; the release's count and G9 read the steps,
	// liftsCartAt in release_load.go).
	brings bool
	steps  []protocol.ComplexOrderStep
	// carriesLeaving: the order this leg opens names the leaving style's part,
	// because a pickup in it lifts an old bin the pickup filters for (ALN_001):
	// an Index Swap's index leg, a one-robot trip that opens on an old bin. A
	// changeover names it on every leg that takes the old bin away whatever this
	// says (assignSwap); the normal swap's order carries the claim's own part.
	carriesLeaving bool
	// curtainWait: the order's opening wait carries the creation's standing
	// intent (S7, createComplexFromSpec): a press position's trip.
	curtainWait bool
}

// positionSwap is the door's answer at one position.
type positionSwap struct {
	// position is the line node the swap works (the leaving claim's).
	position string
	// legs is the swap's orders in the order a normal swap creates them: a
	// 2-Robot Swap's supply then evac, an Index Swap's Robot 1 then Robot 2, a
	// 1-Robot Swap's one. For a trip, its take-away then its bring.
	legs []swapLeg
	// trip: the swap is one robot's take-away and then its bring at the
	// position (a Sequential position, a press position by itself, rule 8's
	// direct trip). A normal swap sends the take-away and makes the bring at its
	// release (ensureSequentialBackfill); a changeover chains the two in one
	// order (assignSwap).
	trip bool
	// noPlace: rule 8, nowhere for the new bin to wait, so the trip.
	noPlace bool
}

// swapAsk is what a caller says to the door beyond the two claims.
type swapAsk struct {
	// wait is the release every wait of the swap holds for: a normal swap's
	// Swap (swapWait) or a changeover's Ready (readyWait).
	wait func(node string) protocol.ComplexOrderStep
	// waitsAt is where the new bin waits for the line: rule 6
	// (changeoverPlaces.newBinWaitsAt), a normal swap asking it with its claim
	// on both sides (normalWaitsAt). "" is no place (the direct trip); an error
	// is rule 6's refusal.
	waitsAt func(from, to *processes.NodeClaim) (string, error)
	// bringNow: a trip's bring is made now, chained to its take-away (a
	// changeover), so the trip needs the entering style's source and a
	// Sequential pair its parked side now. A normal swap makes the bring at the
	// take-away's release, from the claim as stored then.
	bringNow bool
	// parked is a Sequential A/B pair's parked side at a changeover
	// (resolveSequentialActivePull), "" otherwise.
	parked string
}

// swapAt is the one door: the swap at the leaving claim's position, from it to
// the entering claim, by the leaving claim's swap type:
//
//	single_robot           one order: stage the new bin where it waits (ask.waitsAt), park the
//	                       old one on outbound staging (oldBinParksAt), set the new one down,
//	                       take the old one on
//	two_robot              Robot 1 brings the new bin to where it waits and holds; Robot 2 lifts
//	                       the old bin to its destination; both go on the release
//	two_robot_press_index  the press's pair on the leaving claim's geometry (pressIndex)
//	sequential             the position's own trip (buildSequentialPerPositionSwap)
//	press_position         one index-press position by itself, the same trip
//	                       (buildPressIndexPerPositionSwap)
//
// A 1-Robot or 2-Robot Swap with no place for the new bin, or a 1-Robot Swap
// with neither staging, is the direct trip (directTrip). The planner never
// asks it for a position the tool change clears: it builds the tool change's
// trip there (planClearingAction). Any other type is refused,
// naming it (cannotPlanError, Field SwapMode), never planned as another type's;
// a missing field is refused naming the field and the side (lacking).
func swapAt(from, to *processes.NodeClaim, ask swapAsk) (positionSwap, error) {
	s := swap{from: from, to: to, wait: ask.wait}
	switch from.SwapMode {
	case protocol.SwapModeSingleRobot:
		at, err := ask.waitsAt(from, to)
		if err != nil {
			return positionSwap{}, err
		}
		s.park = oldBinParksAt(from)
		switch {
		case s.park == "" && from.InboundStaging == "":
			// No staging: nowhere to park the old bin, so one robot takes it
			// out first, then brings the new one (rule 8's direct trip).
			return directTrip(from, to, ask)
		case s.park == "":
			return positionSwap{}, lacking(flowspec.SideFrom, flowspec.OutboundStaging)
		}
		if s.at = at; s.at == "" {
			return directTrip(from, to, ask)
		}
		if from.OutboundDestination == "" {
			return positionSwap{}, lacking(flowspec.SideFrom, flowspec.OutboundDestination)
		}
		return positionSwap{position: from.CoreNodeName, legs: []swapLeg{{steps: s.singleRobot(), carriesLeaving: true}}}, nil
	case protocol.SwapModeTwoRobot:
		at, err := ask.waitsAt(from, to)
		if err != nil {
			return positionSwap{}, err
		}
		if s.at = at; s.at == "" {
			return directTrip(from, to, ask)
		}
		if from.OutboundDestination == "" {
			return positionSwap{}, lacking(flowspec.SideFrom, flowspec.OutboundDestination)
		}
		supply, evac := s.twoRobot()
		return positionSwap{position: from.CoreNodeName, legs: []swapLeg{
			{brings: true, steps: supply},
			{steps: evac, carriesLeaving: true},
		}}, nil
	case protocol.SwapModeTwoRobotPressIndex:
		if from.PairedCoreNode == "" {
			return positionSwap{}, lacking(flowspec.SideFrom, flowspec.PairedCoreNode)
		}
		if from.OutboundDestination == "" {
			return positionSwap{}, lacking(flowspec.SideFrom, flowspec.OutboundDestination)
		}
		// Robot 2 indexes the back onto the front and lifts an old tote there,
		// so its order names the leaving part, or a consume index finds no bin
		// (ALN_001); a produce index is Empty and takes the empty whatever the
		// part. The fetch names the entering carrier (refillPickup).
		r1, r2 := s.pressIndex()
		return positionSwap{position: from.CoreNodeName, legs: []swapLeg{
			{steps: r1, carriesLeaving: true},
			{brings: true, steps: r2, carriesLeaving: true},
		}}, nil
	case protocol.SwapModeSequential:
		return buildSequentialPerPositionSwap(from, to, ask)
	case pressPositionSwapMode:
		return buildPressIndexPerPositionSwap(from, to, ask)
	}
	return positionSwap{}, &cannotPlanError{Side: flowspec.SideFrom, Field: flowspec.SwapMode, Mode: from.SwapMode}
}

// trip is a one-robot trip at the swap's position: its take-away (out) and its
// bring (in). onDeckEmpty flags the take-away's lift as an empty (the parked
// side of a produce Sequential pair), whose order then names no leaving part;
// curtain says the opening wait carries the creation's standing intent.
func (s swap) trip(onDeckEmpty, curtain bool) positionSwap {
	out := s.out()
	out[1].Empty = onDeckEmpty // out's lift
	return positionSwap{position: s.from.CoreNodeName, trip: true, legs: []swapLeg{
		{steps: out, carriesLeaving: !onDeckEmpty, curtainWait: curtain},
		{brings: true, steps: s.in()},
	}}
}

// changeoverOrders is the orders a changeover's swap at one position hands the
// applier: the action's supply and evac as assignSwap makes them, both nil when
// the pair cannot be planned.
type changeoverOrders struct {
	supply, evac *changeover.OrderSpec
}

// SupplySteps and EvacSteps are the two orders' steps, nil for an order the
// swap does not make (exported for the integration scenarios, which build a
// changeover's order from the Edge's builders).
func (o changeoverOrders) SupplySteps() []protocol.ComplexOrderStep {
	if o.supply == nil || o.supply.Complex == nil {
		return nil
	}
	return o.supply.Complex.Steps
}

func (o changeoverOrders) EvacSteps() []protocol.ComplexOrderStep {
	if o.evac == nil || o.evac.Complex == nil {
		return nil
	}
	return o.evac.Complex.Steps
}

// BuildSwapChangeoverSteps is the orders the changeover's swap at one pair of
// claims hands the applier (changeoverOrders), rule 6's spots read from those
// two claims only: no line position or keep-staged spot of the rest of either
// style is excluded, and every source is one spot (changeoverPlaces' zero
// value). Both nil when the pair cannot be planned. The planner calls
// buildChangeoverSwap with the plan's places; this is the builders' door for
// the step tests. activeNode is unused: which side a sequential claim is on is
// decided against the parked one.
func BuildSwapChangeoverSteps(fromClaim, toClaim *processes.NodeClaim, inactiveNode, activeNode string) changeoverOrders {
	_ = activeNode
	sw, err := buildChangeoverSwap(fromClaim, toClaim, inactiveNode, changeoverPlaces{})
	if err != nil {
		return changeoverOrders{}
	}
	var a changeover.NodeAction
	assignSwap(&a, fromClaim.CoreNodeName, fromClaim.PayloadCode, sw)
	return changeoverOrders{supply: a.SupplyOrder, evac: a.EvacOrder}
}

// buildChangeoverSwap is the changeover's ask of the door (swapAt): the swap at
// a position both styles use (rule 7 as built: by the leaving style's swap
// type), with the changeover's Ready wait, rule 6's spots (places) where the
// swap holds a bin at a spot, a trip's bring chained now, and inactiveNode the
// parked side of a sequential A/B pair (resolveSequentialActivePull). The
// error, when it cannot be built, names the field and the style
// (cannotPlanError).
func buildChangeoverSwap(fromClaim, toClaim *processes.NodeClaim, inactiveNode string, places changeoverPlaces) (positionSwap, error) {
	return swapAt(fromClaim, toClaim, swapAsk{wait: readyWait, waitsAt: places.newBinWaitsAt, bringNow: true, parked: inactiveNode})
}

// assignSwap wires the door's swap at a position into the action's supply and
// evac orders (processNode is both legs' line node, leavingPart the leaving
// style's part). The leg that brings the new bin is the supply, delivered where
// its steps end, naming leavingPart only when it lifts an old bin on its way;
// the leg that takes the old bin away is the evac, naming leavingPart (see
// docs/changeover-rules.md, rule 3). A trip is one order, take-away then bring,
// in the supply slot. Every leg auto-confirms, whatever confirmPolicy would
// say: a changeover's receipt is its cutover (see docs/order-lifecycle.md,
// "Departed legs and cell-done").
// PIN: TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload
func assignSwap(action *changeover.NodeAction, processNode, leavingPart string, sw positionSwap) {
	named := func(l swapLeg) string {
		if l.carriesLeaving {
			return leavingPart
		}
		return ""
	}
	if sw.trip {
		takeAway, bring := sw.legs[0], sw.legs[1]
		steps := append(append([]protocol.ComplexOrderStep(nil), takeAway.steps...), bring.steps...)
		action.SupplyOrder = complexSpecWithPayload(sw.position, processNode, steps, true, named(takeAway))
		action.SupplyOrder.Complex.CurtainWaits = takeAway.curtainWait
		return
	}
	for _, l := range sw.legs {
		if l.brings {
			action.SupplyOrder = complexSpecWithPayload(finalDropoff(l.steps), processNode, l.steps, true, named(l))
			continue
		}
		action.EvacOrder = complexSpecWithPayload("", processNode, l.steps, true, leavingPart)
	}
}

// directTrip is rule 8: one robot waits at the line, lifts the old bin, takes
// it to the leaving style's destination, fetches the new bin from the entering
// style's source after the release and sets it down. It is the trip a one-node
// Sequential A/B makes (buildSequentialPerPositionSwap with no parked side),
// and needs those two fields only.
func directTrip(fromClaim, toClaim *processes.NodeClaim, ask swapAsk) (positionSwap, error) {
	if err := needsDirectTripFields(fromClaim, toClaim); err != nil {
		return positionSwap{}, err
	}
	sw := swap{from: fromClaim, to: toClaim, wait: ask.wait}.trip(false, false)
	sw.noPlace = true
	return sw, nil
}

// buildPressIndexPerPositionSwap is one position of an index press planned by
// itself (a press_position claim, domain.SynthesizePositionClaim): one order of five
// steps, released at the position like every lift off a line position.
//
//	wait(my position)         ready: the release (the ingest ships; Core chooses the drop)
//	pickup(my position)       evac old bin
//	dropoff(OutboundDestination)
//	pickup(InboundSource)     fetch new bin
//	dropoff(my position)      deliver new bin
//
// Each position gets its own NodeAction, so the press's robots run in
// parallel; a position only one style uses reaches the planner as a drop or an
// add instead. The changeover chains the trip in one order (assignSwap). A
// missing destination or source is refused naming the field and the style
// (needsDirectTripFields): nothing validates the synthesized claims before this.
func buildPressIndexPerPositionSwap(fromClaim, toClaim *processes.NodeClaim, ask swapAsk) (positionSwap, error) {
	if err := needsDirectTripFields(fromClaim, toClaim); err != nil {
		return positionSwap{}, err
	}
	// The lift off the position goes through its release (out's wait), where
	// the count is final. The opening pickup lifts the old bin, so the order
	// names the leaving part; in's fetch names the entering carrier
	// (refillPickup). The opening wait carries the curtain's standing intent.
	return swap{from: fromClaim, to: toClaim, wait: ask.wait}.trip(false, true), nil
}

// toolChangeTrip is a tool change's trip at one marked position, made of two
// parts: takeOut, the old cart off the line, and bringAndHold, the new cart
// fetched and held for Tooling done. One robot makes both in one order
// (buildToolingEvacSteps); a choreography in which a second robot brings the
// new cart would issue the two parts as two orders.
type toolChangeTrip struct {
	position string
	// from and to are the position's claims: synthesized for a press position
	// (domain.SynthesizePositionClaim), the claims standing on it otherwise.
	from, to *processes.NodeClaim
	// holdAt is where the new cart waits for Tooling done (toolChangeHoldAt),
	// "" for its source.
	holdAt string
	// onDeckEmpty flags takeOut's lift as an empty: a produce Sequential pair's
	// parked side holds an on-deck empty, as swap.trip's flag says.
	onDeckEmpty bool
}

// takeOut lifts the cart that blocks the tool and takes it wherever this
// cell's bins ordinarily go: the leaving claim's outbound destination.
//
//	pickup(position)    lift the carrier that blocks the tool
//	dropoff(outbound)   get it off the line
func (c toolChangeTrip) takeOut() []protocol.ComplexOrderStep {
	return []protocol.ComplexOrderStep{
		{Action: "pickup", Node: c.position, Empty: c.onDeckEmpty},
		buildStep("dropoff", c.from.OutboundDestination),
	}
}

// bringAndHold fetches the entering style's cart (refillPickup), holds it for
// Tooling done, and sets it down on the position.
//
//	pickup(inboundSource) fetch the incoming style's carrier
//	wait(holdAt)          the Tooling done gate, at inbound staging
//	dropoff(position)     deliver on release
//
// The robot waits at the staging holding the carrier, out of the cell: a tool
// change can take a shift, and a robot idling on the line apron blocks the
// millwrights' access. Held at its source, the robot waits under the cart
// where it sits and lifts it on the release (the No-staging shape: a wait,
// then the pickup at the same node).
func (c toolChangeTrip) bringAndHold() []protocol.ComplexOrderStep {
	refill := refillPickup(c.from, c.to)
	if c.holdAt == "" {
		return []protocol.ComplexOrderStep{
			stationWait(refill.Node, release.PurposeToolingDone),
			refill,
			{Action: "dropoff", Node: c.position},
		}
	}
	return []protocol.ComplexOrderStep{
		refill,
		stationWait(c.holdAt, release.PurposeToolingDone),
		{Action: "dropoff", Node: c.position},
	}
}

// needs is what the trip cannot be built without, its own fields and none of
// the swap type's: where the old cart goes, and a place to hold the new one (a
// staging, a kept spot, or a named source to wait at).
func (c toolChangeTrip) needs() error {
	switch {
	case c.from.OutboundDestination == "":
		return lacking(flowspec.SideFrom, flowspec.OutboundDestination)
	case c.holdAt == "" && refillPickup(c.from, c.to).Node == "":
		return lacking(flowspec.SideTo, flowspec.InboundSource)
	}
	return nil
}

// buildToolingEvacSteps is the tool change's trip as one robot makes it, in
// one order: the take-out, then the bring-and-hold. Every line mode's marked
// position takes this shape (planClearingAction), once needs passes.
func buildToolingEvacSteps(c toolChangeTrip) []protocol.ComplexOrderStep {
	return append(c.takeOut(), c.bringAndHold()...)
}

// buildSequentialPerPositionSwap builds one position's swap for a Sequential
// A/B line: a wait at the position, then the direct trip; each position has its
// own order and its own release (docs/changeover-rules.md, rule 10).
//
//	wait(my position)                   — the operator's release
//	pickup(my position)                 — lift what is standing here
//	dropoff(OutboundDestination)
//	refillPickup(fromClaim, toClaim)    — fetch the incoming style's carrier
//	dropoff(my position)                — deliver it
//
// The active side lifts the leaving style's partial, so its order names the
// leaving part; a produce pair's parked side (ask.parked) holds an on-deck
// empty, so its lift is Empty and names none. A position with no partner is a
// one-node line, its active side. With ask.bringNow (a changeover) missing
// fields are refused (needsDirectTripFields), and so is a pair with no parked side.
// PIN: TestBuildSwapChangeoverSteps_Sequential_ParkedSideWaitsAtItsOwnNode, TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode
func buildSequentialPerPositionSwap(fromClaim, toClaim *processes.NodeClaim, ask swapAsk) (positionSwap, error) {
	if ask.bringNow {
		if err := needsDirectTripFields(fromClaim, toClaim); err != nil {
			return positionSwap{}, err
		}
		if fromClaim.PairedCoreNode != "" && ask.parked == "" {
			return positionSwap{}, fmt.Errorf("the A/B pair %s/%s has no parked side", fromClaim.CoreNodeName, fromClaim.PairedCoreNode)
		}
	}
	parked := fromClaim.PairedCoreNode != "" && fromClaim.CoreNodeName == ask.parked
	onDeckEmpty := parked && fromClaim.Role == protocol.ClaimRoleProduce

	// Each side waits at its own node and fetches the new bin only after the
	// old one clears, so a per-node release can be held indefinitely with
	// nothing standing in the aisle. Only a lift of an old bin names the
	// leaving part: the parked produce side lifts an empty.
	return swap{from: fromClaim, to: toClaim, wait: ask.wait}.trip(onDeckEmpty, false), nil
}

// needsDirectTripFields is what a five-step trip at one position cannot do
// without (the sequential's, a press position's, rule 8's): where the old bin
// goes and where the new one comes from. A claim with no position of its own
// is the planner's mistake, not a field, and says so.
func needsDirectTripFields(fromClaim, toClaim *processes.NodeClaim) error {
	switch {
	case fromClaim == nil || toClaim == nil || fromClaim.CoreNodeName == "":
		return fmt.Errorf("a swap needs both claims at one position")
	case fromClaim.OutboundDestination == "":
		return lacking(flowspec.SideFrom, flowspec.OutboundDestination)
	case toClaim.InboundSource == "":
		return lacking(flowspec.SideTo, flowspec.InboundSource)
	}
	return nil
}
