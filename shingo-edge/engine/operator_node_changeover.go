package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"

	"shingoedge/domain"
	"shingoedge/engine/changeover"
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
// node's row reads as START left it. It decides under START's lines
// (lockedLines), from the changeover and the task read again there. It is
// refused, saying why:
//   - while an order linked to the node is live, or one of the changeover's own
//     that its task does not name works the line there, naming the order;
//   - on a node that is not in error, capacity_blocked, or left with no order
//     by START (swap_required). capacity_blocked is only ever a drop's
//     (handleNodeOrderFailed) and counts as finished for a drop
//     (NodeTaskState.IsTerminal), so Retry admits that one finished state
//     itself;
//   - on the pulling side of a Sequential A/B pair whose partner's leg has not
//     delivered, naming the partner (HeldForPartner, which its row asks too).
//
// A plan that fails leaves the node in error with the reason on its row, and
// the reason is returned.
// PIN: TestChangeoverFlow_RetryPlansTheNodeAsStartDoes, TestRetry_ACapacityBlockedDropOrdersItsRemovalAgain, TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers
// PIN: TestRetry_AndTheHeldLegsMakerMakeOneLegBetweenThem, TestRetry_AndTheHeldLegsMakerReadTheTaskAgainUnderTheLine, TestRetry_ALegItsTaskDoesNotNameIsSeen
func (e *Engine) ReplanChangeoverNode(processID, nodeID int64) error {
	ctx, err := e.loadChangeoverNode(processID, nodeID)
	if err != nil {
		return err
	}
	in, err := e.replanInputsOf(ctx.changeover)
	if err != nil {
		return err
	}
	defer e.lockCells(in.lockedLines())()
	asked := ctx.changeover.ID
	if ctx, err = e.loadChangeoverNode(processID, nodeID); err != nil {
		return err
	}
	if ctx.changeover.ID != asked {
		return errors.New("another changeover was started meanwhile: nothing was ordered")
	}
	if isNodeTaskTerminal(ctx.nodeTask) && ctx.nodeTask.State != domain.NodeTaskCapacityBlocked {
		return fmt.Errorf("node %s changeover task is already complete", ctx.node.Name)
	}
	if err := e.refuseRetryOverALiveLeg(ctx); err != nil {
		return err
	}
	if s := ctx.nodeTask.State; s != domain.NodeTaskError && s != domain.NodeTaskSwapRequired &&
		s != domain.NodeTaskCapacityBlocked {
		return fmt.Errorf("node %s is %s: Retry is for a node whose orders failed or were never made", ctx.node.Name, s)
	}
	if partner := e.HeldForPartner(ctx.changeover, ctx.nodeTask); partner != "" {
		return fmt.Errorf("node %s waits for its partner: nothing is ordered here until %s has its new bin",
			ctx.node.Name, partner)
	}
	action, err := e.replanAction(ctx.changeover, in, ctx.node)
	if err != nil {
		return err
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

// refuseRetryOverALiveLeg refuses a Retry while a live order at the node is a
// leg of its task (taskLinksLeg), or is the changeover's own and works the line
// though the task does not name it: the Edge stopped between making the leg and
// naming it there.
func (e *Engine) refuseRetryOverALiveLeg(ctx *changeoverNodeCtx) error {
	live, err := e.db.ListActiveOrdersByProcessNode(ctx.node.ID)
	if err != nil {
		return fmt.Errorf("node %s: its orders cannot be read: %w", ctx.node.Name, err)
	}
	own := e.changeoverOrigin(ctx.changeover.ID).ID
	for i := range live {
		o := &live[i]
		if taskLinksLeg(ctx.nodeTask, o) || (own != "" && o.OriginID == own && orderWorksTheCell(o)) {
			return fmt.Errorf("node %s has order %s live (%s): let it finish or cancel it, then Retry",
				ctx.node.Name, o.UUID, o.Status)
		}
	}
	return nil
}

// replanAction is START's plan for one node of the open changeover co
// (replanOf), node's action taken from it. Its caller holds in's lines. A plan
// leaves a node out where the styles want the same there, or where what the
// entering one wants already stands (ChangeoverNodeDiff.AlreadyDone).
// PIN: TestRetry_NamesEveryReasonItPlansNothing
func (e *Engine) replanAction(co *processes.Changeover, in *replanInputs, node *processes.Node) (changeover.NodeAction, error) {
	plan, err := e.replanOf(co, in)
	if err != nil {
		return changeover.NodeAction{}, err
	}
	for _, a := range plan.Actions {
		if a.NodeID == node.ID {
			return a, nil
		}
	}
	return changeover.NodeAction{}, fmt.Errorf("START plans nothing at node %s now: it already holds the new style's "+
		"part, it already holds an empty bin the new style can use, or neither style changes it. Skip it", node.Name)
}

// replanInputs is what START's plan for an open changeover is built from: its
// two styles' claims, their tool change and the process's nodes
// (replanInputsOf), and what one reading of the line makes of them (readLine):
// the diffs through START's diff passes, and which side of each A/B line runs.
type replanInputs struct {
	fromClaims, toClaims []processes.NodeClaim
	tooling              toolingChangeover
	nodes                []processes.Node
	diffs                []ChangeoverNodeDiff
	pulls                map[string]bool
}

// replanInputsOf reads co's replanInputs but for the line (readLine), so a
// caller that decides from what stands there takes the line's locks first
// (lockedLines).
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
	in.tooling = planToolingChangeover(in.fromClaims, toClaims)
	if in.nodes, err = e.db.ListProcessNodesByProcess(co.ProcessID); err != nil {
		return nil, err
	}
	return in, nil
}

// lockedLines is the cells START's plan is decided under (startLockedLines).
func (in *replanInputs) lockedLines() []string { return startLockedLines(in.fromClaims, in.toClaims) }

// readLine reads what stands on process processID's line, once, into in: the
// diffs and which sides pull come from the same reading of the seats
// (nodeStateAt), so what is left out and what is ordered cannot disagree.
func (e *Engine) readLine(processID int64, in *replanInputs) error {
	state := e.nodeStateAt(processID)
	diffs, err := e.applyChangeoverDiffPostProcessorsAt(state, DiffStyleClaims(in.fromClaims, in.toClaims))
	if err != nil {
		return err
	}
	in.diffs, in.pulls = diffs, pullsOf(in.fromClaims, state)
	return nil
}

// replanOf is START's whole plan for the open changeover co from its inputs and
// the line as it stands (readLine): the tool change as PreviewChangeoverPlan
// reads it (toolingWithCarryOuts), built by BuildChangeoverPlan with the tool
// change's facts of the two styles. Retry takes one node's action from it, and
// the changeover's one point its clear waiting positions' (planClearPositions).
// Its refusal names no button: a waiting position's note shows it too.
func (e *Engine) replanOf(co *processes.Changeover, in *replanInputs) (changeover.Plan, error) {
	if err := e.readLine(co.ProcessID, in); err != nil {
		return changeover.Plan{}, err
	}
	tooling := e.toolingWithCarryOuts(in.tooling, in.fromClaims, in.toClaims, in.nodes)
	return BuildChangeoverPlan(in.diffs, in.nodes, e.cfg.AutoConfirm(), in.pulls,
		tooling, e.changeoverPlaces(in.fromClaims, in.toClaims)), nil
}

// SwitchNodeToTarget is the operator's Switch on one node: it points the
// node's runtime at the process's target style's claim and, with a changeover
// open, marks the node's task switched and pokes the cutover. A drop's task,
// which has no target claim, is marked line_cleared instead. A fanned-out press
// position resolves its claim through the parent its task was planned from
// (changeoverToClaim). With the changeover being cancelled it is refused,
// writing nothing: the cancel keeps the position on the running style
// (errSwitchWhileCancelling). It decides under the position's line, as the
// makers of its orders do (Retry, a held leg's delivery, the changeover's one
// point), and is refused where one of them made it an order while this waited.
// PIN: TestSwitchNodeToTarget_RefusedWhileTheChangeoverIsBeingCancelled, TestSkip_AndARetryLeaveNoOrderAtASkippedPosition
func (e *Engine) SwitchNodeToTarget(processID, nodeID int64) error {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil {
		return err
	}
	if node.ProcessID != processID {
		return fmt.Errorf("node does not belong to process")
	}
	_, asked, err := e.openTaskAt(processID, nodeID)
	if err != nil {
		return err
	}
	defer e.lockCells([]string{node.CoreNodeName})()
	changeover, nodeTask, err := e.openTaskAt(processID, nodeID)
	if err != nil {
		return err
	}
	if id := legMadeSince(asked, nodeTask); id != 0 {
		return fmt.Errorf("order %d was made for node %s meanwhile: nothing was skipped", id, node.Name)
	}
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return err
	}
	if process.TargetStyleID == nil {
		return fmt.Errorf("process has no target style")
	}

	// A drop has no to-claim (the new style does not use the position), so
	// it is checked before the claim lookup: its task is stamped line_cleared
	// (terminal for a drop, IsNodeTaskStateTerminal) without touching the
	// runtime.
	if changeover != nil && changeover.State == domain.ChangeoverCancelling {
		return errSwitchWhileCancelling
	}
	if nodeTask != nil && nodeTask.Situation == "drop" {
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskLineCleared); err != nil {
			log.Printf("switch_node: update drop task state for task %d: %v", nodeTask.ID, err)
		}
		e.pokeCutover(processID)
		return nil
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

	if nodeTask != nil {
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskSwitched); err != nil {
			log.Printf("switch_node: update node task state for task %d: %v", nodeTask.ID, err)
		}
	}
	if changeover != nil {
		e.pokeCutover(processID)
	}
	return nil
}

// openTaskAt is processID's open changeover and its task at nodeID: nil for no
// changeover open, and a nil task for a position it has none at.
func (e *Engine) openTaskAt(processID, nodeID int64) (*processes.Changeover, *processes.NodeTask, error) {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return changeover, nil, nil
	}
	return changeover, task, err
}

// legMadeSince is an order the position's task names now and did not when it
// read was, 0 for none.
func legMadeSince(was, now *processes.NodeTask) int64 {
	if now == nil {
		return 0
	}
	var before []int64
	if was != nil {
		before = linkedOrderIDs([]processes.NodeTask{*was})
	}
	for _, id := range linkedOrderIDs([]processes.NodeTask{*now}) {
		if !slices.Contains(before, id) {
			return id
		}
	}
	return 0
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
