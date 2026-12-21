// operator_changeover_cancel.go — a changeover's CANCEL, through Core's act
// as START's (changeover_core_act.go).

package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// CancelProcessChangeover is CANCEL with the operator's word already given
// (CancelChangeover, confirmed): the sim's operator, and the callers that are
// no person at the confirm.
func (e *Engine) CancelProcessChangeover(processID int64) error {
	return e.CancelChangeover(processID, true)
}

// CancelChangeover is CANCEL: Core's act on the changeover's own orders (its
// episode's origin, OnlyOrigin) at the nodes START named; another flow's order
// is left to run. Unconfirmed, it returns START's *ChangeoverConfirm when Core's
// look would send a robot home with a bin. Confirmed, it marks the changeover
// cancelling with the act queued (markCancelling), tells the stations, and
// decides at the changeover's one point (changeoverPoint), again after up to
// AskWait for Core's answer unless that finished it: the cancel finishes once
// none of its own orders works the cell. A changeover already cancelling asks
// again only once its act is no longer out (cancelAskedAgain). Core's answer
// applies nothing; its refusal reopens the changeover (cancelRefused).
// PIN: TestChangeoverCancel_ThroughCoresAct, TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow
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
	if co.State == domain.ChangeoverCancelling {
		if !e.actOut(func(p *pendingAsk) bool { return p.cancels == co.ID }) {
			e.cancelAskedAgain(co.ID)
		}
		return ErrCancelAwaitsCore
	}
	if err := e.refuseWithoutCoresAct(cancelDoor); err != nil {
		return err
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
	act, err := e.markCancelling(co, ask)
	if err != nil {
		return fmt.Errorf("cannot cancel changeover — Core's act could not be queued (%w); try again", err)
	}
	e.Events.Emit(Event{Type: EventChangeoverChanged, Payload: ChangeoverChangedEvent{ProcessID: processID,
		Action: "cancelling"}})
	e.changeoverPoint(processID)
	if now, err := e.db.GetProcessChangeoverByID(co.ID); err == nil && now.State == domain.ChangeoverCancelled {
		act.leave()
		return nil
	}
	a, waited := act.await(AskWait)
	letGo()
	e.changeoverPoint(processID)
	return e.cancelOnAnswer(co, a, waited)
}

// markCancelling is CANCEL's one write: the changeover marked cancelling and
// its act queued in one transaction, under the cells START decides under, so
// a plan, a held leg or a follow-on decided under them reads both or neither.
// A changeover no longer active is errNotTheOpenChangeover, nothing written.
func (e *Engine) markCancelling(co *processes.Changeover, ask protocol.ChangeoverAsk) (*outAsk, error) {
	in, err := e.replanInputsOf(co)
	if err != nil {
		return nil, err
	}
	defer e.lockCells(in.lockedLines())()
	act, err := e.openAsk(protocol.AskChangeoverAct, ask, nil, nil)
	if err != nil {
		return nil, err
	}
	err = e.db.InTx(func(tx *sql.Tx) error {
		marked, err := store.MarkChangeoverCancellingIn(tx, co.ID)
		if err != nil {
			return err
		}
		if !marked {
			return errNotTheOpenChangeover
		}
		_, err = store.EnqueueOutboxIn(tx, act.data, protocol.SubjectEdgeAsk)
		return err
	})
	if err != nil {
		act.forget()
		return nil, err
	}
	storemsg.NotifyEnqueued()
	e.logFn("changeover %d: CANCEL marks it cancelling and asks Core to act on its orders still coming to %s",
		co.ID, strings.Join(ask.Nodes, ", "))
	return act, nil
}

// cancelAskedAgain is the act of a changeover still cancelling asked again:
// at boot after its one point (restoreChangeoverState), and at a second
// CANCEL once the first's act is no longer out. Its act still unsent on the
// outbox is held in the ask book again (adoptAsk), so Core's refusal reopens
// the changeover (cancelRefused); sent before, or past its expiry, it is asked
// again as CANCEL asks it. Core's act takes no order it already ended or sent
// home (dispatch's ChangeoverOrders).
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow, TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
func (e *Engine) cancelAskedAgain(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil || co.State != domain.ChangeoverCancelling {
		return
	}
	if e.adoptCancelOnOutbox(co.ID) {
		log.Printf("changeover %d: being cancelled; its act, still unsent, is held for Core's answer", co.ID)
		return
	}
	ask, err := e.changeoverAskOfOpen(co)
	if err == nil {
		ask.OnlyOrigin = true
		var act *outAsk
		if act, err = e.openAsk(protocol.AskChangeoverAct, ask, nil, nil); err == nil {
			if _, err = e.db.EnqueueOutbox(act.data, protocol.SubjectEdgeAsk); err != nil {
				act.forget()
			} else {
				act.leave()
			}
		}
	}
	if err != nil {
		log.Printf("changeover %d: being cancelled; its act could not be asked again: %v", co.ID, err)
		return
	}
	log.Printf("changeover %d: being cancelled; its act is asked again", co.ID)
}

// adoptCancelOnOutbox holds changeover coID's CANCEL act still unsent on the
// outbox, and not past its expiry, in the ask book (adoptAsk), reporting
// whether one was.
func (e *Engine) adoptCancelOnOutbox(coID int64) bool {
	msgs, err := e.db.ListUnsentOutboxByType([]string{protocol.SubjectEdgeAsk})
	if err != nil {
		return false
	}
	for _, m := range msgs {
		var env protocol.Envelope
		var data protocol.Data
		var ask protocol.EdgeAsk
		var body protocol.ChangeoverAsk
		if json.Unmarshal(m.Payload, &env) != nil || json.Unmarshal(env.Payload, &data) != nil ||
			json.Unmarshal(data.Body, &ask) != nil || ask.Kind != protocol.AskChangeoverAct ||
			json.Unmarshal(ask.Body, &body) != nil || !body.OnlyOrigin || body.Changeover != coID {
			continue
		}
		if e.adoptAsk(env.ID, ask.Kind, body, env.ExpiresAt) {
			return true
		}
	}
	return false
}

// ErrCancelAwaitsCore is a CANCEL not finished yet: the changeover is
// cancelling, and is cancelled once none of its own robots works the cell
// (finishCancelIfClear). A second CANCEL meanwhile is answered with it too,
// sending nothing. The station shows it as a notice, not a refusal.
var ErrCancelAwaitsCore = errors.New("Cancel sent — the changeover is cancelled once its robots in process are clear")

// cancelOnAnswer is CANCEL after its wait, the process let go: nil once the
// changeover is cancelled; Core's refusal, which put it back to active
// (cancelRefused), in its words; otherwise the pending notice
// (ErrCancelAwaitsCore), read off the row.
func (e *Engine) cancelOnAnswer(co *processes.Changeover, a *protocol.EdgeAnswer, waited error) error {
	now, err := e.db.GetProcessChangeoverByID(co.ID)
	switch {
	case err != nil:
		return err
	case now != nil && now.State == domain.ChangeoverCancelled:
		return nil
	case waited == nil && !a.OK():
		return fmt.Errorf("cannot cancel changeover — Core refused it (%s); nothing was changed, try again",
			a.Sentence)
	case now != nil && now.State == domain.ChangeoverCancelling:
		return ErrCancelAwaitsCore
	case waited != nil && !errors.Is(waited, ErrAskPending):
		return fmt.Errorf("cannot cancel changeover — %w; nothing was changed, try again", waited)
	}
	return fmt.Errorf("cannot cancel changeover — %w", errNotTheOpenChangeover)
}

// cancelChangeoverWrites is CANCEL's writes, once none of the cancelling
// changeover's own orders works the cell (finishCancelIfClear), under the
// door's mutex, so a Cancel and a completion never interleave
// (TestCancel_InsideTheDoorsFlipWaitsForTheDoor); its rank (lockorder.Cutover)
// is outer to the spots' cell locks it takes. Core ended the legs, their tasks
// left as they stood (handleOrphanedTaskOrderCompleted); the tasks, slots,
// row, episode and style are written here, and then the spots it changes are
// the keeper's to decide (keepCancelledSpots). A changeover no longer
// cancelling (cancelled, or reopened by cancelRefused under the same mutex) is
// errNotTheOpenChangeover, unwritten.
func (e *Engine) cancelChangeoverWrites(processID, coID int64) error {
	e.cutoverMu.Lock()
	unlockDoor := sync.OnceFunc(e.cutoverMu.Unlock)
	defer unlockDoor()
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		return err
	}
	if changeover.ID != coID || changeover.State != domain.ChangeoverCancelling {
		return fmt.Errorf("cannot cancel changeover — %w", errNotTheOpenChangeover)
	}

	// The keep-staged spots it changes, decided for the style that stays once
	// it is back (keepCancelledSpots), under the spots' cell locks; on every
	// return the cancel drops the keeper's marks on its spots (letGoDecided),
	// so a pass turned away meanwhile is not run on a spot this decision
	// covers: the keeper's next decision point asks.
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
	// The cart stays too, ordered away by nothing here: its seat and tile name
	// what it holds (StationNodeView.Part), and REQUEST swaps it.
	if proc, err := e.db.GetProcess(processID); err == nil && proc != nil {
		if err := e.pointProcessAtStyle(processID, proc.ActiveStyleID); err != nil {
			log.Printf("changeover cancel: point process %d's nodes at its style: %v", processID, err)
		}
	}
	e.keepCancelledSpots(spots)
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
