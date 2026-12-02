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
// tie-break. The diffs arrive after PlanPressPositions, so a press position
// planned alone is its own diff. places is rule 6's reading of both styles
// (changeoverPlaces), from the styles' claims, since a diff's claims may have
// lost their spot to the leg (legDiffs).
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
	for _, diff := range diffs {
		if diff.Situation == SituationUnchanged {
			continue
		}
		node := findNodeByCoreName(nodes, diff.CoreNodeName)
		if node == nil {
			skipped = append(skipped, diff.CoreNodeName)
			continue
		}
		action := planNodeActionIn(places, diff, node, fallbackAutoConfirm, activePullByCoreNode)
		actions = append(actions, action)
	}
	// TOOLING RUNS LAST, over the finished plan. It is a decorator, not a
	// planner: it edits legs the passes above produced rather than competing
	// with them for the press. See changeover_tooling.go for why that placement
	// is the fix and not merely a tidier arrangement.
	plan := applyToolingChangeover(changeover.Plan{Actions: actions}, nodes, tooling, fallbackAutoConfirm)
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

// planNodeAction is planNodeActionIn with no places of the rest of either
// style (changeoverPlaces' zero value): one diff planned alone.
func planNodeAction(diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
	return planNodeActionIn(changeoverPlaces{}, diff, node, fallbackAutoConfirm, activePullByCoreNode)
}

// planNodeActionIn plans one node's diff, with rule 6's places of both styles.
func planNodeActionIn(places changeoverPlaces, diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
	action := changeover.NodeAction{
		NodeID:       node.ID,
		NodeName:     node.Name,
		CoreNodeName: diff.CoreNodeName,
		Situation:    string(diff.Situation),
	}

	switch diff.Situation {
	case SituationSwap, SituationEvacuate:
		// A tool change's node is planned as its mode's ordinary swap; the
		// decorator (applyToolingChangeover) gives each marked position the
		// clearing leg in its place. No builder writes a Tooling done wait.
		action = planSwapAction(places, action, diff, node, activePullByCoreNode)
	case SituationAdd:
		action = planAddAction(action, diff, node, fallbackAutoConfirm, activePullByCoreNode)
	case SituationDrop:
		action = planDropAction(action, diff, node, fallbackAutoConfirm, activePullByCoreNode)
	default:
		return action
	}
	markChangeoverRefillEmpty(&action, diff.FromClaim, diff.ToClaim)
	action.FollowOnPositions = followOnPositions(diff.ToClaim.Positions(), actionLegs(action)...)
	action.FollowOns = len(action.FollowOnPositions)
	return action
}

// markChangeoverRefillEmpty is the second half of the produce-refill rule:
// every changeover leg planNodeActionIn makes that picks up at a produce
// to-claim's inbound source fetches an empty carrier, whichever builder made
// it. refillPickup is the first half, where the step is built; this pass
// catches a step built some other way (a struct literal, a hand-built list).
// It writes what refillPickup writes (Empty, and refillCarrierPayload's
// carrier), so the halves agree. A tool change's legs are built after this
// pass (applyToolingChangeover) and rely on refillPickup alone. An add's
// retrieve carries the rule in RetrieveOrderSpec.RetrieveEmpty (planAddAction).
// PIN: TestEveryChangeoverRefillFetchesAnEmpty
func markChangeoverRefillEmpty(action *changeover.NodeAction, fromClaim, toClaim *processes.NodeClaim) {
	if toClaim == nil || toClaim.Role != protocol.ClaimRoleProduce || toClaim.InboundSource == "" {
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
// position and the trip. START refuses the whole changeover on any of them,
// naming the style; the save preview reports each as a finding on the field.
type cannotPlanError struct {
	Node  string         // the position's display name
	Trip  string         // what needs the field: "<leaving swap mode> changeover", or "the drop"
	Side  flowspec.Side  // flowspec.SideFrom: the leaving style; flowspec.SideTo: the entering style
	Field flowspec.Field // the field it lacks
	// Mode is the swap type with no changeover trip of its own, when Field is
	// flowspec.SwapMode.
	Mode protocol.SwapMode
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
	// A keep-staged to-claim needs nothing of its own here: its builders fetch
	// the incoming carrier from its spot (refillPickup), whatever the mode.
	planned, err := buildChangeoverSwap(diff.FromClaim, diff.ToClaim, inactive, places)
	if err != nil {
		var c *cannotPlanError
		if errors.As(err, &c) {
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

// planAddAction plans a bare add: nothing to take away, so this is a staging or retrieve order.
func planAddAction(action changeover.NodeAction, diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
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
func planDropAction(action changeover.NodeAction, diff ChangeoverNodeDiff, node *processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool) changeover.NodeAction {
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
	releaseSteps := BuildStagedReleaseSteps(diff.FromClaim)
	if releaseSteps == nil {
		return action
	}
	// AutoConfirm=false so the staged-release flow gates on the operator's
	// release click at the lineside. The operator confirms partial count
	// via the standard release-prompt dialog before the robot picks up.
	action.EvacOrder = complexSpecWithPayload("", diff.CoreNodeName, releaseSteps, false, diff.FromClaim.PayloadCode)
	action.LogTag = "drop"
	// Unmarked, cutover does not wait for the drop: the task is terminal
	// from plan time and the order still runs. Marked for a tool change, the
	// task stays at empty_requested until the bin leaves the line
	// (advanceEvacDropOnPickup).
	// PIN: TestPlanNodeAction_Drop, TestPlanNodeAction_Drop_AtAMarkedNode
	if domain.MarksNode(diff.FromClaim, diff.CoreNodeName) {
		action.NextState = domain.NodeTaskEmptyRequested
	} else {
		action.NextState = domain.NodeTaskLineCleared
	}
	return action
}
