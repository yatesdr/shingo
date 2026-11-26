package engine

import (
	"database/sql"
	"errors"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// restoreChangeoverState runs on engine startup after wireEventHandlers.
// It reconciles changeover node task states against order statuses for any
// active changeover that was in progress when Edge last shut down.
//
// Timing: StartupReconcile (order status sync with Core) runs asynchronously.
// This function runs synchronously during startup and does a best-effort
// catch-up for orders that already completed. Orders that haven't synced yet
// will be caught later by the normal wiring when the async sync completes.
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
		// operator's CUTOVER.
		if process.ActiveStyleID == nil || *process.ActiveStyleID != changeover.ToStyleID {
			continue
		}
		if _, err := e.completeCutover(process.ID, changeover.ID, triggeredRestore, CutoverGated); err != nil {
			log.Printf("changeover restore: process %d changeover %d flipped but not finalized: %v", process.ID, changeover.ID, err)
		}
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

	// The new cart's order (NextMaterialOrderID). staging_requested is the
	// state START leaves a node in with its legs out (planSwapAction,
	// planAddAction, the tooling decorator), so its ending reads as START
	// means it (startLegEnded): confirmed, the claim advances and the node is
	// released, as applyChangeoverRelease does live. Pin:
	// TestRestore_AnEndedStartLegReadsAsStartMeansIt.
	if task.NextMaterialOrderID != nil {
		if order, err := e.db.GetOrder(*task.NextMaterialOrderID); err == nil {
			if orders.IsTerminal(order.Status) {
				switch task.State {
				case domain.NodeTaskStagingRequested:
					if order.Status == orders.StatusConfirmed {
						e.restoreClaimAdvance(task, toStyleID, coreNodeName)
					}
					next := startLegEnded(order.Status, domain.NodeTaskReleased)
					if err := e.db.UpdateChangeoverNodeTaskState(task.ID, next); err != nil {
						log.Printf("changeover: update node task %d to %s: %v", task.ID, next, err)
					}
					advanced = true
				case domain.NodeTaskReleaseRequested:
					if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskReleased); err != nil {
						log.Printf("changeover: update node task %d to released: %v", task.ID, err)
					}
					advanced = true
				}
			}
		}
	}

	// The old cart's order (OldMaterialReleaseOrderID) at empty_requested: the
	// state START leaves a drop marked for a tool change in (planDropAction),
	// read the same way: done, the line is clear.
	if task.OldMaterialReleaseOrderID != nil {
		if order, err := e.db.GetOrder(*task.OldMaterialReleaseOrderID); err == nil {
			if orders.IsTerminal(order.Status) && task.State == domain.NodeTaskEmptyRequested {
				next := startLegEnded(order.Status, domain.NodeTaskLineCleared)
				if err := e.db.UpdateChangeoverNodeTaskState(task.ID, next); err != nil {
					log.Printf("changeover: update node task %d to %s: %v", task.ID, next, err)
				}
				advanced = true
			}
		}
	}

	return advanced
}

// startLegEnded is the state a node task takes when a leg START made ended
// while the Edge was down: done when the leg ran (confirmed) or Core found it
// unneeded (skipped, as HandleSkipped reads it); error, for Retry or Skip, when
// it failed or was cancelled.
func startLegEnded(status protocol.Status, done domain.NodeTaskState) domain.NodeTaskState {
	if status == orders.StatusFailed || status == orders.StatusCancelled {
		return domain.NodeTaskError
	}
	return done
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
	// A BOUND CARRIER KEEPS ITS COUNT. The leg reached its end while Edge was
	// down, which is precisely the case where the bin was delivered and its
	// count seeded, so zeroing here destroys a measurement of something
	// physically standing at the node. Advance the claim; leave the number
	// alone. The claim-only statement is what leaves it alone (DESIGN-H §9.1).
	if err := sink.SetClaim(task.ProcessNodeID, &claimID); err != nil {
		log.Printf("changeover: set runtime for node %d: %v", task.ProcessNodeID, err)
	}
}
