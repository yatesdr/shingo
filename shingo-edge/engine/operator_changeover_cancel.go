// operator_changeover_cancel.go — a changeover's CANCEL, through Core's act
// as START's (changeover_core_act.go).

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// CancelProcessChangeover is CANCEL with the operator's word already given
// (CancelChangeover, confirmed): the sim's operator, and the callers that are
// no person at the confirm.
func (e *Engine) CancelProcessChangeover(processID int64) error {
	return e.CancelChangeover(processID, true)
}

// CancelChangeover is CANCEL (SHAPE section 7): Core's act on the
// changeover's own orders (its episode's origin, OnlyOrigin) still the
// process's at the nodes START named (changeoverAskOfOpen); another flow's
// order there is left to run. Unconfirmed, it asks Core's look and returns
// START's *ChangeoverConfirm when a robot would be sent home with a bin. Then
// it queues the act alone and waits up to AskWait: the Edge's writes apply on
// Core's answer, whenever it comes (applyChangeoverAct), so a refusal, or no
// answer, leaves the changeover open and changed nothing. The Edge cancels no
// order itself.
// PIN: TestChangeoverCancel_ThroughCoresAct, TestChangeoverCancel_AppliesOnCoresAnswer
func (e *Engine) CancelChangeover(processID int64, confirmed bool) error {
	letGo, err := e.holdStartAsk(processID, "cancel")
	if err != nil {
		return err
	}
	defer letGo()
	co, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		return err
	}
	if err := e.refuseWithoutCoresAct(cancelDoor); err != nil {
		return err
	}
	if e.cancelOut(co.ID) {
		return ErrCancelAwaitsCore
	}
	ask, err := e.changeoverAskOfOpen(co)
	if err != nil {
		return err
	}
	ask.OnlyOrigin = true
	if !confirmed {
		look, err := e.askChangeoverLook(cancelDoor, ask)
		if err != nil {
			return err
		}
		if c := changeoverConfirmFor(look); c != nil {
			return c
		}
	}
	act, err := e.openAsk(protocol.AskChangeoverAct, ask, nil, nil)
	if err == nil {
		e.logFn("changeover %d: CANCEL asks Core to act on its orders still coming to %s", co.ID,
			strings.Join(ask.Nodes, ", "))
		if _, err = e.db.EnqueueOutbox(act.data, protocol.SubjectEdgeAsk); err != nil {
			act.forget()
		}
	}
	if err != nil {
		return fmt.Errorf("cannot cancel changeover — Core's act could not be queued (%w); try again", err)
	}
	a, waited := act.await(AskWait)
	letGo()
	return e.cancelOnAnswer(co, a, waited)
}

// ErrCancelAwaitsCore is a CANCEL whose act Core has not answered: sent, and
// the changeover is cancelled on the Edge when the answer comes
// (applyChangeoverAct). A second CANCEL meanwhile is answered with it too,
// sending nothing. The station shows it as a notice, not a refusal.
var ErrCancelAwaitsCore = errors.New("Cancel sent — Core has not answered yet; the changeover is cancelled when it does")

// cancelOnAnswer is CANCEL after its wait, the process let go: cancelled when
// Core's answer was applied (applyChangeoverAct); otherwise no answer yet
// (ErrCancelAwaitsCore), whose later answer cancels, or a refusal that changed
// nothing, after which a START answer held while the act was out plans
// (cancelRefused).
func (e *Engine) cancelOnAnswer(co *processes.Changeover, a *protocol.EdgeAnswer, waited error) error {
	now, err := e.db.GetProcessChangeoverByID(co.ID)
	switch {
	case err != nil:
		return err
	case now != nil && now.State == domain.ChangeoverCancelled:
		return nil
	case errors.Is(waited, ErrAskPending):
		return ErrCancelAwaitsCore
	case waited != nil:
		return fmt.Errorf("cannot cancel changeover — %w; nothing was changed, try again", waited)
	case !a.OK():
		e.cancelRefused(co.ID)
		return fmt.Errorf("cannot cancel changeover — Core refused it (%s); nothing was changed, try again",
			a.Sentence)
	case now != nil && !now.State.IsTerminal():
		return errors.New("cannot cancel changeover — Core acted, but this station could not record the cancel " +
			"(see its log); try again")
	}
	return fmt.Errorf("cannot cancel changeover — %w", errNotTheOpenChangeover)
}

// cancelChangeoverWrites is CANCEL's writes, on Core's answer to its act
// (applyCancelAnswer), under the door's mutex: a Cancel and a completion never
// interleave (TestCancel_InsideTheDoorsFlipWaitsForTheDoor); the door's rank
// (lockorder.Cutover) is outer to the spots' cell locks it takes. Core ended
// the changeover's legs before it answered, their tasks left as they stood
// (handleOrphanedTaskOrderCompleted, cancelOut); the tasks are cancelled, then
// the slots, the row, the episode, the style and the spots' returns, which
// Core's act never saw. A changeover no longer open is
// errNotTheOpenChangeover, nothing written.
func (e *Engine) cancelChangeoverWrites(processID, coID int64) error {
	e.cutoverMu.Lock()
	unlockDoor := sync.OnceFunc(e.cutoverMu.Unlock)
	defer unlockDoor()
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		return err
	}
	if changeover.ID != coID {
		return fmt.Errorf("cannot cancel changeover — %w", errNotTheOpenChangeover)
	}

	// The keep-staged spots it changes, put back for the style that stays,
	// decided with the styles reversed (cancelSpotReturns), under the spots'
	// cell locks; on every return the cancel drops the keeper's marks on its
	// spots (letGoDecided), so a pass turned away meanwhile is not run on a
	// spot this decision covers: the keeper's next decision point asks.
	origin := e.changeoverOrigin(changeover.ID)
	spots := e.cancelledChangeoverSpots(changeover)
	unlock := e.lockCells(spotLines(spots))
	locked := true
	release := func() {
		if locked {
			locked = false
			e.letGoDecided("cancel", processID, spots, unlock)
		}
	}
	defer release()

	// PIN: TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks
	nodeTasks, _ := e.db.ListChangeoverNodeTasks(changeover.ID)
	for _, task := range nodeTasks {
		if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskCancelled); err != nil {
			log.Printf("changeover: update node task %d state to cancelled: %v", task.ID, err)
		}
	}

	// Clear each affected node's runtime order refs and re-seat its active bin
	// against Core's bin-at-node: an operator may have swapped material, and a
	// stale pointer keeps consume ticks draining a bin that left the slot.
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
	// ones. A START after it inserts a fresh changeover row, which opens a NEW
	// episode rather than continuing this one.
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
	returns, reads := e.cancelSpotReturns(spots, nodeTasks, origin.ID)
	e.applyChangeoverSpots(returns, reads, origin)
	release()
	unlockDoor()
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
