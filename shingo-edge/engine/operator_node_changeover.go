package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingoedge/domain"
	"shingoedge/engine/changeover"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// changeoverNodeCtx is what Retry (ReplanChangeoverNode) loads for a node of
// the open changeover: the changeover, the node and its task.
type changeoverNodeCtx struct {
	changeover *processes.Changeover
	node       *processes.Node
	nodeTask   *processes.NodeTask
}

// loadChangeoverNode loads the open changeover of processID, the node (which
// must be one of the process's) and its task. With no changeover open, or one
// being cancelled, it says so in Retry's words: Retry (ReplanChangeoverNode) is
// its one caller.
func (e *Engine) loadChangeoverNode(processID, nodeID int64) (*changeoverNodeCtx, error) {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("no changeover is open on this process, so there is nothing to Retry")
	}
	if err != nil {
		return nil, err
	}
	if changeover.State == domain.ChangeoverCancelling {
		return nil, errors.New("the changeover is being cancelled, so there is nothing to Retry")
	}
	node, _, _, err := loadActiveNode(e.db, nodeID)
	if err != nil {
		return nil, err
	}
	if node.ProcessID != processID {
		return nil, fmt.Errorf("node does not belong to process")
	}
	nodeTask, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, node.ID)
	if err != nil {
		return nil, err
	}
	return &changeoverNodeCtx{changeover: changeover, node: node, nodeTask: nodeTask}, nil
}

// ReplanChangeoverNode is a node's Retry: START's plan for that one node of the
// open changeover (replanAction), applied through START's applier
// (applyPlannedAction), so it orders what START would order there now and the
// node's row reads as START left it. It is refused, saying why:
//   - while an order linked to the node is live, naming the order;
//   - on a node that is not in error, capacity_blocked, or left with no order
//     by START (swap_required). capacity_blocked is only ever a drop's
//     (handleNodeOrderFailed) and counts as finished for a drop
//     (NodeTaskState.IsTerminal), so Retry admits that one finished state
//     itself;
//   - on the pulling side of a Sequential A/B pair whose partner's leg has not
//     delivered, naming the partner: that side's leg is made when it does
//     (heldLegAfterDelivery).
//
// A plan that fails leaves the node in error with the reason on its row, and
// the reason is returned.
// PIN: TestChangeoverFlow_RetryPlansTheNodeAsStartDoes, TestRetry_ACapacityBlockedDropOrdersItsRemovalAgain, TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers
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

// replanAction is START's plan for one node of the open changeover co
// (replanOf), node's action taken from it.
func (e *Engine) replanAction(co *processes.Changeover, node *processes.Node) (changeover.NodeAction, error) {
	in, err := e.replanInputsOf(co)
	if err != nil {
		return changeover.NodeAction{}, err
	}
	plan, err := e.replanOf(in)
	if err != nil {
		return changeover.NodeAction{}, err
	}
	for _, a := range plan.Actions {
		if a.NodeID == node.ID {
			return a, nil
		}
	}
	return changeover.NodeAction{}, fmt.Errorf("START plans nothing at node %s now: it already holds the new style's "+
		"part, or neither style changes it. Skip it", node.Name)
}

// replanInputs is what START's plan for an open changeover is built from: its
// two styles' claims, their diffs through START's diff passes
// (applyChangeoverDiffPostProcessorsAt, on the seats as they stand now), and the
// process's nodes.
type replanInputs struct {
	fromClaims, toClaims []processes.NodeClaim
	tooling              toolingChangeover
	diffs                []ChangeoverNodeDiff
	nodes                []processes.Node
}

// replanInputsOf reads co's replanInputs.
func (e *Engine) replanInputsOf(co *processes.Changeover) (*replanInputs, error) {
	in := &replanInputs{}
	if co.FromStyleID != nil {
		claims, err := e.db.ListStyleNodeClaims(*co.FromStyleID)
		if err != nil {
			return nil, fmt.Errorf("list from-style claims: %w", err)
		}
		in.fromClaims = claims
	}
	toClaims, err := e.db.ListStyleNodeClaims(co.ToStyleID)
	if err != nil {
		return nil, fmt.Errorf("list to-style claims: %w", err)
	}
	in.toClaims = toClaims
	state := e.nodeStateAt(co.ProcessID)
	in.tooling = planToolingChangeover(in.fromClaims, toClaims, state)
	if in.diffs, err = e.applyChangeoverDiffPostProcessorsAt(co.ProcessID, state, DiffStyleClaims(in.fromClaims, toClaims)); err != nil {
		return nil, err
	}
	if in.nodes, err = e.db.ListProcessNodesByProcess(co.ProcessID); err != nil {
		return nil, err
	}
	return in, nil
}

// lockedLines is the cells START's plan is decided under (startLockedLines).
func (in *replanInputs) lockedLines() []string {
	return startLockedLines(&changeoverPlan{fromClaims: in.fromClaims, toClaims: in.toClaims, diffs: in.diffs})
}

// replanOf is START's whole plan for an open changeover from its inputs: the
// tool change as PreviewChangeoverPlan reads it (toolingAsItStands), built by
// BuildChangeoverPlan with the pull bits as they stand and the tool change's
// facts of the two styles. Retry takes one node's action from it, and the
// changeover's one point its clear waiting positions' (planClearPositions).
// Its refusal names no button: a waiting position's note shows it too.
func (e *Engine) replanOf(in *replanInputs) (changeover.Plan, error) {
	// A retry orders no spot return of its own, so a leaving spare it would
	// carry out first is carried by its leg as at START.
	tooling, err := e.toolingAsItStands(in.tooling, in.fromClaims, in.toClaims, in.nodes)
	if err != nil {
		return changeover.Plan{}, err
	}
	return BuildChangeoverPlan(in.diffs, in.nodes, e.cfg.AutoConfirm(), e.activePullSnapshot(in.nodes),
		tooling, e.changeoverPlaces(in.fromClaims, in.toClaims)), nil
}

// SwitchNodeToTarget is the operator's Switch on one node: it points the
// node's runtime at the process's target style's claim and, with a changeover
// open, marks the node's task switched, rolls up its station and pokes the
// cutover. A drop's task, which has no target claim, is marked line_cleared
// instead. A fanned-out press position resolves its claim through the parent
// its task was planned from (changeoverToClaim). With the changeover being
// cancelled it is refused, writing nothing (errSwitchWhileCancelling): the
// position stays on the running style, which the cancel keeps.
// PIN: TestSwitchNodeToTarget_RefusedWhileTheChangeoverIsBeingCancelled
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

	// A drop has no to-claim (the new style does not use the position), so
	// it is checked before the claim lookup: its task is stamped line_cleared
	// (terminal for a drop, IsNodeTaskStateTerminal) without touching the
	// runtime, and the station rollup runs so an all-drop station completes.
	changeover, coErr := e.db.GetActiveProcessChangeover(processID)
	if coErr == nil && changeover.State == domain.ChangeoverCancelling {
		return errSwitchWhileCancelling
	}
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

	// Skip the advance when the claim is already on the target: the
	// changeover delivery's completion points it there (applyChangeoverRelease,
	// applyOrderBComplex for a single-robot task); the release click does not.
	// The advance is claim-only, so the skip saves only a statement.
	runtime, runtimeErr := e.db.EnsureProcessNodeRuntime(nodeID)
	needsClaimAdvance := runtimeErr != nil || runtime == nil ||
		runtime.ActiveClaimID == nil || *runtime.ActiveClaimID != claimID
	if needsClaimAdvance {
		// The claim only, never the count: a bound carrier's count is a
		// measurement Core reads, and an unbound slot's is already 0, zeroed at
		// the carrier's departure (carrierLeft), which the tile shows as NO BIN
		// (operator-render.js). A count read above and written back here would
		// erase a tick landing between the two.
		// PIN: TestPinH_ClaimAdvanceStatementWritesNoCount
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
		}
		e.pokeCutover(processID)
	}
	return nil
}

// errSwitchWhileCancelling is Skip's and Complete Station's refusal while the
// changeover is being cancelled: the cancel keeps every position on the
// running style.
var errSwitchWhileCancelling = errors.New("the changeover is being cancelled, so the line stays on the running style")

// SwitchOperatorStationToTarget switches every node assigned to a station
// (SwitchNodeToTarget). A node's error is logged and the rest still switch, so
// one misconfigured node does not hold the station's Complete Station; that
// node is recovered from its own screen. A changeover being cancelled refuses
// every node, and that refusal is the answer (errSwitchWhileCancelling).
// PIN: TestChangeoverCancel_NoReleaseAtAPositionItChanges
func (e *Engine) SwitchOperatorStationToTarget(processID, stationID int64) error {
	nodes, err := e.db.ListProcessNodesByStation(stationID)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		err := e.SwitchNodeToTarget(processID, node.ID)
		if errors.Is(err, errSwitchWhileCancelling) {
			return err
		}
		if err != nil {
			log.Printf("switch_station: node %d (process %d): %v — continuing", node.ID, processID, err)
		}
	}
	return nil
}
