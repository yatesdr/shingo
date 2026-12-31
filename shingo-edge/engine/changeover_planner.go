package engine

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// BuildChangeoverPlan walks the per-node diffs and returns the order plan,
// BuildChangeoverPlanReporting without its skipped nodes. Pure: it reads the
// claims, the nodes and the active-pull snapshot, and writes nothing.
// fallbackAutoConfirm is the engine's auto-confirm flag, which an add's
// retrieve honours. activePullByCoreNode says which side of a Sequential A/B
// pair pulls now (resolveSequentialActivePull); an empty map takes its
// tie-break. The diffs arrive after PlanPressPositions. places is rule 6's
// reading of both styles (changeoverPlaces); tooling is the
// tool change's facts, read at each position (toolingChangeover.at).
func BuildChangeoverPlan(diffs []ChangeoverNodeDiff, nodes []processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool, tooling toolingChangeover, places changeoverPlaces) changeover.Plan {
	plan, _ := BuildChangeoverPlanReporting(diffs, nodes, fallbackAutoConfirm, activePullByCoreNode, tooling, places)
	return plan
}

// BuildChangeoverPlanReporting is BuildChangeoverPlan plus, in diff order,
// every changed node the plan dropped because it has no process_nodes row:
// such a node gets no action and no order. The flow composer's preview lists
// them as unresolved beside the participants assertParticipantsResolve names,
// so the operator sees the work that will not happen before pressing START.
// The plan is the one BuildChangeoverPlan returns; its other callers read the
// plan alone.
func BuildChangeoverPlanReporting(diffs []ChangeoverNodeDiff, nodes []processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool, tooling toolingChangeover, places changeoverPlaces) (changeover.Plan, []string) {
	var actions []changeover.NodeAction
	var skipped []string
	carried := map[string]bool{} // hold nodes whose leaving spare a leg already carries out
	for _, diff := range diffs {
		if diff.Situation == SituationUnchanged || diff.AlreadyDone {
			continue
		}
		node := findNodeByCoreName(nodes, diff.CoreNodeName)
		if node == nil {
			skipped = append(skipped, diff.CoreNodeName)
			continue
		}
		action := planNodeActionIn(places, tooling.at(diff.CoreNodeName), diff, node, fallbackAutoConfirm, activePullByCoreNode)
		tooling.carryOutFirst(&action, carried)
		actions = append(actions, action)
	}
	plan := changeover.Plan{Actions: actions}
	// Rule 12 over the whole plan, the tool change's legs included: a line
	// position handled twice, left bare or set down on over its bin puts the
	// actions that handle it in error.
	refuseUnsoundPlan(&plan, places, nodes)
	return plan, skipped
}

// resolveSequentialActivePull returns the inactive (parked) and active node of
// a Sequential A/B-paired claim from the active-pull snapshot. An unpaired
// claim, a one-node line, returns empty strings: no side is parked, and its
// builder plans its node as the active side (buildSequentialPerPositionSwap).
//
// When both sides or neither pull (startup, both PLC bits low) the lower name
// of the pair is parked. Both positions call this, each from its own claim
// with core and paired swapped, so the tie-break must be a function of the
// pair, not of the caller, or each position plans itself as the parked side.
// PIN: TestPlanNodeAction_Sequential_ParkedProducePicksUpAnEmpty, TestResolveSequentialActivePull
func resolveSequentialActivePull(claim *processes.NodeClaim, activePull map[string]bool) (inactive, active string) {
	if claim == nil || claim.PairedCoreNode == "" {
		return "", ""
	}
	core := claim.CoreNodeName
	paired := claim.PairedCoreNode
	if activePull[paired] && !activePull[core] {
		return core, paired // CoreNodeName is inactive, PairedCoreNode is active
	}
	if activePull[core] && !activePull[paired] {
		return paired, core // PairedCoreNode is inactive, CoreNodeName is active
	}
	// Tie-break: both active or neither active (startup, or both PLC bits low).
	// Canonical by name so the press's two diffs cannot disagree.
	if paired < core {
		return paired, core
	}
	return core, paired
}

// planNodeActionIn plans one node's diff, with rule 6's places of both styles
// and the tool change at the node (at), which it reads before it asks the swap
// type: a position its tool change clears and refills gets the tool change's
// trip (planClearingAction), and its swap type's trip is never built. Every
// other action is planned by its situation, then held for Tooling done where
// the tool change holds the node (toolingAt.holdIncoming).
func planNodeActionIn(places changeoverPlaces, at toolingAt, diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
	action := changeover.NodeAction{
		NodeID:       node.ID,
		NodeName:     node.Name,
		CoreNodeName: diff.CoreNodeName,
		Situation:    string(diff.Situation),
	}

	swaps := diff.Situation == SituationSwap || diff.Situation == SituationEvacuate
	switch {
	case swaps && at.clears:
		action = planClearingAction(action, at, diff, node, activePullByCoreNode)
	case swaps:
		action = planSwapAction(places, action, diff, node, activePullByCoreNode)
	case diff.Situation == SituationAdd:
		action = planAddAction(action, diff, fallbackAutoConfirm)
	case diff.Situation == SituationDrop:
		action = planDropAction(action, at, diff, node)
	default:
		return action
	}
	markChangeoverRefillEmpty(&action, diff.FromClaim, diff.ToClaim)
	action.FollowOnPositions = followOnPositions(diff.ToClaim.Positions(), actionLegs(action)...)
	action.FollowOns = len(action.FollowOnPositions)
	if action.Err == nil && diff.ToClaim != nil && !diff.ToClaim.IsLoaderNode() && diff.ToClaim.InboundSource == "" &&
		fetchesFromSource(action) {
		action.Err = &cannotPlanError{Node: node.Name, Trip: "the new bin", Side: flowspec.SideTo,
			Field: flowspec.InboundSource, Waits: true}
		return action
	}
	if !(swaps && at.clears) {
		// After the refill rule: a retrieve the hold makes complex keeps its
		// own empty flag (holdInbound), with no carrier named.
		at.holdIncoming(&action)
	}
	return action
}

// fetchesFromSource reports whether an action of a claim that names no inbound
// source makes an order that would fetch from it: a retrieve or a pickup that
// names no node, or a follow-on, which has no other place to fetch from. A
// carried-over bin's round trip makes none.
func fetchesFromSource(action changeover.NodeAction) bool {
	if action.FollowOns > 0 {
		return true
	}
	for _, spec := range []*changeover.OrderSpec{action.SupplyOrder, action.EvacOrder} {
		if spec == nil {
			continue
		}
		if spec.Retrieve != nil && spec.Retrieve.SourceNode == "" {
			return true
		}
		for _, s := range specSteps(spec) {
			if s.Action == protocol.ActionPickup && s.Node == "" {
				return true
			}
		}
	}
	return false
}

// markChangeoverRefillEmpty is the second half of the produce-refill rule:
// every changeover leg planNodeActionIn makes that picks up at a produce
// to-claim's inbound source fetches an empty carrier, whichever builder made
// it. refillPickup is the first half, where the step is built; this pass
// catches a step built some other way (a struct literal, a hand-built list).
// It writes what refillPickup writes (Empty, and refillCarrierPayload's
// carrier), so the halves agree. An add's retrieve carries the rule in
// RetrieveOrderSpec.RetrieveEmpty (planAddAction).
// PIN: TestEveryChangeoverRefillFetchesAnEmpty, TestRefill_AProduceChangeoverAsksForAnEmptyWithOrWithoutASource
func markChangeoverRefillEmpty(action *changeover.NodeAction, fromClaim, toClaim *processes.NodeClaim) {
	if toClaim == nil || toClaim.Role != protocol.ClaimRoleProduce {
		return
	}
	carrierFor := ""
	if fromClaim != nil {
		carrierFor = refillCarrierPayload(fromClaim, toClaim)
	}
	for _, spec := range []*changeover.OrderSpec{action.SupplyOrder, action.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		markInboundEmpty(spec.Complex.Steps, toClaim.InboundSource, carrierFor)
	}
}

func complexSpecWithPayload(deliveryNode, processNode string, steps []protocol.ComplexOrderStep, autoConfirm bool, payloadCode string) *changeover.OrderSpec {
	return &changeover.OrderSpec{
		Complex: &changeover.ComplexOrderSpec{
			DeliveryNode: deliveryNode,
			ProcessNode:  processNode,
			Steps:        steps,
			AutoConfirm:  autoConfirm,
			PayloadCode:  payloadCode,
		},
	}
}

// cannotPlanError is a position the changeover planner cannot plan (rule 13):
// the field the trip needs and the style whose claim lacks it. A builder
// returns it with the side and the field (lacking); the planner adds the
// position and the trip. START refuses the whole changeover on any of them but
// one that Waits, naming the style; the save preview reports each as a finding
// on the field.
type cannotPlanError struct {
	Node  string         // the position's display name
	Trip  string         // what needs the field: "<leaving swap mode> changeover", "the drop" or "the new bin"
	Side  flowspec.Side  // flowspec.SideFrom: the leaving style; flowspec.SideTo: the entering style
	Field flowspec.Field // the field it lacks
	// Mode is the swap type with no changeover trip of its own, when Field is
	// flowspec.SwapMode.
	Mode protocol.SwapMode
	// Waits: START goes on. The position's orders are not made, and its node
	// task says why beside Retry (applyPlannedAction): a row stored before the
	// save asked for an inbound source, on a trip that does not wait at it.
	// PIN: TestABlankSource_TheChangeoverGoesOnWithoutTheOrder
	Waits bool
}

// lacking is a builder's refusal: the claim on side has no field.
func lacking(side flowspec.Side, field flowspec.Field) error {
	return &cannotPlanError{Side: side, Field: field}
}

func (c *cannotPlanError) Error() string {
	if c.Field == flowspec.SwapMode {
		return fmt.Sprintf("node %s: the %s's swap type %q has no changeover trip of its own", c.Node, styleWord(c.Side), c.Mode)
	}
	return fmt.Sprintf("node %s: %s requires the %s's %s", c.Node, c.Trip, styleWord(c.Side), flowspec.Label(c.Field))
}

// styleWord names a side of a changeover in the planner's words.
func styleWord(side flowspec.Side) string {
	if side == flowspec.SideTo {
		return "entering style"
	}
	return "leaving style"
}

// noPlaceWarning is rule 8's sentence, on the action and in the save preview.
const noPlaceWarning = "No place to hold the new bin: one robot takes the old bin out first, so the line stands bare longer"

// planSwapAction plans a swap at a position both styles use: by the leaving
// style's swap type (rule 7 as built) with rule 6's spots, or rule 8's direct
// trip where rule 6 finds no place for the new bin (buildChangeoverSwap). A
// swap the builders cannot make is an error naming the position, the field
// and the style (cannotPlanError), for START to refuse on.
func planSwapAction(places changeoverPlaces, action changeover.NodeAction, diff ChangeoverNodeDiff, node *processes.Node, activePullByCoreNode map[string]bool) changeover.NodeAction {
	if diff.FromClaim == nil || diff.ToClaim == nil {
		action.Err = fmt.Errorf("swap requires both from and to claims")
		return action
	}
	// For sequential, resolve the parked side from the active-pull snapshot.
	// Other modes ignore it.
	var inactive string
	if diff.FromClaim.SwapMode == protocol.SwapModeSequential {
		inactive, _ = resolveSequentialActivePull(diff.FromClaim, activePullByCoreNode)
	}
	planned, err := buildChangeoverSwap(diff.FromClaim, diff.ToClaim, inactive, places)
	if err != nil {
		if c, ok := errors.AsType[*cannotPlanError](err); ok {
			named := *c
			named.Node, named.Trip = node.Name, string(diff.FromClaim.SwapMode)+" changeover"
			action.Err = &named
		} else {
			action.Err = fmt.Errorf("node %s: %w", node.Name, err)
		}
		return action
	}
	assignSwap(&action, diff.CoreNodeName, diff.FromClaim.PayloadCode, planned)
	action.NextState = domain.NodeTaskStagingRequested
	switch {
	case planned.noPlace:
		action.LogTag = "swap_direct"
		action.Warning = noPlaceWarning
	case diff.FromClaim.SwapMode == protocol.SwapModeSequential:
		action.LogTag = "swap_sequential"
	default:
		action.LogTag = "swap"
	}
	return action
}

// planClearingAction plans a position its tool change clears and refills
// (toolingAt.clears) by the tool change's trip, built once. A part the cell
// carries over makes its round trip (setCarryoverRoundTrip); any other position
// gets toolChangeTrip, fetching for the incoming claim standing there, whose
// kept spot it names (toolingAt.incoming), and lifting at START: with no Ready press in front of
// the lift, a live light curtain holds it (CurtainWaits, S7) and the departing
// count is locked when the leg is made (ClearsAtStart, lockClearingCount). A
// produce Sequential pair's parked side is planned as an empty's (onDeckEmpty).
// A trip that lacks its own fields is refused for them (toolChangeTrip.needs).
// PIN: TestChangeoverRules_ToolChange_AMarkedPositionNeedsOnlyItsTripsFields, TestChangeoverRules_ToolChange_ItsTripIsRefusedForItsOwnFields, TestPlanNodeAction_Sequential_AMarkedParkedProduceLiftsAnEmpty
func planClearingAction(action changeover.NodeAction, at toolingAt, diff ChangeoverNodeDiff, node *processes.Node, activePullByCoreNode map[string]bool) changeover.NodeAction {
	from, to := diff.FromClaim, diff.ToClaim
	if from == nil || to == nil {
		action.Err = fmt.Errorf("a tool change's trip requires both from and to claims")
		return action
	}
	action.Situation = string(SituationEvacuate)
	action.NextState = domain.NodeTaskStagingRequested
	if at.incoming != nil {
		to = at.incoming
	}
	if at.roundTrip != "" {
		setCarryoverRoundTrip(&action, at.roundTrip, from, to)
		return action
	}
	trip := toolChangeTrip{position: diff.CoreNodeName, from: from, to: to, holdAt: at.holdAt}
	if from.ABPartner() != "" && from.Role == protocol.ClaimRoleProduce {
		parked, _ := resolveSequentialActivePull(from, activePullByCoreNode)
		trip.onDeckEmpty = parked == from.CoreNodeName
	}
	if err := trip.needs(); err != nil {
		if c, ok := errors.AsType[*cannotPlanError](err); ok {
			c.Node, c.Trip = node.Name, "the tool change"
		}
		action.Err = err
		return action
	}
	// The order opens by lifting the old bin, so it names the leaving payload, or
	// the pickup filters for the new one and finds no bin (the ALN_001 shape).
	// An on-deck empty's lift is flagged Empty and names none, as swap.trip's.
	leaving := from.PayloadCode
	if trip.onDeckEmpty {
		leaving = ""
	}
	action.SupplyOrder = complexSpecWithPayload(diff.CoreNodeName, diff.CoreNodeName, buildToolingEvacSteps(trip), true, leaving)
	action.SupplyOrder.Complex.CurtainWaits = true
	action.LogTag = "evacuate_staged_position"
	action.ClearsAtStart = true
	return action
}

// planAddAction plans a bare add: nothing to take away, so this is one retrieve to the node.
func planAddAction(action changeover.NodeAction, diff ChangeoverNodeDiff, fallbackAutoConfirm bool) changeover.NodeAction {
	if diff.ToClaim == nil {
		action.Err = fmt.Errorf("add requires to claim")
		return action
	}
	// SituationAdd: the node is empty (new in this style). No swap
	// choreography needed — just deliver a bin directly to the node.
	// Ignore InboundStaging / swap mode entirely; those are for swap
	// coordination where a resident bin must be evacuated first.
	action.SupplyOrder = &changeover.OrderSpec{
		Retrieve: &changeover.RetrieveOrderSpec{
			RetrieveEmpty: diff.ToClaim.Role == protocol.ClaimRoleProduce,
			DeliveryNode:  diff.ToClaim.CoreNodeName,
			SourceNode:    diff.ToClaim.InboundSource,
			StagingNode:   "",
			PayloadCode:   diff.ToClaim.PayloadCode,
			AutoConfirm:   fallbackAutoConfirm,
		},
	}
	action.NextState = domain.NodeTaskStagingRequested
	action.LogTag = "add"
	return action
}

// planDropAction plans a drop: the node leaves the style and its bin goes, with no replacement.
func planDropAction(action changeover.NodeAction, at toolingAt, diff ChangeoverNodeDiff, node *processes.Node) changeover.NodeAction {
	if diff.FromClaim == nil {
		action.Err = fmt.Errorf("drop requires from claim")
		return action
	}
	if diff.FromClaim.OutboundDestination == "" {
		// The drop's release steps deliver to OutboundDestination
		// (BuildStagedReleaseSteps), so that is the field it needs; START
		// refuses the whole changeover on its absence (rule 13).
		// PIN: TestPlanNodeAction_DropWithoutOutbound_FailsLoudly
		action.Err = &cannotPlanError{Node: node.Name, Trip: "the drop", Side: flowspec.SideFrom, Field: flowspec.OutboundDestination}
		return action
	}
	action.LogTag = "drop"
	if at.marked {
		// Marked for a tool change, the drop is the trip's take-out alone,
		// lifted at START as the trip's is (CurtainWaits, ClearsAtStart on
		// the evac leg); the task stays at empty_requested until the bin
		// leaves the line (advanceEvacDropOnPickup).
		// PIN: TestPlanNodeAction_Drop_AtAMarkedNode
		steps := toolChangeTrip{position: diff.CoreNodeName, from: diff.FromClaim}.takeOut()
		action.EvacOrder = complexSpecWithPayload("", diff.CoreNodeName, steps, false, diff.FromClaim.PayloadCode)
		action.EvacOrder.Complex.CurtainWaits = true
		action.ClearsAtStart = true
		action.NextState = domain.NodeTaskEmptyRequested
		return action
	}
	// The release click is gated by the steps' Ready wait
	// (BuildStagedReleaseSteps), where the operator confirms the partial count
	// via the standard release-prompt dialog before the robot picks up.
	// AutoConfirm=false asks for no auto-confirm of the delivery; it is not the gate.
	action.EvacOrder = complexSpecWithPayload("", diff.CoreNodeName, BuildStagedReleaseSteps(diff.FromClaim), false, diff.FromClaim.PayloadCode)
	// Unmarked, cutover does not wait for the drop: the task is terminal from
	// plan time and the order still runs.
	// PIN: TestPlanNodeAction_Drop
	action.NextState = domain.NodeTaskLineCleared
	return action
}
