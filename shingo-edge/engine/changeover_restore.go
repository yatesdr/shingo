package engine

import (
	"database/sql"
	"errors"
	"log"

	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// restoreChangeoverState runs at startup after wireEventHandlers: it
// reconciles the open changeover's task states against its orders' statuses,
// then looks at it as an ack its act is owed to does (actAskedAgain): an act
// still unsent is held for its answer, and otherwise a waiting position nothing
// old works is planned, a cancelling changeover nothing of its own works is
// cancelled, and one still waiting on an order has its act asked again.
// StartupReconcile, Core's status sync, runs async: this catches up the orders
// already ended, and the wiring catches the rest as the sync lands.
// PIN: TestChangeoverStart_AcrossARestartAPositionIsPlannedOnceClear
func (e *Engine) restoreChangeoverState() {
	processes, err := e.db.ListProcesses()
	if err != nil {
		return
	}
	for _, process := range processes {
		changeover, err := e.db.GetActiveProcessChangeover(process.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // no active changeover
		}
		if err != nil {
			// Real DB error (not "no active changeover"): still skip this process,
			// but log it — startup has no retry, so a masked error here can
			// silently leave an in-progress changeover un-reconciled after a restart.
			log.Printf("changeover restore: get active changeover for process %d: %v", process.ID, err)
			continue
		}
		tasks, err := e.db.ListChangeoverNodeTasks(changeover.ID)
		if err != nil {
			continue
		}

		restored := 0
		for i := range tasks {
			if tasks[i].Situation == "unchanged" {
				continue
			}
			if e.reconcileNodeTask(&tasks[i], changeover.ToStyleID) {
				restored++
			}
		}
		if restored > 0 {
			log.Printf("changeover restore: reconciled %d node tasks for process %d changeover %d",
				restored, process.ID, changeover.ID)
		}

		// A process already flipped to the changeover's target crashed between the
		// door's flip and its finalize. The monitor starts after this restore
		// (Start: restoreChangeoverState, then startCatidMonitor), so nothing would
		// poke it: call the door, gated. A red gate leaves the row open for the
		// operator's CUTOVER, and its positions to the one point.
		if process.ActiveStyleID != nil && *process.ActiveStyleID == changeover.ToStyleID {
			_, err := e.completeCutover(process.ID, changeover.ID, triggeredRestore, CutoverGated)
			if err == nil {
				continue
			}
			log.Printf("changeover restore: process %d changeover %d flipped but not finalized: %v", process.ID, changeover.ID, err)
		}
		e.actAskedAgain(changeover.ID)
	}
}

// reconcileNodeTask checks linked orders for a changeover node task and
// advances the node task state if orders completed while Edge was down.
// Returns true if any state advancement was made.
func (e *Engine) reconcileNodeTask(task *processes.NodeTask, toStyleID int64) bool {
	advanced := false

	// Resolve CoreNodeName from process node for claim lookups.
	coreNodeName := ""
	if node, err := e.db.GetProcessNode(task.ProcessNodeID); err == nil {
		coreNodeName = node.CoreNodeName
	}

	// The new cart's order at staging_requested, the state START leaves a node
	// in with its legs out (planSwapAction, planAddAction, planClearingAction),
	// ends as START means it (endStartLeg): confirmed, the claim advances and
	// the node is released, as applyChangeoverRelease does live.
	// PIN: TestRestore_AnEndedStartLegReadsAsStartMeansIt
	if task.NextMaterialOrderID != nil && task.State == domain.NodeTaskStagingRequested {
		if order, err := e.db.GetOrder(*task.NextMaterialOrderID); err == nil && orders.IsTerminal(order.Status) {
			if order.Status == orders.StatusConfirmed {
				e.restoreClaimAdvance(task, toStyleID, coreNodeName)
			}
			e.endStartLeg(task, order, domain.NodeTaskReleased)
			advanced = true
		}
	}

	// The old cart's order (OldMaterialReleaseOrderID) at empty_requested: the
	// state START leaves a drop marked for a tool change in (planDropAction),
	// read the same way: done, the line is clear.
	if task.OldMaterialReleaseOrderID != nil {
		if order, err := e.db.GetOrder(*task.OldMaterialReleaseOrderID); err == nil {
			if orders.IsTerminal(order.Status) && task.State == domain.NodeTaskEmptyRequested {
				e.endStartLeg(task, order, domain.NodeTaskLineCleared)
				advanced = true
			}
		}
	}

	return advanced
}

// endStartLeg writes the state a node task takes when a leg START made ended
// while the Edge was down: done when the leg ran (confirmed) or Core found it
// unneeded (skipped, as HandleSkipped reads it); error, with why, for Retry or
// Skip, when it failed or was cancelled.
func (e *Engine) endStartLeg(task *processes.NodeTask, leg *storeorders.Order, done domain.NodeTaskState) {
	ended := leg.Status == orders.StatusFailed || leg.Status == orders.StatusCancelled
	next := done
	if ended {
		next = domain.NodeTaskError
	}
	if err := e.db.UpdateChangeoverNodeTaskState(task.ID, next); err != nil {
		log.Printf("changeover: update node task %d to %s: %v", task.ID, next, err)
	}
	if !ended {
		return
	}
	if err := e.db.SetChangeoverNodeTaskSkipNote(task.ID, e.orderEndNote(leg.ID, leg.Status)); err != nil {
		log.Printf("changeover: the reason on node task %d: %v", task.ID, err)
	}
}

// restoreClaimAdvance points the node at the incoming style's claim, as a
// release does live (advanceClaimOnRelease): the new cart's leg ran.
func (e *Engine) restoreClaimAdvance(task *processes.NodeTask, toStyleID int64, coreNodeName string) {
	if toStyleID <= 0 || coreNodeName == "" {
		return
	}
	toClaim, err := e.db.GetStyleNodeClaimByNode(toStyleID, coreNodeName)
	if err != nil {
		return
	}
	claimID := toClaim.ID
	sink := e.deltaSink()
	if sink == nil {
		return
	}
	// A bound carrier keeps its count: the leg ended while the Edge was down,
	// so the bin was delivered and its count seeded, a measurement of what
	// stands at the node. The claim-only statement leaves it alone.
	// PIN: TestPinH_ClaimAdvanceStatementWritesNoCount
	if err := sink.SetClaim(task.ProcessNodeID, &claimID); err != nil {
		log.Printf("changeover: set runtime for node %d: %v", task.ProcessNodeID, err)
	}
}
