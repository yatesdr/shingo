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

// stationWait builds a wait THIS STATION owns and advances — every wait in this
// file is one. The swap choreography's gates are all station facts: the line has
// cleared, the tooling is done, the operator is ready, the changeover may cut
// over. Core cannot observe any of them, which is precisely why they are waits.
//
// ── IT IS A CONSTRUCTOR SO THE NEXT ONE CANNOT FORGET ─────────────────────
//
// These were twenty-two raw `{Action: "wait", ...}` literals. Every one carried
// its ownership implicitly, in the fact that Core's splice had not touched it —
// which the Edge could not see and the HMI could not render. A twenty-third
// literal would have been added unstamped without anything noticing, so the
// stamp lives in one function and TestEveryEdgeAuthoredWaitIsStamped walks every
// builder's output to keep it that way.
//
// node may be empty: a bare wait is a split point with no drive-to (the shared
// "tooling done" / "ready" gates), and it is no less station-owned for it.
func stationWait(node string, purpose release.Purpose) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{
		Action:   "wait",
		Node:     node,
		WaitKind: waitKindStation,
		Purpose:  string(purpose),
	}
}

// waitKindStation is orders.WaitKindStation, which is protocol.WaitKindStation:
// the one definition, which Core's dispatch.WaitKindStation aliases too. Its
// wire value is pinned by TestWaitKindStation_TheWireValue (protocol).
const waitKindStation = orders.WaitKindStation

// stagingDropoff builds a dropoff at a STAGING node — one that holds a single
// bin and must be reserved before a robot is sent to it.
//
// ── WHY THE STATION HAS TO SAY SO ─────────────────────────────────────────
//
// Core gates its destination checks on node ROLE, and a staging node fails that
// test: it is seeded as a station with no parent, so Core reads it as "not a
// storage slot" and BOTH destination gates stand down. Nothing reserves it,
// nothing checks it is free, and a second order is free to take it.
//
// Core cannot fix that by looking harder. Every station shares one node type,
// and the inbound/outbound staging designation lives HERE, in the cell config,
// which Core does not have. We are the only party that knows.
//
// Undeclared, nothing asks whether the node is free: a second order takes it
// while the first robot is on its way, and that robot arrives holding a bin it
// cannot put down. (A Springfield 2026-08-12 attribution stood here; §R.112's
// plant queries falsified it — protocol.ComplexOrderStep.ExclusiveSlot carries
// the one full record. The gap is reachable on its own terms.)
//
// ── A CONSTRUCTOR, FOR THE REASON stationWait IS ONE ──────────────────────
//
// There are eight of these across this file and they are easy to add a ninth to.
// An untagged one is not a compile error and not a test failure anywhere near
// itself — it is a robot standing at an occupied node weeks later, which is
// exactly how the first eight came to be untagged. TestEveryStagingDropoffIsDeclared
// walks every builder's output and keeps it that way.
//
// NOT FOR LINE NODES. Declaring a line dropoff exclusive would gate a supply leg
// on a node its sibling evac is on the way to clear, which re-creates the
// deadlock Core's 2b05dce fixed. Line dropoffs stay plain literals.
//
// THE FENCE IS RIGHT; THAT SENTENCE IS NOT WHAT MAKES IT RIGHT. "Its sibling is
// on the way to clear it" describes a race, and a race is something a wait can
// win. What cannot be won is the PHASE: Core's exclusive-dropoff check runs
// before the sources are acquired, so an exclusive line node holds the supply at
// CLAIMING time while its evac — held on the supply securing a bin — is at the
// same phase waiting for it. Neither is on the way anywhere yet. Two legs each
// waiting for the other to acquire is a mutual wait no event ends, which is why
// this is a fence rather than a tuning knob. See reserveComplexDestination in
// shingo-core/dispatch/complex_dispatch.go, which states the same rule from the
// other side.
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

// BuildStagedReleaseSteps is the drop's leg, a swap's out with the Ready wait:
// BuildReleaseSteps with a leading wait-with-node at the source. The robot drives to the lineside, parks, and the order
// reaches status=staged before pickup — giving the operator a chance to
// inspect the partial bin and enter the remaining count at the standard
// release-prompt dialog. After release, the bin is picked up and routed to
// the outbound destination unattended.
//
// Used by the drop planner so a partial bin removed during a changeover gets
// the same release-with-count gate the swap-evac path uses, rather than
// silently disappearing.
func BuildStagedReleaseSteps(claim *processes.NodeClaim) []protocol.ComplexOrderStep {
	return swap{from: claim, wait: readyWait}.out()
}

// refillPickup is the ONE way to express "fetch a fresh carrier from the
// inbound source". Every builder that opens a leg at InboundSource must use it,
// and TestArch_InboundPickupUsesRefillPickup fails the build if one does not.
//
// THE SENTENCE ABOVE WAS FALSE WHEN IT WAS WRITTEN, which is its own defect:
// five builders in this file opened their inbound leg with a raw
// buildStep("pickup", claim.InboundSource) and got the Empty flag from a
// post-hoc markInboundEmpty pass in BuildSwapDispatch instead. Three of those
// five carried their own Role == Produce guard as well; two carried nothing and
// were correct only because a caller fixed them up afterwards — the exact
// arrangement this constructor was written to abolish, still standing under a
// comment claiming it had been.
//
// The five are converted and the arch test is what keeps the claim true. Go
// cannot make it unwriteable: buildStep is already unexported and every bypass
// was inside this same file, so there is no visibility boundary left to move.
// A grep-based structural test is the strongest rung actually available here,
// and saying so is better than a comment that asserts a coverage it does not
// have.
//
// ── WHY A CONSTRUCTOR, AND NOT A CALL AFTER THE STEP LIST ─────────────────
//
// The Empty flag was set by a markInboundEmpty call placed AFTER the builder's
// step literal, and each builder had to remember it on its own. Eight builders
// emit an inbound pickup; five of them forgot. The forgetting is invisible:
// an unflagged pickup is not a compile error and not a test failure anywhere
// near itself — it is an order that asks Core for a FULL bin of the incoming
// part number inside the empty-carrier supermarket, which no inventory can
// satisfy, so the order parks on "no bin of requested payload" and retries
// until a person cancels it. That is Hopkinsville PLN_03/PLN_06 on 2026-08-26
// and 2026-08-27: the two-robot changeover builder (then
// buildTwoRobotChangeoverSwap, merged into swap.twoRobot since) had never
// carried the call since it was written (e02a526b, 2026-05-03) and had never
// produced a working order.
//
// git log -S markInboundEmpty tells the rest: ten commits, most of them fixes
// re-adding the same call to one more builder after it stalled a floor —
// b62e1552 (sequential backfill), 3832e88d (single_robot backfill), 30630c70
// (press-index). Same defect, seven times, because the invariant lived at the
// leaf instead of at the boundary.
//
// This is stagingDropoff's remedy applied to the sibling flag: make the wrong
// step hard to write, so the mistake is "used the wrong constructor" — visible
// in review, at the line where the step is built — rather than "omitted a call
// eight lines below". TestEveryChangeoverRefillFetchesAnEmpty walks
// ConfigurableSwapModes and keeps it that way.
//
// ── WHY IT NAMES A PAYLOAD, AND ONLY SOMETIMES ────────────────────────────
//
// Empty drops the full-bin CONTENT match but not bin-type compatibility, which
// still resolves against the ORDER's payload — the OUTGOING style's on a
// changeover. So a refill leg that changes carrier type has to say which style
// its carrier is for, or it fetches the type the cell is leaving (N1-c, sim
// 2026-08-24). refillCarrierPayload answers that and returns "" when the two
// styles agree, keeping the wire byte-identical for changeovers that do not
// change carrier type.
//
// fromClaim is nil at the call sites that read only where the carrier comes
// from (flow_setup_check, operator_produce). The normal swap passes its claim
// as both, and the same payload on both sides says nothing, which is what a
// nil said before it.
func refillPickup(fromClaim, toClaim *processes.NodeClaim) protocol.ComplexOrderStep {
	// A KEEP-STAGED CLAIM'S CARRIER COMES FROM ITS SPOT. The spot is one more
	// node the full or the empty comes from instead of the market, in every
	// swap mode, so this is the only place that has to know about it: every
	// builder that fetches a fresh carrier asks here.
	if spotNode(toClaim) != "" {
		return spotPickup(toClaim)
	}
	step := buildStep("pickup", toClaim.InboundSource)
	// A produce node refills with an EMPTY carrier; a consume node refills with a
	// payload-matched FULL retrieve. That is the only difference between the two,
	// and it is this flag.
	//
	// WHETHER OR NOT A SOURCE IS PICKED (round 11). A blank inbound source is
	// allowed where flowspec does not require one: the pickup names no node and
	// Core chooses the bin. This returned early on that blank, before the flag,
	// so a produce position's refill asked Core for a FULL bin of its part, where
	// it needs an empty to fill. No saved claim at either plant had the shape.
	step.Empty = toClaim.Role == protocol.ClaimRoleProduce
	// ── WHICH PAYLOAD, AND WHY BOTH ROLES HAVE TO SAY IT ──────────────────
	//
	// refillCarrierPayload already answers this: blank when the two styles want
	// the same thing (any carrier will do), the INCOMING style's code when they
	// differ. Produce asked it; consume returned before reaching it and inherited
	// the ORDER's payload instead.
	//
	// That inheritance is wrong on a changeover, and silently. This order opens by
	// lifting the old bin off the line, so it is stamped with the FROM style's
	// payload on purpose — an old-tote pickup filtered for the new payload finds
	// no bin, which is ALN_001. The refill pickup two steps later then inherited
	// that same FROM payload and went looking for the outgoing part to feed a cell
	// that had just changed over. One order, one payload field, two pickups that
	// want opposite answers.
	//
	// It never showed up because it cannot fire on produce: there the parked
	// position holds an EMPTY, so the order is not stamped with the from-payload
	// at all (the take-away's carriesLeaving is !onDeckEmpty, swap.trip). A
	// consume A/B pair holds MATERIAL on the parked side, so the stamp lands and
	// the refill inherits it. No fixture had ever configured one — every
	// sequential claim in demo.yaml and lane-stress.yaml is produce — so the
	// changeover simply waited forever for a part the market was never going to
	// be asked for, with the incoming material sitting unclaimed beside it.
	//
	// Naming it per-step is what stops the two pickups sharing one answer.
	if fromClaim != nil {
		step.PayloadCode = refillCarrierPayload(fromClaim, toClaim)
	}
	return step
}

// stageSteps is how a swap that stages its incoming carrier gets it: the fetch
// to at, where the new cart waits (rule 6, changeoverPlaces.newBinWaitsAt, the
// normal swap asking it with its claim on both sides), that opens the swap, and the lift
// that collects it from there later. relay is the builder's own collect for a
// bin this order parked there. fromClaim is the leaving claim, so a
// changeover's fetch can say which style its carrier is for; the normal swap
// passes its claim as both.
//
// A SET-DOWN ON THE NODE THE BIN WAS JUST FETCHED FROM IS NOT BUILT. When the
// fetch is at the wait node itself, the carrier already stands where the swap
// collects it: there is no prefix, and the fetch is the collect. Two setups
// make that shape: a keep-staged claim naming its spot as its staging (the
// ordinary swap, with its carrier coming from the spot), and a 2‑Robot Swap
// with No staging, whose supply waits under the new cart at its source.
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
// real source, not a relay, so it NAMES THE PART and Core judges the bin for
// it as what the spare carries (carriesEmpty). On a consume line the spare is
// a full, and Core takes stock of the part: a full of another part, one counted
// to nothing and an empty hold the leg. On a produce line it is an empty, so
// the pickup is Empty, and naming the part it asks for an empty the part may
// ride (the carrier rule: an empty of another type holds the leg, which is how
// a changeover's supply waits while the outgoing style's spare stands there),
// or a partial of the part when the part has a partial home. Core binds what
// the step says it lifts (ground rule 5), so a produce spot pickup naming the
// part without Empty would take no empty at all. Both roles use this one step
// (Core dispatch TestSpotPickup_HowTheStepFlagJudgesTheBin). refillPickup is
// its only caller.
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
//  1. fetch the new bin                   (refillPickup)
//  2. set it down where it waits (at)     (none when it is fetched there)
//  3. wait at the line
//  4. lift the old bin
//  5. park it (park)
//  6. collect the new bin from at
//  7. set it down on the line
//  8. lift the old bin from park
//  9. take it to the leaving claim's outbound destination
//
// When at is the node the new bin is fetched from (a keep-staged spot that is
// the inbound staging), nothing stages it: the fetch comes after the park and
// is the collect (stageSteps).
//
// THE COLLECT TAKES WHAT THIS ORDER PARKED (relayPickup), the two-robot
// supply's rule. A changeover's was a second order until 2026-10-16: a stage
// order parked the carrier and the swap order collected it with a pickup
// naming the incoming part, which Core sources like any pickup, so it took
// whatever bin of a carrier the part may ride stood on the node. With a stray
// empty on inbound staging, Core reserved it for the collect at the swap's
// dispatch, before the stage order could park there: the 08:31 shape (SPR
// ALN_011, 2026-10-15) in single-robot form, pinned by
// TestScenario_KeepStagedSingleRobot_TheCollectNeverTakesAStray. A relay names
// nothing and Core reads it as the carrier this plan set down. The fetch names
// the incoming part (stageSteps with the leaving claim), because a
// changeover's order carries the outgoing payload for its lift off the line.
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
// The supply's wait is wait-with-node, at the node where the new bin waits, so
// RDS reports WAITING and the order reliably reaches "staged" on the Edge.
// Before 2026-04-27 it was a bare wait (no node at all), which split the order
// at the dispatcher and depended on the seerrds adapter reporting WAITING on
// incremental (complete=false) orders: the order often stayed in_transit while
// physically parked, breaking swap_ready and needing two RELEASE taps.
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
// The refill (the bracketed pair) goes on Robot 1, or on Robot 2 after its last
// move, or on neither when Robot 3 brings it: then the back is a position the
// pair lifts and sets nothing down on, owed one follow-on (followOnPositions).
// The refill setting moves only the fetch, never the press pickup or the press
// set-down. A changeover keeps the leaving claim's setting: a press whose index
// robot refilled all shift used to invert the two robots' roles the moment a
// changeover started.
//
// Both robots fire on the operator's release, and BOTH legs open with a wait
// either way, so dispatch parks two robots under two nodes and no bin moves
// until the release. The collision needs one leg released while the other is
// not, and the release layer's lift rule holds that (release.PlanAct, G7, over
// Core's releasePoints): a held release goes by itself when the lift happens.
// Core's index anti-collision arm, which read both flipped legs as needing a
// partner and wedged even an unflipped pair once Core admitted both legs in
// one pass, was measured and deleted (SYNTH-round2).
//
// hop A3 (2026-07-23): a PRODUCE press indexes ON-DECK EMPTIES forward onto the
// press to be filled, so R2's pickup at the back is flagged Empty. That drops
// Core's payload filter, so the index fetches an on-deck EMPTY whichever part
// the order names; Core's emptyBinsOnly keeps only a blank payload code, so a
// stamped on-deck carrier holds the index leg (dispatch
// TestSpotPickup_HowTheStepFlagJudgesTheBin). What hung the Hopkinsville swap
// was the unflagged pickup filtering an on-deck empty by the order's part. A
// CONSUME press indexes FULL bins forward and flags nothing. The flag is set on
// the on-deck node only, and only ever set, so the fetch's own flag
// (refillPickup) composes with it (TestPressIndexFlipped_BothEmptyFlaggersCompose).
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

// ──────────────────────────────────────────────────────────────────────────
// The one door: the swap at one position, for a normal swap and a changeover
// ──────────────────────────────────────────────────────────────────────────
//
// swapAt picks the swap at a position for both callers, by the leaving claim's
// swap type, from the builders above, and returns its legs. A normal swap is a
// claim swapped with itself (BuildSwapDispatch); a changeover is the leaving
// claim against the entering one (buildChangeoverSwap, the planner's). What
// stays with each caller is what the floor does differently at the two
// moments: the release (swapAsk.wait), the receipt (confirmPolicy, or the
// cutover), when a one-robot trip's bring is made (swapAsk.bringNow), and the
// words of a refusal.

// swapLeg is one order of the swap at a position: whether it brings the new
// bin or takes the old one away, its steps, and what its order says beyond
// them.
type swapLeg struct {
	// brings: the leg sets the new bin on the line, a changeover's supply; else
	// it takes the old bin away, a changeover's evac. Declared by the type's arm,
	// never read off the steps: a 1-Robot Swap's one order and rule 8's direct
	// trip both lift the old bin and then set the new one down, and a changeover
	// gives them opposite slots (the release reads the evac slot as the
	// changeover cart, release_load.go).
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
// the entering claim, by the leaving claim's swap type.
//
//   - single_robot: with No staging (neither staging), the direct trip
//     (brief M answer 2). Otherwise one order that stages the new bin where it waits
//     (ask.waitsAt; or fetches it after the lift when it waits at the node it
//     is fetched from), parks the old bin on the leaving claim's outbound
//     staging (oldBinParksAt), sets the new one down and takes the old one on.
//     It takes the old bin away first. With no place for the new bin, the
//     direct trip.
//   - two_robot: Robot 1 brings the new bin to where it waits and holds; Robot
//     2 holds at the line and lifts the old bin to its destination; both go on
//     the release. With no place, the direct trip. A tool change at the node is
//     the decorator's (applyToolingChangeover), which replaces this pair with
//     the tool change's one leg.
//   - two_robot_press_index: the press's pair on the leaving claim's geometry,
//     Robot 1 clearing the front and refilling the back, Robot 2 indexing
//     (pressIndex); Robot 2 lifts an old bin on its way.
//   - sequential: the position's own trip, opening with a wait at it
//     (buildSequentialPerPositionSwap).
//   - press_position: one position of an index press planned by itself, the
//     same trip (buildPressIndexPerPositionSwap).
//
// Any other type has no swap of its own and is refused, naming it
// (cannotPlanError with Field SwapMode): it is never planned as another
// type's. A missing field is refused naming the field and the side
// (lacking), for the caller to word.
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
			// No staging (owner, 2026-11-28, brief M answer 2): nowhere to park
			// the old bin, so one robot takes it out first, then brings the new
			// one (rule 8's direct trip).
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
		// Robot 1 lifts the spent tote off the front; Robot 2 indexes the back
		// onto the front and lifts an OLD (leaving style's) tote there, so its
		// order names the leaving style's part: a consume index takes stock of it
		// there, and without it would ask for the new part and find no bin
		// (ALN_001). A produce index is Empty and takes the empty whatever part
		// the order names. The fetch names the entering style's carrier
		// (refillPickup with the leaving claim).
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
// evac orders, as the changeover applier creates them. processNode is the line
// node both legs belong to; leavingPart is the leaving style's part.
//
// A leg that brings the new bin is the supply: its delivery node is where its
// steps end, and it names the leaving part only when it lifts an old bin on
// its way (carriesLeaving; the Index Swap's Robot 2). A leg that takes the old
// bin away is the evac: it names the leaving part, or Core would backfill the
// order's part to the entering style and the pickup would filter for a bin that
// is not there (ALN_001), and its delivery node is left for Core to derive from
// its steps. A trip is one order, its take-away and its bring chained: the
// supply, delivered at its own position, naming the leaving part when its
// take-away lifts an old bin, its curtain on its opening wait.
//
// WHAT THE STAMP STILL DOES, AND WHAT IT NO LONGER DOES. When ALN_001
// (2026-06-01) happened, Core filtered the line pickup by the order's payload,
// so a blank-then-backfilled tag failed to claim the old bin at the line. It no
// longer does: a removal pickup at the order's own line node binds whatever bin
// is resident, payload-agnostic (shingo-core dispatch/allocator.go, the ALN_006
// fix), and Core places the carrier by the BIN's payload (carrierPayloadFor).
// The stamp still matters where a pickup is filtered (the Index Swap's Robot 2
// indexing an old tote), and it is the order's part for the containment divert
// and the audit (evac_payload_mismatch fires when the resident differs). Where
// the old carrier GOES is not this tag's job: the leaving claim's
// OutboundDestination is its aim, and Core sends a carrier of another part to
// its own claim's outbound at the lift. Mirrors the SituationDrop path, which
// names the leaving claim's part the same way.
//
// EVERY LEG AUTO-CONFIRMS, AND THAT IS NOT confirmPolicy's QUESTION. The supply
// ends with a set-down on the line, so confirmPolicy would call it the leg that
// needs a receipt; the changeover does not use confirmPolicy at all. Its
// receipt is the CUTOVER, plus openPostCutoverVerify after it, which watches the
// press's live CATID against the incoming style and puts a mismatch in front of
// the operator: a supervised event with a person present, where a per-leg
// CONFIRM tap would be a second signature on the same act. The shared Ready
// wait is a RELEASE, holding the robots until the operator starts them; it
// signs for nothing.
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

// buildPressIndexPerPositionSwap is the per-position dispatch for a
// synthesized press-index different-bin-type fan-out claim. Single
// complex order, 5 steps, released at the position like every lift off a
// line position:
//
//	wait(my position)         ready: the release (the ingest ships; Core chooses the drop)
//	pickup(my position)       evac old bin
//	dropoff(OutboundDestination)
//	pickup(InboundSource)     fetch new bin
//	dropoff(my position)      deliver new bin
//
// The fan-out post-processor synthesized one such per-position claim
// per occupied/needed position; each gets its own NodeAction with this
// dispatch, so up to 3 robots fire in parallel for one press's
// changeover. Half-cases (from-only or to-only positions) reach the
// planner as SituationDrop / SituationAdd respectively and route
// through the simpler planners (planDropAction's staged release for
// evac-only; planAddAction's retrieve for refill-only).
//
// Returns the position's trip, its take-away and its bring, which the
// changeover chains in one order (assignSwap). A missing destination or
// source is refused naming the field and the style (needsDirectTripFields):
// nothing validates the synthesized claims before this (the per-mode registry
// this once leaned on was deleted in brief K, K2).
func buildPressIndexPerPositionSwap(fromClaim, toClaim *processes.NodeClaim, ask swapAsk) (positionSwap, error) {
	if err := needsDirectTripFields(fromClaim, toClaim); err != nil {
		return positionSwap{}, err
	}
	// Every lift off a line position goes through its release (out's wait): the
	// one place the count is final, the produce ingest ships and Core chooses the
	// drop. The opening pickup lifts the OLD bin off the position, so the order
	// names the leaving part (carriesLeaving); in's fetch names the carrier the
	// INCOMING style needs, and its own payload filter is dropped on an Empty
	// refill. refillPickup keeps the two from being the same question (see its
	// doc for why naming the style is load-bearing: N1-c, sim 2026-08-24). The
	// opening wait carries the curtain's standing intent.
	return swap{from: fromClaim, to: toClaim, wait: ask.wait}.trip(false, true), nil
}

// buildToolingEvacSteps is a tool change's one leg at a marked position: take
// the carrier that blocks the tool off the line at START, put the replacement
// where it waits, and deliver it when the operator says the tool is done.
//
//	pickup(position)      lift the carrier that blocks the tool
//	dropoff(outbound)     get it off the line: the outgoing claim's outbound
//	pickup(inboundSource) fetch the incoming style's carrier
//	wait(staging)         the Tooling done gate, AT inbound staging
//	dropoff(position)     deliver on release
//
// The wait is at a node, so the robot drives there holding the carrier and
// parks out of the cell: a tool change can take a shift, and robots idling on
// the line apron for that long block the very access the millwrights need, and
// release is then a short move in rather than a full fetch. Every line mode
// takes this one shape (toolingPositionAction). With no staging picked, the
// new bin waits at its source instead (toolChangeHoldAt), the branch below.
//
// It takes the CLAIMS rather than a bare inbound-source name so its refill leg
// goes through refillPickup like every other one: a name carries the node but
// not the produce/empty question.
func buildToolingEvacSteps(position, outbound string, fromClaim, toClaim *processes.NodeClaim, staging string) []protocol.ComplexOrderStep {
	refill := refillPickup(fromClaim, toClaim)
	if staging == "" && refill.Node != "" {
		// Held at its source (toolChangeHoldAt): the robot waits under the
		// incoming bin where it sits and lifts it on the release, the
		// No-staging shape (a wait, then the pickup at the same node).
		return []protocol.ComplexOrderStep{
			{Action: "pickup", Node: position},
			buildStep("dropoff", outbound),
			stationWait(refill.Node, release.PurposeToolingDone),
			refill,
			{Action: "dropoff", Node: position},
		}
	}
	return []protocol.ComplexOrderStep{
		{Action: "pickup", Node: position},
		buildStep("dropoff", outbound),
		refill,
		stationWait(staging, release.PurposeToolingDone),
		{Action: "dropoff", Node: position},
	}
}

// ── SEQUENTIAL CHANGEOVER IS PER-NODE (owner ruling, 2026-08-28) ──────────
//
// "It's not one order for two nodes — sequential just pulls from two nodes."
//
// buildSequentialChangeoverSwap and buildSequentialChangeoverEvacuate used to
// live here, each returning ONE order (or one pair of orders) spanning BOTH
// positions of an A/B press, with the cutover wait in the middle of the step
// list. That was the overbuilt part, and it broke in the way overbuilding
// usually does — by disagreeing with the thing that calls it.
//
// DiffStyleClaims emits one Swap diff PER CLAIMED POSITION, and on an A/B press
// both positions are claimed in both styles. Two diffs, each handed a builder
// that covered the whole press, produced TWO identical whole-press orders that
// then raced for the same two bins: "reserve miss: bins present but none
// available (claimed/reserved/locked elsewhere)". The press was planned twice.
//
// Everything else about sequential was already per-node —
// BuildSequentialRemovalSteps and BuildSequentialBackfillSteps are per-node
// orders on CoreNodeName. Changeover was the only place the press was treated
// as one machine, so per-node is a return to the family's own shape rather than
// a new idea. What the collapsed order encoded and the pair does not is the
// cross-node dependency (cut over only after the parked side is refilled).
//
// That dependency moved to a per-node cutover gate, and then out of the code
// entirely: SequentialChangeoverCutover is deleted (owner ruling 2026-08-28,
// recorded at the head of operator_changeover_cutover.go). It bundled "flip the
// pull, then release the wait" into one changeover-only button that needed a
// precondition of its own to stop cutting over onto an unstocked position. Both
// halves already exist as ordinary, mode-agnostic operator controls — the A/B
// flip and the per-node release — each carrying its own physical guard, so the
// ordering now lives with the operator and in those two guards.
//
// Three consequences, and they are why the ruling is cheaper than the fix it
// replaces: the double-plan dissolves rather than needing a dedupe pass; each
// position keeps its own changeover task linked to its own order, so board
// visibility comes free; and the empty/full asymmetry below becomes a per-node
// decision, which is what it physically is.

// buildSequentialPerPositionSwap builds ONE position's changeover swap for a
// sequential A/B press: an opening wait at this position, then the four-step
// direct trip.
//
//	wait(my position)                   — the operator's release
//	pickup(my position)                 — lift what is standing here
//	dropoff(OutboundDestination)
//	refillPickup(fromClaim, toClaim)    — fetch the incoming style's carrier
//	dropoff(my position)                — deliver it
//
// Direct trips, no InboundStaging hop — sequential's steady-state backfill
// fetches InboundSource and drops straight at CoreNodeName, so changeover
// follows it. The shape is buildPressIndexPerPositionSwap's, which is the same
// physical choreography for the same reason.
//
// ── BOTH POSITIONS WAIT, AND THE OPERATOR SEQUENCES THEM ──────────────────
//
// This used to be two shapes: the parked side ran IMMEDIATELY while the active
// side opened with a wait, which put the ordering in the choreography. It is the
// operator's now (owner ruling 2026-08-28, and the code below says so at the
// site) — one release per node, sequenced however he likes — and the ordering
// safety lives in the two guards instead: a robot may not strip a position the
// line is still pulling from, and the line may not be flipped onto a position
// that is not ready.
//
// So each position opens with stationWait at its OWN node. The robot drives to
// the position it will clear and parks there visibly, holding until that node's
// own release. Wait-with-node rather than a bare wait so RDS reports WAITING and
// the order reliably reaches `staged` on Edge — the same fragility fix the
// two_robot pattern applies to its own mid-sequence wait.
//
// ── AND THEY ARE NOT HOLDING THE SAME THING (the flag split) ──────────────
//
// The ACTIVE position holds the partial FULL of the outgoing style. Its order
// carries the from-payload, or lookupPayloadMeta backfills it to the INCOMING
// style and the opening pickup filters for a part the press does not have —
// the ALN_001 shape (30630c70 / 1a6b6d23).
//
// The PARKED position of a PRODUCE press holds an on-deck EMPTY carrier by
// steady-state design. A payload-matched full retrieve there matches nothing
// and waits forever on finder-node-empty, which is the second blocker the sim
// surfaced ("Waiting for material: PANEL-B in PLN_004"). So its pickup is
// flagged Empty — dropping Core's payload filter but not its bin-type
// compatibility (N1-c) — and the order carries no from-payload, because there
// is no outgoing bin here to match. Direct port of swap.pressIndex's on-deck flag,
// produce-scoped for that rule's own reason: a CONSUME sequential press parks a
// FULL standby bin and keeps the full-retrieve invariant.
//
// ask.parked is the parked side as resolveSequentialActivePull sees it at a
// changeover — a property of the PAIR, so both positions' diffs agree on which
// is which. It is blank for a position with no partner, and for a normal swap,
// whose position is the one being swapped.
//
// ── A POSITION WITH NO PARTNER IS A ONE-NODE LINE (final brief 2b) ────────
//
// There is no pair, so nothing is parked: the position is the line's only
// one, the active side, and its leg is the active side's, the same five steps
// at its own node: the operator's release, the old bin lifted (a full or the
// outgoing style's partial, never an on-deck empty) and taken to the outbound
// destination, the incoming style's carrier fetched and set down. The owner's
// words: drop then bring when the part changes. Pinned by
// TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode.
//
// When the bring is made now (ask.bringNow, a changeover), a missing
// destination or source is refused naming the field and the style
// (needsDirectTripFields), and a paired claim the planner gave no parked side is
// the planner's mistake and says so. The planner turns either into
// NodeAction.Err; the claim-validation arm refuses the field cases at save. A
// normal swap's take-away needs only the destination, which its caller checks
// (requireOutboundDestination); its bring is built at the take-away's release.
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

	// BOTH POSITIONS OPEN WITH A WAIT AT THEIR OWN NODE (owner ruling
	// 2026-08-28). The parked side used to run immediately, which made the two
	// sides different shapes and put the ordering in the choreography. It is the
	// operator's now: one release per node, sequenced however he likes, and the
	// ordering safety lives in the release and flip guards instead — a robot may
	// not strip a position the line is still pulling from, and the line may not
	// be flipped onto a position that is not ready.
	//
	// The robot therefore ARRIVES EMPTY-HANDED and waits. Fetching the new bin
	// after the old one clears is what makes a per-node release safe to hold
	// indefinitely: nothing is standing in the aisle holding material for a
	// position whose operator has not pressed anything yet.
	//
	// The trip is the position's normal out and in: a normal swap makes in at
	// the release of its out (Order B), a changeover chains them in one order
	// (assignSwap). Only when this order actually lifts an old bin does it name
	// the leaving part: the parked produce position lifts an empty carrier
	// instead, whose payload filter is dropped, and naming the outgoing style
	// there would say something untrue about a step that is not asking the
	// question.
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
