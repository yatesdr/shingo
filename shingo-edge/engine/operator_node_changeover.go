package engine

import (
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	ordermgr "shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// changeoverNodeCtx bundles the data loaded by every node-changeover method.
// Built by loadChangeoverNodeCtx, which performs shared validation.
type changeoverNodeCtx struct {
	changeover  *processes.Changeover
	node        *processes.Node
	runtime     *processes.RuntimeState // always loaded; callers that need it can access it
	nodeTask    *processes.NodeTask
	stationTask *processes.StationTask // may be nil (node not assigned to a station)
}

// loadChangeoverNodeCtx loads and validates the common data needed by
// StageNodeChangeoverMaterial, EvacuateNode, and DeliverNewMaterialForChangeover,
// and refuses a task that is already finished. Each caller adds its own
// ensureNodeTaskCanRequestOrder check after this returns.
func (e *Engine) loadChangeoverNodeCtx(processID, nodeID int64) (*changeoverNodeCtx, error) {
	ctx, err := e.loadChangeoverNode(processID, nodeID)
	if err != nil {
		return nil, err
	}
	if isNodeTaskTerminal(ctx.nodeTask) {
		return nil, fmt.Errorf("node %s changeover task is already complete", ctx.node.Name)
	}
	return ctx, nil
}

// loadChangeoverNode is loadChangeoverNodeCtx without the finished-task
// refusal: the open changeover, the node (on processID) and its tasks.
func (e *Engine) loadChangeoverNode(processID, nodeID int64) (*changeoverNodeCtx, error) {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		return nil, err
	}
	node, runtime, _, err := loadActiveNode(e.db, nodeID)
	if err != nil {
		return nil, err
	}
	if node.ProcessID != processID {
		return nil, fmt.Errorf("node does not belong to process")
	}
	stationTask, nodeTask, err := loadChangeoverNodeTask(e.db, changeover.ID, node)
	if err != nil {
		return nil, err
	}
	return &changeoverNodeCtx{
		changeover:  changeover,
		node:        node,
		runtime:     runtime,
		nodeTask:    nodeTask,
		stationTask: stationTask,
	}, nil
}

// recordChangeoverOrder performs the bookkeeping that follows every order creation
// during a node changeover: link orders, update task state, update station task.
// Logs errors instead of silently discarding them (replaces _ = pattern).
// Set updateRuntime=true only for StageNodeChangeoverMaterial, which is the only
// caller that updates the node's runtime order tracking.
func (e *Engine) recordChangeoverOrder(
	ctx *changeoverNodeCtx,
	updateRuntime bool,
	nextOrderID, releaseOrderID *int64,
	newState domain.NodeTaskState,
) {
	if updateRuntime {
		// Staged only. This used to restate ActiveOrderID from ctx.runtime,
		// which was read back at loadActiveNode — so anything that set the
		// active pointer in between was silently reverted to the stale value.
		if err := e.db.SetProcessNodeRuntimeStagedOrder(ctx.node.ID, nextOrderID); err != nil {
			log.Printf("changeover: update runtime orders for node %s: %v", ctx.node.Name, err)
		}
	}
	if err := e.db.LinkChangeoverNodeOrders(
		ctx.nodeTask.ID, nextOrderID, releaseOrderID,
	); err != nil {
		log.Printf("changeover: link orders for node %s: %v", ctx.node.Name, err)
	}
	if err := e.db.UpdateChangeoverNodeTaskState(ctx.nodeTask.ID, newState); err != nil {
		log.Printf("changeover: update node task state for node %s: %v", ctx.node.Name, err)
	}
	if ctx.stationTask != nil {
		if err := e.db.UpdateChangeoverStationTaskState(
			ctx.stationTask.ID, domain.StationTaskInProgress,
		); err != nil {
			log.Printf("changeover: update station task state: %v", err)
		}
	}
}

func (e *Engine) StageNodeChangeoverMaterial(processID, nodeID int64) (*orders.Order, error) {
	ctx, err := e.loadChangeoverNodeCtx(processID, nodeID)
	if err != nil {
		return nil, err
	}
	if err := ensureNodeTaskCanRequestOrder(ctx.nodeTask.NextMaterialOrderID, "staging", e.db); err != nil {
		return nil, err
	}

	// Look up the to-claim from the changeover's target style. A fanned-out
	// press position has no row under its own name and resolves through the parent
	// its task was planned from — see changeoverToClaim.
	toClaim := e.changeoverToClaim(ctx.changeover.ToStyleID, ctx.node, ctx.nodeTask)
	if toClaim == nil {
		return nil, fmt.Errorf("no claim for target style on node %s", ctx.node.Name)
	}

	if toClaim.InboundStaging != "" {
		steps := BuildStageSteps(toClaim)
		// Nothing to stage: the incoming carrier is the spare already standing on
		// inbound staging (a keep-staged claim naming the same node as both). The
		// changeover's own leg collects it from there; a retrieve to the line
		// would put a second bin on it.
		if steps == nil && spotNode(toClaim) == toClaim.InboundStaging {
			return nil, fmt.Errorf("node %s: its incoming bin is the spare kept on %s — there is nothing to stage",
				ctx.node.Name, toClaim.InboundStaging)
		}
		if steps != nil {
			order, err := e.orderMgr.CreateComplexOrder(&ctx.node.ID, 1, toClaim.InboundStaging, toClaim.CoreNodeName, steps,
				e.changeoverOrigin(ctx.changeover.ID))
			if err != nil {
				return nil, err
			}
			e.recordChangeoverOrder(ctx, true, &order.ID, nil, domain.NodeTaskStagingRequested)
			return order, nil
		}
	}

	// Direct delivery if no staging configured. Source group: toClaim.InboundSource
	// so the changeover retrieve honours the configured supermarket; empty
	// preserves Core's global FIFO fallback for legacy claims.
	order, err := e.orderMgr.CreateRetrieveOrder(ordermgr.RetrieveSpec{Process: &ctx.node.ID,
		Delivery: toClaim.CoreNodeName, Source: toClaim.InboundSource, Payload: toClaim.PayloadCode,
		Quantity: 1, Empty: toClaim.Role == protocol.ClaimRoleProduce, AutoConfirm: e.cfg.AutoConfirm(),
		Origin: e.changeoverOrigin(ctx.changeover.ID)})
	if err != nil {
		return nil, err
	}
	e.recordChangeoverOrder(ctx, true, &order.ID, nil, domain.NodeTaskStagingRequested)
	return order, nil
}

func (e *Engine) EvacuateNode(processID, nodeID int64, partialQty int64) (*orders.Order, error) {
	ctx, err := e.loadChangeoverNodeCtx(processID, nodeID)
	if err != nil {
		return nil, err
	}
	if err := ensureNodeTaskCanRequestOrder(ctx.nodeTask.OldMaterialReleaseOrderID, "line clear", e.db); err != nil {
		return nil, err
	}

	// Use claim-based release. A fanned-out press position has no row under its own
	// name; changeoverFromClaim resolves it through the parent the position's task
	// was planned from.
	fromClaim := e.changeoverFromClaim(ctx.node, ctx.nodeTask)
	// A curtained node takes the complex shape, so the pickup gets a station
	// wait in front (S7); this button is the operator's press, remembered at
	// the wait, with the count they entered.
	curtained := e.curtainedCoreNodes()
	if fromClaim != nil && curtained[fromClaim.CoreNodeName] && fromClaim.OutboundDestination != "" {
		steps, firstWait := withCurtainWaits(BuildReleaseSteps(fromClaim), curtained,
			func(n string) protocol.ComplexOrderStep { return stationWait(n, release.PurposeReady) })
		order, err := e.orderMgr.CreateComplexOrderWithAutoConfirm(&ctx.node.ID, 1, "", fromClaim.CoreNodeName, steps,
			e.changeoverOrigin(ctx.changeover.ID))
		if err != nil {
			return nil, err
		}
		var choices release.Choices
		if partialQty > 0 {
			n := int(partialQty)
			choices = release.Choices{Mode: string(DispositionSendPartialBack), PartialCount: &n}
		}
		e.writeCreationIntent(order.ID, firstWait, release.PurposeReady, "operator", choices)
		e.recordChangeoverOrder(ctx, false, ctx.nodeTask.NextMaterialOrderID, &order.ID, domain.NodeTaskEmptyRequested)
		return order, nil
	}

	// Anywhere else the click is the release: a move, the Material page's door,
	// carrying the count the operator entered (the cache when none), so Core
	// reads it at the claim and chooses the drop from it at dispatch. The
	// position claim is passed through because the release path resolves
	// claims by node name too, and would otherwise refuse the same position for
	// the same reason.
	var count *int
	if partialQty > 0 {
		n := int(partialQty)
		count = &n
	}
	order, err := e.releaseNodeWithClaim(nodeID, 1, count, fromClaim)
	if err != nil {
		return nil, err
	}
	e.recordChangeoverOrder(ctx, false, ctx.nodeTask.NextMaterialOrderID, &order.ID, domain.NodeTaskEmptyRequested)
	return order, nil
}

func (e *Engine) DeliverNewMaterialForChangeover(processID, nodeID int64) (*orders.Order, error) {
	ctx, err := e.loadChangeoverNodeCtx(processID, nodeID)
	if err != nil {
		return nil, err
	}
	if err := ensureNodeTaskCanRequestOrder(ctx.nodeTask.NextMaterialOrderID, "release", e.db); err != nil {
		return nil, err
	}

	// Use claim-based delivery — check if this is a restore (changeover-only) or new material
	toClaim := e.changeoverToClaim(ctx.changeover.ToStyleID, ctx.node, ctx.nodeTask)
	if toClaim == nil {
		return nil, fmt.Errorf("no claim for target style on node %s", ctx.node.Name)
	}

	// THE STAGING NODE IS A PROPERTY OF THE CELL, NOT OF ONE POSITION IN IT.
	//
	// A fanned-out press position has no claim row, so toClaim here is synthesized —
	// and SynthesizePositionClaim clears InboundStaging on purpose, because
	// the diff pipeline needs a synthesized Add to fall through to a direct
	// retrieve that the tooling decorator then adds the hold to. Reading that
	// cleared field here as "this node does not stage" is what made this button
	// return 200, mark the position released, and deliver nothing (N1-a, sim
	// 2026-08-24). The position's answer is its parent's answer.
	staging := toClaim.InboundStaging
	if staging == "" {
		if parent := e.parentClaimOf(ctx.nodeTask.ToClaimID); parent != nil {
			staging = parent.InboundStaging
		}
	}
	if staging != "" {
		stagedClaim := *toClaim
		stagedClaim.InboundStaging = staging
		steps := BuildStagedDeliverSteps(&stagedClaim)
		if steps != nil {
			order, err := e.orderMgr.CreateComplexOrder(&ctx.node.ID, 1, toClaim.CoreNodeName, toClaim.CoreNodeName, steps,
				e.changeoverOrigin(ctx.changeover.ID))
			if err != nil {
				return nil, err
			}
			e.recordChangeoverOrder(ctx, false, &order.ID, ctx.nodeTask.OldMaterialReleaseOrderID, domain.NodeTaskReleaseRequested)
			return order, nil
		}
		// The cell stages but no steps could be built, so nothing is coming.
		// Refuse rather than mark released: "released" on a node whose material
		// never moved is the lie this whole round has been removing.
		return nil, fmt.Errorf("node %s stages its inbound material at %s but no delivery could be "+
			"built for it — the position's material has not moved", ctx.node.Name, staging)
	}

	// No staging anywhere in the cell — the material goes straight to the node,
	// so there is nothing to release from and the task is done.
	e.recordChangeoverOrder(ctx, false, ctx.nodeTask.NextMaterialOrderID, ctx.nodeTask.OldMaterialReleaseOrderID, domain.NodeTaskReleased)
	return nil, nil
}

// parentClaimOf loads the persisted claim a synthesized position claim was derived
// from. The id is the parent's precisely because SynthesizePositionClaim
// keeps it — see the contract note there.
func (e *Engine) parentClaimOf(claimID *int64) *processes.NodeClaim {
	if claimID == nil {
		return nil
	}
	claim, err := e.db.GetStyleNodeClaim(*claimID)
	if err != nil {
		return nil
	}
	return claim
}

// ReplanChangeoverNode is a node's Retry: START's plan for that one node of the
// open changeover (replanAction), applied through START's applier
// (applyPlannedAction), so it orders what START would order there now and the
// node's row reads as START left it. It is refused, saying why:
//   - while an order linked to the node is live, naming the order;
//   - on a node that is not in error, capacity_blocked, or left with no order
//     by START (swap_required). capacity_blocked is only ever a drop's
//     (handleNodeOrderFailed) and counts as finished for a drop
//     (NodeTaskState.IsTerminal), so Retry loads the node without
//     loadChangeoverNodeCtx's finished-task refusal and admits that one
//     finished state itself;
//   - on the pulling side of a Sequential A/B pair whose partner's leg has not
//     delivered, naming the partner: that side's leg is made when it does
//     (heldLegAfterDelivery).
//
// A plan that fails leaves the node in error with the reason on its row, and
// the reason is returned. Pins: TestChangeoverFlow_RetryPlansTheNodeAsStartDoes,
// TestRetry_ACapacityBlockedDropOrdersItsRemovalAgain.
func (e *Engine) ReplanChangeoverNode(processID, nodeID int64) error {
	ctx, err := e.loadChangeoverNode(processID, nodeID)
	if err != nil {
		return err
	}
	if isNodeTaskTerminal(ctx.nodeTask) && ctx.nodeTask.State != domain.NodeTaskCapacityBlocked {
		return fmt.Errorf("node %s changeover task is already complete", ctx.node.Name)
	}
	for _, id := range []*int64{ctx.nodeTask.NextMaterialOrderID, ctx.nodeTask.OldMaterialReleaseOrderID} {
		if id == nil {
			continue
		}
		o, err := e.db.GetOrder(*id)
		if err != nil {
			return fmt.Errorf("node %s: its order %d cannot be read: %w", ctx.node.Name, *id, err)
		}
		if !ordermgr.IsTerminal(o.Status) {
			return fmt.Errorf("node %s has order %s live (%s): let it finish or cancel it, then Retry",
				ctx.node.Name, o.UUID, o.Status)
		}
	}
	if s := ctx.nodeTask.State; s != domain.NodeTaskError && s != domain.NodeTaskSwapRequired &&
		s != domain.NodeTaskCapacityBlocked {
		return fmt.Errorf("node %s is %s: Retry is for a node whose orders failed or were never made", ctx.node.Name, s)
	}
	action, err := e.replanAction(ctx.changeover, ctx.node)
	if err != nil {
		return err
	}
	if partner, ok := e.sequentialPartnerToHoldFor(action); ok && e.partnerLegUndelivered(ctx.changeover, partner) {
		return fmt.Errorf("node %s waits for its partner %s: its leg is made when %s's leg delivers",
			ctx.node.Name, partner.Name, partner.Name)
	}
	if err := e.db.SetChangeoverNodeTaskSkipNote(ctx.nodeTask.ID, ""); err != nil {
		log.Printf("changeover: clear the reason on node %s before its Retry: %v", ctx.node.Name, err)
	}
	e.applyPlannedAction(ctx.changeover, action)
	if action.Err != nil {
		return action.Err
	}
	if task, err := e.db.GetChangeoverNodeTaskByNode(ctx.changeover.ID, ctx.node.ID); err == nil &&
		task.State == domain.NodeTaskError {
		return fmt.Errorf("node %s: %s", ctx.node.Name, task.SkipNote)
	}
	return nil
}

// replanAction is START's plan for one node of the open changeover co: the
// changeover's two styles' claims through START's diff passes
// (applyChangeoverDiffPostProcessors, on the seats as they stand now), the
// keep-staged spots read as PreviewChangeoverPlan reads them, the whole plan
// built by BuildChangeoverPlan with the pull bits as they stand and the
// tooling decoration of the two styles, and node's action taken from it.
func (e *Engine) replanAction(co *processes.Changeover, node *processes.Node) (changeover.NodeAction, error) {
	var fromClaims []processes.NodeClaim
	if co.FromStyleID != nil {
		claims, err := e.db.ListStyleNodeClaims(*co.FromStyleID)
		if err != nil {
			return changeover.NodeAction{}, fmt.Errorf("list from-style claims: %w", err)
		}
		fromClaims = claims
	}
	toClaims, err := e.db.ListStyleNodeClaims(co.ToStyleID)
	if err != nil {
		return changeover.NodeAction{}, fmt.Errorf("list to-style claims: %w", err)
	}
	diffs, err := e.applyChangeoverDiffPostProcessors(co.ProcessID, DiffStyleClaims(fromClaims, toClaims))
	if err != nil {
		return changeover.NodeAction{}, err
	}
	nodes, err := e.db.ListProcessNodesByProcess(co.ProcessID)
	if err != nil {
		return changeover.NodeAction{}, err
	}
	if spots := changeoverSpots(fromClaims, toClaims, nodes); len(spots) > 0 {
		reads := e.readSpots(spots)
		if unknown := unknownSpots(spots, reads); len(unknown) > 0 {
			return changeover.NodeAction{}, fmt.Errorf("Core did not say what stands on keep-staged spot %s; press Retry again",
				strings.Join(unknown, ", "))
		}
		live, err := e.db.ListActiveOrders()
		if err != nil {
			return changeover.NodeAction{}, err
		}
		diffs = legDiffs(diffs, readsLessLeaving(reads, live, spots, nil))
	}
	plan := BuildChangeoverPlan(diffs, nodes, e.cfg.AutoConfirm(), e.activePullSnapshot(nodes),
		planToolingChangeover(fromClaims, toClaims))
	for _, a := range plan.Actions {
		if a.NodeID == node.ID {
			return a, nil
		}
	}
	return changeover.NodeAction{}, fmt.Errorf("START plans nothing at node %s now: it already holds the new style's "+
		"part, or neither style changes it. Skip it", node.Name)
}

func (e *Engine) SwitchNodeToTarget(processID, nodeID int64) error {
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return err
	}
	if process.TargetStyleID == nil {
		return fmt.Errorf("process has no target style")
	}
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil {
		return err
	}
	if node.ProcessID != processID {
		return fmt.Errorf("node does not belong to process")
	}

	// Drop check before claim lookup: a drop node has no to-claim by
	// design (the new style doesn't use this position), so
	// GetStyleNodeClaimByNode returns ErrNoRows and bails the whole
	// Switch / Complete-Station action. Stamp line_cleared (terminal for
	// drop, per IsNodeTaskStateTerminal) without touching runtime, then
	// run the station rollup so an all-drop station still completes.
	changeover, coErr := e.db.GetActiveProcessChangeover(processID)
	var nodeTask *processes.NodeTask
	if coErr == nil {
		task, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
		if err == nil {
			nodeTask = task
		}
		if nodeTask != nil && nodeTask.Situation == "drop" {
			if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskLineCleared); err != nil {
				log.Printf("switch_node: update drop task state for task %d: %v", nodeTask.ID, err)
			}
			e.rollupStationTaskAfterNodeSwitch(changeover.ID, node)
			e.pokeCutover(processID)
			return nil
		}
	}

	// A fanned-out press position has no claim under its own name and resolves
	// through the parent its task was planned from. Without this the position's
	// task can never reach `switched`, and because the cutover gate blocks on
	// any live task the whole changeover deadlocks with cancel as the only exit.
	claim := e.changeoverToClaim(*process.TargetStyleID, node, nodeTask)
	if claim == nil {
		return fmt.Errorf("target style claim not found for node")
	}
	claimID := claim.ID

	// Skip the advance when the claim pointer is already on the target.
	//
	// WHAT ARMS THE SKIP is the changeover delivery completing —
	// applyChangeoverRelease for the direct shape, applyStagedDelivery for the
	// staging one. This comment used to name the release CLICK, which does not
	// point the claim anywhere: ReleaseOrderWithLineside's only runtime write is
	// the release count write (writeReleaseCount), a count and the
	// released-empty flag. On the
	// direct path the skip could therefore never fire, and this arm re-ran on
	// every switch.
	//
	// The skip used to guard the count: the advance wrote one back, and once the
	// claim was on target that clobbered the ticks counted while the robots
	// headed home. The advance is claim-only now (DESIGN-H §9.1), so the skip
	// only saves a statement.
	runtime, runtimeErr := e.db.EnsureProcessNodeRuntime(nodeID)
	needsClaimAdvance := runtimeErr != nil || runtime == nil ||
		runtime.ActiveClaimID == nil || *runtime.ActiveClaimID != claimID
	if needsClaimAdvance {
		// NO CAPACITY SEED. This wrote the since-removed deliveredFallbackUOP(claim) — capacity for
		// consume, 0 for produce — which is a POLICY number in a field that Core
		// reads as a physical measurement. It existed to hold a consume tile above
		// its reorder point during the window between the switch and its bin
		// landing: hysteresis, invented locally, indistinguishable downstream from
		// a count of parts somebody could have gone and touched.
		//
		// The window it covers is a node with no carrier on it. Zero is what is
		// there. The tile says NO BIN off the same absence rather than rendering
		// a full carrier that has not arrived (operator-render.js), so the reason
		// the seed existed is served by saying so instead of by inventing a number.
		//
		// A BOUND CARRIER KEEPS ITS COUNT. When active_bin_id names a carrier, the
		// number on the row is a measurement of something physically standing
		// there, and both a capacity seed and a zero seed destroy it — the first
		// tells the line a starved node is full, the second tells it a full node
		// is starved, and the next PLC tick ships the wrong one to Core. Advance
		// the claim; leave the measurement alone.
		//
		// LEAVING IT ALONE MEANS NOT WRITING IT. This passed back the count read
		// above, so a tick between that read and the write was erased; the
		// claim-only statement cannot (DESIGN-H §9.1, pin
		// TestPinH_ClaimAdvanceStatementWritesNoCount). An unbound slot's count
		// is already 0: the carrier's departure zeroed it (carrierLeft).
		if sink := e.deltaSink(); sink != nil {
			if err := sink.SetClaim(nodeID, &claimID); err != nil {
				return err
			}
		}
	}

	if coErr == nil {
		if nodeTask != nil {
			if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskSwitched); err != nil {
				log.Printf("switch_node: update node task state for task %d: %v", nodeTask.ID, err)
			}
			e.rollupStationTaskAfterNodeSwitch(changeover.ID, node)
		}
		e.pokeCutover(processID)
	}
	return nil
}

// rollupStationTaskAfterNodeSwitch updates the parent station task state
// after a per-node switch / drop. Called by both the non-drop "switched"
// path and the drop "line_cleared" early-return so the station tile
// reflects partial vs. all-nodes-terminal regardless of which leg
// finished the last node. No-op for nodes not assigned to a station.
func (e *Engine) rollupStationTaskAfterNodeSwitch(changeoverID int64, node *processes.Node) {
	if node.OperatorStationID == nil {
		return
	}
	stationTask, err := e.db.GetChangeoverStationTaskByStation(changeoverID, *node.OperatorStationID)
	if err != nil {
		return
	}
	stationNodeTasks, _ := e.db.ListChangeoverNodeTasksByStation(changeoverID, stationTask.OperatorStationID)
	allDone := true
	for _, snt := range stationNodeTasks {
		if !domain.IsNodeTaskStateTerminal(snt.State, snt.Situation) {
			allDone = false
			break
		}
	}
	newState := domain.StationTaskInProgress
	if allDone {
		newState = domain.StationTaskSwitched
	}
	if err := e.db.UpdateChangeoverStationTaskState(stationTask.ID, newState); err != nil {
		log.Printf("switch_node: update station task state (%s) for task %d: %v", newState, stationTask.ID, err)
	}
}

// SwitchOperatorStationToTarget switches every node assigned to a
// station. Per-node errors are logged and skipped rather than aborting
// the whole station — pre-fix, a single misconfigured node (most
// commonly a drop whose target style has no claim, before the drop
// branch was added above) stranded every other node behind it. The
// underlying recovery for a stuck node still happens via the per-node
// HMI, but the station-level "Complete Station" action stops being a
// hostage to one bad row.
func (e *Engine) SwitchOperatorStationToTarget(processID, stationID int64) error {
	nodes, err := e.db.ListProcessNodesByStation(stationID)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if err := e.SwitchNodeToTarget(processID, node.ID); err != nil {
			log.Printf("switch_station: node %d (process %d): %v — continuing", node.ID, processID, err)
		}
	}
	return nil
}
