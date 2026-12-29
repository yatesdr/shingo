// operator_changeover_cancel.go — cancel an active changeover, with an
// optional redirect to a different target style.

package engine

import (
	"database/sql"
	"errors"
	"log"
	"sync"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

func (e *Engine) CancelProcessChangeover(processID int64) error {
	return e.cancelProcessChangeoverInternal(processID, nil)
}

// CancelProcessChangeoverRedirect cancels the active changeover and immediately
// starts a new one to a different target style. If nextStyleID is nil, behaves
// identically to CancelProcessChangeover (plain revert).
func (e *Engine) CancelProcessChangeoverRedirect(processID int64, nextStyleID *int64) error {
	return e.cancelProcessChangeoverInternal(processID, nextStyleID)
}

// cancelProcessChangeoverInternal runs under the door's mutex up to a
// redirect's start (which takes it itself): a Cancel and a completion never
// interleave, so the style and the row agree — a Cancel arriving while the
// door flips waits and then finds nothing open, and a door arriving mid-cancel
// finds the row ended (TestCancel_InsideTheDoorsFlipWaitsForTheDoor). The
// door's rank (lockorder.Cutover) is outer to the cells' locks the cancel
// takes, and nothing here calls the door.
func (e *Engine) cancelProcessChangeoverInternal(processID int64, nextStyleID *int64) error {
	e.cutoverMu.Lock()
	unlockDoor := sync.OnceFunc(e.cutoverMu.Unlock)
	defer unlockDoor()
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		return err
	}

	// The keep-staged spots, put back for the style that stays, decided with
	// the styles reversed: the cancel sends back a spare the staying style does
	// not want and orders nothing for the spot; the keeper refills it for the
	// staying claim at its next decision point once the changeover is gone
	// (keptFor), the landing of a flown return among them.
	origin := e.changeoverOrigin(changeover.ID)
	spots := e.cancelledChangeoverSpots(processID, changeover)
	// Under the spots' cell locks from the abort to the reconcile: the target
	// style clears in between, and a request on those lines may run from then.
	// Released before a redirect, whose start takes them; on every return the
	// cancel drops the keeper's marks on its spots (letGoDecided), or the passes
	// its aborts turned away would order the staying claim's refill at once.
	unlock := e.lockCells(spotLines(spots))
	locked := true
	release := func() {
		if locked {
			locked = false
			e.letGoDecided("cancel", processID, spots, unlock)
		}
	}
	defer release()

	// The tasks are cancelled before any order is. An order cancel with no
	// versioned word of Core's runs the completion cascade here, under the
	// cells' locks, where an open task reads to the orphan handler as one order
	// cancelled and its confirm waits on a lock this goroutine holds; an order
	// on Core's word asks Core, and its completion finds the task cancelled.
	// PIN: TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks
	nodeTasks, _ := e.db.ListChangeoverNodeTasks(changeover.ID)
	for _, task := range nodeTasks {
		if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskCancelled); err != nil {
			log.Printf("changeover: update node task %d state to cancelled: %v", task.ID, err)
		}
	}
	live, aborted := e.abortSpotOrdersNotFlown(spots)
	e.abortCarriersComingBehindFronts(nodeTasks)

	// Abort the orders this changeover created, each task's supply and evac
	// legs (taskLeftOnStaging); other flows' orders on the same nodes are not
	// the cancel's. It collects the line's bin an aborted leg left parked on its
	// way out and the incoming bin its stage left waiting for it; a keep-staged
	// spot is the spots' own business, decided below.
	var parks []parkedBin
	for _, task := range nodeTasks {
		parks = append(parks, withoutSpots(e.taskLeftOnStaging(task), spots)...)
	}

	// Clear each affected node's runtime order refs and re-seat its active bin
	// against Core's bin-at-node: the abort may have moved the old bin, or an
	// operator swapped material, and a stale pointer keeps consume ticks
	// draining a bin that left the slot.
	// PIN: TestRegression_ChangeoverCancelReconcilesActiveBinFromPhysical
	for _, task := range nodeTasks {
		runtime, err := e.db.GetProcessNodeRuntime(task.ProcessNodeID)
		if err != nil || runtime == nil {
			continue
		}
		if err := e.db.ClearProcessNodeRuntimeOrders(task.ProcessNodeID); err != nil {
			log.Printf("changeover: update runtime orders for node %d: %v", task.ProcessNodeID, err)
		}
		e.reconcileActiveBinAfterCancel(task.ProcessNodeID)
	}

	if err := e.db.UpdateProcessChangeoverStateWithTrigger(changeover.ID, domain.ChangeoverCancelled, "", ""); err != nil {
		return err
	}
	// The episode ends CANCELLED, not complete. They are different outcomes and
	// merging them would hide every abandoned changeover behind the successful
	// ones. Cancel-and-redirect then inserts a fresh changeover row, which
	// correctly opens a NEW episode rather than continuing this one.
	e.closeChangeoverEpisode(changeover.ID, protocol.CloseReasonCancelled, protocol.ClosedByNotification)
	if err := e.db.SetTargetStyle(processID, nil); err != nil {
		return err
	}
	// A swapped node whose incoming cart landed points at the to-claim; the
	// style stays, so the pointers go back to it (the flip's pointer verb).
	if proc, err := e.db.GetProcess(processID); err == nil && proc != nil {
		if err := e.pointProcessAtStyle(processID, proc.ActiveStyleID); err != nil {
			log.Printf("changeover cancel: point process %d's nodes at its style: %v", processID, err)
		}
	}

	// A redirect starts the next changeover at once, and its start decides
	// every spot itself (the style being reverted to is not staying), so it
	// reads the parks alone; a plain cancel's parks ride the spots' read.
	var parkRows map[string]protocol.NodeBinsRow
	if nextStyleID == nil || *nextStyleID == 0 {
		var reads map[string]spotRead
		reads, parkRows = e.readSpotsAnd(spots, parkNames(parks))
		reads = readsLessLeaving(reads, live, spots, aborted)
		e.applyChangeoverSpots(spotReturns(spots, reads), reads, origin)
	} else {
		_, parkRows = e.readSpotsAnd(nil, parkNames(parks))
	}
	release()
	// After the spots' locks are let go: a park is decided under its own line's
	// lock, which the spots may already have held.
	e.finishParkedTrips(parks, parkRows, origin)
	unlockDoor()

	if nextStyleID != nil && *nextStyleID != 0 {
		_, err := e.StartProcessChangeover(processID, *nextStyleID,
			"changeover-redirect", "redirected from cancelled changeover")
		return err
	}

	return nil
}

// reconcileActiveBinAfterCancel re-seats a node after a changeover cancel or a
// plain abort, so a stale pointer (an evac whose bin left unseen, an
// operator's material swap) cannot keep absorbing ticks. It asks Core about
// the node with what the seat holds (seatSawOf): the seat repair when Core
// answers it and the seat may need it (cancelAsksSeatRepair), else the reseat
// (an older Core). Nothing waits: the answer applies by its kind
// (applySeatRepair, applyReseat). Core answering neither, an ask already out,
// a refusal or no answer leaves the seat as it is. Errors are logged: a
// reconcile failure must not block the cancel.
// PIN: TestRegression_ChangeoverCancelReconcilesActiveBinFromPhysical, TestCancelReconcile_RecordsTheReboundCarriersIdentity, TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw, TestCancelReconcile_AsksTheSeatRepairOfACoreThatAnswersIt
// PIN: TestSeatRepair_ARepairThatCannotHealIsAskedOnce
func (e *Engine) reconcileActiveBinAfterCancel(processNodeID int64) {
	node, err := e.db.GetProcessNode(processNodeID)
	if err != nil || node == nil {
		return
	}
	repair := e.CoreAnswers(protocol.AskSeatRepair)
	if !repair && !e.CoreAnswers(protocol.AskReseat) {
		log.Printf("changeover cancel: active-bin reconcile skipped for node %s (Core does not answer %s)",
			node.Name, protocol.AskReseat)
		return
	}
	rt, err := e.db.GetProcessNodeRuntime(processNodeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("changeover cancel: active-bin reconcile skipped for node %s: read the seat: %v", node.Name, err)
		return
	}
	seat := &seatAsk{nodeID: node.ID, node: node.CoreNodeName, saw: seatSawOf(rt)}
	if repair {
		if !e.cancelAsksSeatRepair(seat) {
			return
		}
		_, err = e.ask(protocol.AskSeatRepair, protocol.SeatRepairRequest{Node: seat.node, Saw: seat.saw}, 0, nil, seat)
	} else {
		_, err = e.ask(protocol.AskReseat, protocol.ReseatRequest{Node: seat.node}, 0, nil, seat)
	}
	if err != nil && !errors.Is(err, ErrAskPending) {
		log.Printf("changeover cancel: active-bin reconcile skipped for node %s: %v", node.Name, err)
	}
}

// applyReseat is the reseat answer's applier: with no carrier at the node, the
// cart the held ask saw left (carrierLeftAsSeen: pointer, count and identity
// through the one verb, only while the seat still holds what the ask saw). A
// carrier there was bound by its landing, which reached this Edge ahead of the
// answer, so a landed answer changes nothing; a refusal, or an answer for an
// ask this Edge does not hold (seat nil), leaves every seat as it is.
// PIN: TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw
func applyReseat(e *Engine, a *protocol.EdgeAnswer, seat *seatAsk) {
	r, err := askInto[protocol.ReseatAnswer](a)
	if err != nil {
		log.Printf("changeover cancel: reseat refused: %v — the seat is left as it is", err)
		return
	}
	if r.Landed || seat == nil {
		return
	}
	if err := e.carrierLeftAsSeen(seat.nodeID, seat.node, seat.saw, 0, stationlog.WordReseat); err != nil {
		log.Printf("changeover cancel: clear active bin for node %s: %v", seat.node, err)
	}
}

// abortCarriersComingBehindFronts aborts, on each press the cancelled
// changeover's tasks name, the plain orders not yet flown that bring a carrier
// to a position behind its front (comingToAnotherPosition; a keep-staged spot's
// are abortSpotOrdersNotFlown's). A follow-on the changeover's index lift made
// (Robot 3) brings the incoming style's carrier, and the style that stays is
// primed by its next REQUEST. One already moving is left to land, as START
// leaves a moving prime; Core holds it while the position is occupied.
func (e *Engine) abortCarriersComingBehindFronts(tasks []processes.NodeTask) {
	seen := map[int64]bool{}
	for _, task := range tasks {
		if seen[task.ProcessNodeID] {
			continue
		}
		seen[task.ProcessNodeID] = true
		var claims []*processes.NodeClaim
		for _, id := range []*int64{task.FromClaimID, task.ToClaimID} {
			if id == nil {
				continue
			}
			if c, err := e.db.GetStyleNodeClaim(*id); err == nil && c != nil && c.WorksSecondPosition() {
				claims = append(claims, c)
			}
		}
		if len(claims) == 0 {
			continue
		}
		rows, err := e.db.ListActiveOrdersByProcessNode(task.ProcessNodeID)
		if err != nil {
			log.Printf("changeover cancel: list orders on node %d: %v", task.ProcessNodeID, err)
			continue
		}
		for i := range rows {
			o := &rows[i]
			if protocol.ChangeoverStartActionFor(o.Status) != protocol.ChangeoverStartCancel {
				continue
			}
			for _, c := range claims {
				if comingToAnotherPosition(o, c) && !isSpotRefill(o, c) {
					if err := e.orderMgr.AskCancel(o.ID, ordermgr.CancelAsk{By: domain.CancelByDecided,
						Reason: "changeover cancelled: the carrier coming to " + o.DeliveryNode + " was for the incoming style"}); err != nil {
						log.Printf("changeover cancel: abort order %d to %s: %v", o.ID, o.DeliveryNode, err)
					}
					break
				}
			}
		}
	}
}
