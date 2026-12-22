package engine

import (
	"errors"
	"log"
	"slices"

	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// changeover_point.go — an open changeover's one decision point. A changing
// position waits (domain.NodeTaskWaiting) while an order of the style leaving
// still works its cell, and is planned once none does: decided here, from the
// rows, wherever something that can clear a position has happened (CONFIRM,
// an order's end, an order stamped departed, boot), and on the minute pass for
// an end no event followed (sweepChangeovers), never on a message's arrival as
// such.

// changeoverPoint decides process processID's open changeover, if one is open
// (one statement when none is): changeoverPointFor.
func (e *Engine) changeoverPoint(processID int64) {
	co, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil || co == nil {
		return
	}
	e.changeoverPointFor(co)
}

// changeoverPointFor decides the open changeover co by its row: an active one
// plans its waiting positions nothing old works (planClearPositions, from the
// line as it stands); a cancelling one finishes its cancel once none of its
// own orders works the cell (finishCancelIfClear).
func (e *Engine) changeoverPointFor(co *processes.Changeover) {
	switch co.State {
	case domain.ChangeoverActive:
		e.planClearPositions(co, nil)
	case domain.ChangeoverCancelling:
		e.finishCancelIfClear(co)
	}
}

// finishCancelIfClear runs the cancelling changeover co's writes
// (cancelChangeoverWrites) once no live order of its own origin works the cell
// (orderWorksTheCell) at a position it changes (changingNodesOf), and tells
// the stations. An order of another flow, or its own at a position it does not
// change, is not waited for: those positions keep running. Two reads, its
// episode and the process's live orders, and its tasks when one of them is its
// own.
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow, TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
func (e *Engine) finishCancelIfClear(co *processes.Changeover) {
	live, err := e.db.ListActiveOrdersByProcessStrict(co.ProcessID)
	if err != nil {
		log.Printf("changeover %d: read the process's live orders: %v", co.ID, err)
		return
	}
	o, err := e.ownAtWork(co, live)
	if err != nil {
		log.Printf("changeover %d: read its tasks: %v", co.ID, err)
		return
	}
	if o != nil {
		log.Printf("changeover %d: being cancelled; its order %s (%s) is still in process", co.ID, o.UUID, o.Status)
		return
	}
	err = e.cancelChangeoverWrites(co.ProcessID, co.ID)
	if errors.Is(err, errNotTheOpenChangeover) {
		return
	}
	if err != nil {
		log.Printf("changeover %d: none of its own robots works the cell; the cancel could not be recorded: %v", co.ID, err)
		return
	}
	e.Events.Emit(Event{Type: EventChangeoverChanged, Payload: ChangeoverChangedEvent{ProcessID: co.ProcessID,
		Action: "cancelled"}})
}

// ownAtWork is the first of live, orders of co's process, that is of co's own
// origin and works the cell (orderWorksTheCell) at a position co changes
// (changingNodesOf, read once one of them is its own), nil for none.
func (e *Engine) ownAtWork(co *processes.Changeover, live []domain.Order) (*domain.Order, error) {
	own := e.changeoverOrigin(co.ID).ID
	var changing map[int64]bool
	var err error
	for i := range live {
		o := &live[i]
		if own == "" || o.OriginID != own || o.ProcessNodeID == nil || !orderWorksTheCell(o) {
			continue
		}
		if changing == nil {
			if changing, err = e.changingNodesOf(co.ID); err != nil {
				return nil, err
			}
		}
		if changing[*o.ProcessNodeID] {
			return o, nil
		}
	}
	return nil, nil
}

// planClearPositions plans each waiting position of the active changeover co
// that no live order of the leaving style works (clearTasks), under START's
// cells: one plan (confirmed, START's own, at CONFIRM; later the line as it
// stands, by Retry's planner replanOf, which reads CONFIRM's own writes and so
// may plan otherwise than START would have), each clear task claimed once
// (ClaimWaitingNodeTask: racing call points plan it once, and a changeover no
// longer active plans none), the claimed tasks' actions applied through
// START's applier. A claimed task the plan has nothing for, or holds for a
// Sequential partner, stays swap_required, where Skip, REQUEST and the
// partner's delivery find it. Nothing waiting: one statement.
// PIN: TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell, TestChangeoverStart_CoresAnswerToTheActPlansNothing
// PIN: TestKeepStagedOneOwner_PreviewIsStart
func (e *Engine) planClearPositions(co *processes.Changeover, confirmed *changeover.Plan) {
	if len(e.waitingTasks(co.ID)) == 0 {
		return
	}
	in, err := e.replanInputsOf(co)
	if err != nil {
		log.Printf("changeover %d: plan the waiting positions: %v", co.ID, err)
		return
	}
	defer e.lockCells(in.lockedLines())()
	now, err := e.db.GetProcessChangeoverByID(co.ID)
	if err != nil || now == nil || now.State != domain.ChangeoverActive {
		return
	}
	live, err := e.db.ListActiveOrdersByProcessStrict(now.ProcessID)
	if err != nil {
		log.Printf("changeover %d: read the process's live orders: %v", co.ID, err)
		return
	}
	clear := e.clearTasks(now, in, e.waitingTasks(co.ID), live)
	if len(clear) == 0 {
		return
	}
	plan, err := changeover.Plan{}, error(nil)
	if confirmed != nil {
		plan = *confirmed
	} else if plan, err = e.replanOf(in); err != nil {
		e.noteWaiting(clear, err.Error())
		return
	}
	var mine changeover.Plan
	for _, a := range plan.Actions {
		t := clear[a.NodeID]
		if t == nil {
			continue
		}
		if ok, err := e.db.ClaimWaitingNodeTask(t.ID); err != nil || !ok {
			if err != nil {
				log.Printf("changeover %d: claim node %s: %v", co.ID, t.NodeName, err)
			}
			continue
		}
		delete(clear, a.NodeID)
		mine.Actions = append(mine.Actions, a)
	}
	for _, t := range clear {
		// The plan has nothing for it: claimed as a position still to order.
		if _, err := e.db.ClaimWaitingNodeTask(t.ID); err != nil {
			log.Printf("changeover %d: claim node %s: %v", co.ID, t.NodeName, err)
		}
	}
	e.applyChangeoverPlan(now, mine)
	// A spot of a line just planned was held until its orders were out
	// (changeoverHoldsSpot).
	for _, ch := range changeoverSpots(in.fromClaims, in.toClaims, in.nodes) {
		if slices.ContainsFunc(mine.Actions, func(a changeover.NodeAction) bool { return ch.keptAt(a.CoreNodeName) }) {
			e.keepSpotsAt(ch.spot)
		}
	}
}

// clearTasks is the waiting tasks of co that no live order of another origin
// than co's own works at one of the task's positions: its node, and every
// position of a leaving or entering claim that names the node
// (NodeClaim.Positions, so a pair's two sides and a press's back count
// together). Works is the line's own read (worksTheCell, the REQUEST gate's),
// under each claim at the order's node: a carrier coming to another of its
// positions, a keep-staged refill to the spot, brings the line no bin. The
// changeover's own orders are left out: the planner's Sequential hold orders
// those (pullingSideHeld).
func (e *Engine) clearTasks(co *processes.Changeover, in *replanInputs, waiting map[int64]*processes.NodeTask,
	live []domain.Order) map[int64]*processes.NodeTask {
	own := e.changeoverOrigin(co.ID).ID
	nodeName := make(map[int64]string, len(in.nodes))
	for _, n := range in.nodes {
		nodeName[n.ID] = n.CoreNodeName
	}
	working := map[string]bool{}
	for i := range live {
		o := &live[i]
		if o.ProcessNodeID == nil || (own != "" && o.OriginID == own) {
			continue
		}
		if name := nodeName[*o.ProcessNodeID]; in.worksTheLine(o, name) {
			working[name] = true
		}
	}
	clear := map[int64]*processes.NodeTask{}
	for nodeID, t := range waiting {
		if !slices.ContainsFunc(in.positionsOf(nodeName[nodeID]), func(n string) bool { return working[n] }) {
			clear[nodeID] = t
		}
	}
	return clear
}

// worksTheLine is worksTheCell for o at node under every leaving and entering
// claim there (orderWorksTheCell where neither style claims the node).
func (in *replanInputs) worksTheLine(o *domain.Order, node string) bool {
	works := orderWorksTheCell(o)
	for _, claims := range [][]processes.NodeClaim{in.fromClaims, in.toClaims} {
		for i := range claims {
			if claims[i].CoreNodeName == node {
				works = works && worksTheCell(o, &claims[i])
			}
		}
	}
	return works
}

// positionsOf is node and every position of a leaving or entering claim whose
// positions name it.
func (in *replanInputs) positionsOf(node string) []string {
	out := []string{node}
	for _, claims := range [][]processes.NodeClaim{in.fromClaims, in.toClaims} {
		for i := range claims {
			if p := claims[i].Positions(); slices.Contains(p, node) {
				out = append(out, p...)
			}
		}
	}
	return out
}

// changingNodesOf is the process nodes changeover coID changes: every task's
// node but an unchanged position's.
func (e *Engine) changingNodesOf(coID int64) (map[int64]bool, error) {
	tasks, err := e.db.ListChangeoverNodeTasks(coID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(tasks))
	for _, t := range tasks {
		if t.Situation != string(SituationUnchanged) {
			out[t.ProcessNodeID] = true
		}
	}
	return out, nil
}
