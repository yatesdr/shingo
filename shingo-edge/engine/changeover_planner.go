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

// BuildChangeoverPlan walks the per-node diffs and emits the order plan.
// Pure: no DB writes, no engine state mutated. The planner only inspects
// the claims, per-node config, and the active-pull snapshot to decide
// what orders are needed.
//
// fallbackAutoConfirm is the engine's web auto-confirm flag, threaded through
// because the retrieve fallback order honours it.
//
// activePullByCoreNode maps CoreNodeName → bool (true = currently the
// active-pull side of an A/B pair). Sequential changeover uses this to
// decide which physical side is "inactive" (swap first, line keeps
// running) vs "active" (swap second, gated by cutover click). Other
// modes ignore it. Empty map is fine — sequential then falls through
// to the documented convention (CoreNodeName=inactive,
// PairedCoreNode=active).
//
// Press-index different-bin-type detection runs as a separate post-
// processor (PlanPressPositions in changeover.go) before
// BuildChangeoverPlan sees the diffs; per-position diffs reach the
// planner with SwapMode = "press_position" and route through the
// dedicated case in buildChangeoverSwap.
//
// places is rule 6's reading of both styles (placesFor: their line positions,
// keep-staged spots and Core's node list), taken from the styles' claims by
// the caller, since a diff's claims may have had their spot taken off for the
// leg (legDiffs). The zero value excludes no borrowed spot and takes every
// source as one spot.
func BuildChangeoverPlan(diffs []ChangeoverNodeDiff, nodes []processes.Node, fallbackAutoConfirm bool, activePullByCoreNode map[string]bool, tooling toolingChangeover, places changeoverPlaces) changeover.Plan {
	plan, _ := BuildChangeoverPlanReporting(diffs, nodes, fallbackAutoConfirm, activePullByCoreNode, tooling, places)
	return plan
}

// BuildChangeoverPlanReporting is BuildChangeoverPlan with its one silence
// spoken: the second return names, in diff order, every CHANGED node the plan
// dropped because it has no process_nodes row. Such a node gets no action and
// no order however well it was planned — the flow composer's preview lists
// these as unresolved beside the participants assertParticipantsResolve
// names, so the operator sees the work that will not happen before pressing
// START.
//
// A sibling rather than a change to BuildChangeoverPlan's return, because
// that function's two callers (the desktop preview and Start) consume the
// plan and nothing else; widening their contract for a third caller's need
// is what this repo's interface tripwires exist to catch. The plan returned
// here IS the plan BuildChangeoverPlan returns.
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

// resolveSequentialActivePull computes inactive/active node names for a
// sequential A/B-paired claim using the active-pull snapshot. An unpaired
// claim, a one-node line, returns empty strings: it has no pair, so no side is
// parked, and its builder plans its node as the active side (final brief 2b;
// buildSequentialPerPositionSwap).
//
// ── THE TIE-BREAK IS BY NAME, NOT BY WHICH CLAIM IS ASKING (per-node) ─────
//
// It used to be "CoreNodeName=inactive, PairedCoreNode=active", which reads as
// a convention and was one while ONE order covered the whole press: only the
// active-side claim ever called this, so there was only one answer.
//
// Per-node, BOTH positions call it — each from its own claim, where core and
// paired are swapped. Under the old convention the tie-break therefore gave
// position A "A is parked" and position B "B is parked", and each side built
// the immediate order: two robots clearing both positions of a running press at
// once, no cutover wait anywhere, and a cutover click with nothing to release.
// The snapshot-driven arms were always symmetric; only the tie-break was not.
//
// So the tie-break sorts the pair and takes the lower name as parked. Any total
// order over the two names works — what matters is that it is a function of the
// PAIR and not of the caller, so both diffs of one press agree.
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

// markChangeoverRefillEmpty is the BOUNDARY half of the produce-refill
// invariant: every changeover order leaving this planner that picks up at the
// to-claim's inbound source fetches an EMPTY carrier, whichever builder made it.
//
// refillPickup is the first half and the one that matters at review time — it
// makes the unflagged step hard to WRITE. This is defence in depth for the step
// that got built some other way: a struct literal, a helper added later, a mode
// whose builder assembles its list by hand. The cost of missing it is an order
// that can never dispatch and never fails (Hopkinsville, 2026-08-26/27), so it
// is worth paying for twice.
//
// Idempotent by construction: markInboundEmpty only ever SETS Empty, so a leg
// its builder already flagged is untouched, and the two halves cannot disagree.
//
// Retrieve specs are left alone — planAddAction carries the same decision in
// RetrieveOrderSpec.RetrieveEmpty, which it sets itself and which was never
// the broken path.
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

// assignDispatch wires a ChangeoverDispatch into NodeAction.SupplyOrder/EvacOrder.
// processNode is the line node both legs belong to (CoreNodeName); empty
// DeliveryNode for the evac order lets Core resolve from the steps.
//
// evacPayloadCode is the FROM-style payload, stamped on the outgoing order
// explicitly. Left blank, lookupPayloadMeta (orders/manager.go) backfills it
// with the TARGET style's payload during a changeover.
//
// WHAT THE STAMP STILL DOES, AND WHAT IT NO LONGER DOES. When ALN_001
// (2026-06-01) happened, Core filtered the line pickup by the order's payload,
// so a blank-then-backfilled tag failed to claim the old bin at the line. It no
// longer does: a removal pickup at the order's own line node binds whatever bin
// is resident, payload-agnostic (shingo-core dispatch/allocator.go, the ALN_006
// fix), and Core places the carrier by the BIN's payload (carrierPayloadFor).
// The stamp still matters where a pickup is filtered — press-index R2 indexing
// an old tote through carriesFromPayload below — and it is the order's part for
// the containment divert and the audit (evac_payload_mismatch fires when the
// resident differs). Where the old carrier GOES is not this tag's job: the
// FROM claim's OutboundDestination is its aim, and Core sends a carrier of
// another part to its own claim's outbound at the lift. Mirrors the
// SituationDrop path, which passes FromClaim.PayloadCode the same way.
func assignDispatch(action *changeover.NodeAction, processNode, evacPayloadCode string, d ChangeoverDispatch) {
	if d.Roles != nil {
		// Role-declared two-leg swap: the builder told us which leg clears the
		// line (evac) and which supplies it (supply), so nothing here infers a
		// role from field order. This is what makes the press-index slot
		// inversion unrepresentable. The evac leg carries the from-style payload
		// so it can claim the outgoing bin at the line (ALN_001); its delivery
		// node stays blank for Core to derive from its steps.
		s, e := d.Roles.supply, d.Roles.evac
		// The evac leg removes the old line bin, so it always carries the
		// from-style payload. The supply leg carries it only when it too picks
		// up an old bin — press-index's R2 indexes an existing tote, so it does;
		// two_robot's supply fetches a fresh bin, so it doesn't (blank ->
		// backfilled to the target style). Getting this wrong reopens ALN_001:
		// an old-tote pickup filtered for the new payload finds no bin.
		supplyPayload := ""
		if s.carriesFromPayload {
			supplyPayload = evacPayloadCode
		}
		action.SupplyOrder = complexSpecWithPayload(s.deliveryNode, processNode, s.steps, s.autoConfirm, supplyPayload)
		action.EvacOrder = complexSpecWithPayload(e.deliveryNode, processNode, e.steps, e.autoConfirm, evacPayloadCode)
		return
	}
	if d.StepsA != nil {
		// Single-order shapes stamp the from-style payload only when they open by
		// lifting an OLD bin off the line (press_position's evac+refill). The
		// stage-first shapes don't, and must keep the blank that backfills to the
		// target style.
		payloadA := ""
		if d.CarriesFromPayloadA {
			payloadA = evacPayloadCode
		}
		action.SupplyOrder = complexSpecWithPayload(d.DeliveryNodeA, processNode, d.StepsA, d.AutoConfirmA, payloadA)
		action.SupplyOrder.Complex.CurtainWaits = d.CurtainWaitsA
	}
	if d.StepsB != nil {
		action.EvacOrder = complexSpecWithPayload("", processNode, d.StepsB, d.AutoConfirmB, evacPayloadCode)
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
	assignDispatch(&action, diff.CoreNodeName, diff.FromClaim.PayloadCode, planned.dispatch)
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
		// Drop must check OutboundDestination — that's what
		// BuildReleaseSteps actually consumes. The previous gate
		// keyed on OutboundStaging, which silently skipped real
		// misconfigured nodes (the ALN_002 silent-skip incident).
		// Fail loudly, naming the field and the style: START refuses
		// the whole changeover on it (rule 13).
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
	// A mark on this node gates whether cutover waits for this drop.
	// Unmarked, the bin can be retrieved at leisure; cutover does not
	// depend on it, so the task is terminal from plan time. The drop
	// order still runs (operator confirms partial count at the lineside
	// release prompt and the robot returns the bin), it just isn't on
	// the cutover critical path. Marked, the position must be clear for
	// the tool change: the task stays at empty_requested until the bin
	// physically leaves the line (handled in the pickup hook).
	if domain.MarksNode(diff.FromClaim, diff.CoreNodeName) {
		action.NextState = domain.NodeTaskEmptyRequested
	} else {
		action.NextState = domain.NodeTaskLineCleared
	}
	return action
}
