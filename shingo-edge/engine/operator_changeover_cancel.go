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
	"shingoedge/corelink"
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
// runs on. Unconfirmed, it returns START's *ChangeoverConfirm when Core's look
// would send a robot home with a bin. Confirmed, it marks the changeover
// cancelling with the act queued (markCancelling), tells the stations, and
// decides at its one point (changeoverPoint), again after up to AskWait for
// Core's answer: it finishes once none of its own orders works the cell. One
// already cancelling asks again only once its act is no longer out
// (actAskedAgain). Core's answer applies nothing; its refusal reopens the
// changeover (cancelRefused), and "too late" asks again (HandleEdgeAnswer).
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
		e.actAskedAgain(co.ID)
		return e.cancelOnAnswer(co, nil, ErrAskPending)
	}
	if why := e.link.Takes(protocol.AskChangeoverAct); why != nil {
		return corelink.Cannot(cancelDoor, why)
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
		return fmt.Errorf("cannot cancel changeover — Core's act could not be queued (%w); nothing was changed", err)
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
	act, err := openAsk(e, protocol.AskChangeoverAct, ask, nil, nil)
	if err != nil {
		return nil, err
	}
	err = e.db.Transaction(func(tx *sql.Tx) error {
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
		return fmt.Errorf("cannot cancel changeover — Core refused it (%s); nothing was changed", a.Sentence)
	case now != nil && now.State == domain.ChangeoverCancelling:
		return ErrCancelAwaitsCore
	case waited != nil && !errors.Is(waited, ErrAskPending):
		return fmt.Errorf("cannot cancel changeover — %w; nothing was changed", waited)
	}
	return fmt.Errorf("cannot cancel changeover — %w", errNotTheOpenChangeover)
}

// cancelChangeoverWrites is CANCEL's writes, and the writes that take back a
// START Core refused (takeStartBack), once none of the cancelling changeover's
// own orders works the cell (finishCancelIfClear), under the door's mutex, so a
// Cancel and a completion never interleave
// (TestCancel_InsideTheDoorsFlipWaitsForTheDoor). Core ended the legs, their tasks
// left as they stood (handleOrphanedTaskOrderCompleted); the tasks, slots,
// row, episode and style are written here, and then the keep-staged spots it
// changes are asked for again, for the style that stays (keepSpotsAt). A changeover no longer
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

	nodeTasks, _ := e.db.ListChangeoverNodeTasks(changeover.ID)
	for _, task := range nodeTasks {
		if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskCancelled); err != nil {
			log.Printf("changeover: update node task %d state to cancelled: %v", task.ID, err)
		}
	}

	// Clear each affected node's order refs that are over or the changeover's
	// own (clearEndedPointers) and re-seat its active bin against Core's
	// bin-at-node: an operator may have swapped material, and a stale pointer
	// keeps consume ticks draining a bin that left the slot. A START taken back
	// moved nothing, so its seats are not asked about.
	// PIN: TestRegression_ChangeoverCancelReconcilesActiveBinFromPhysical
	own := e.changeoverOrigin(changeover.ID).ID
	for i := range nodeTasks {
		if !e.clearEndedPointers(&nodeTasks[i], own) || changeover.TriggeredBy == domain.TriggeredStartRefused {
			continue
		}
		e.reconcileActiveBinAfterCancel(nodeTasks[i].ProcessNodeID)
	}

	// Together: a spot reads as the target style's until it is cleared, and one
	// a line keeps is forgotten (keepSpotsAt).
	spots := e.cancelledChangeoverSpots(changeover)
	if err := e.db.Transaction(func(tx *sql.Tx) error {
		if err := processes.UpdateChangeoverStateWithTrigger(tx, changeover.ID, domain.ChangeoverCancelled, "", ""); err != nil {
			return err
		}
		if err := processes.SetTargetStyle(tx, processID, nil); err != nil {
			return err
		}
		return leaveSpots(tx, spots)
	}); err != nil {
		return err
	}
	// The episode ends CANCELLED, not complete. They are different outcomes and
	// merging them would hide every abandoned changeover behind the successful
	// ones. A START after it inserts a fresh changeover row, which opens a NEW
	// episode rather than continuing this one.
	e.closeChangeoverEpisode(changeover.ID, protocol.CloseReasonCancelled, protocol.ClosedByNotification)
	// A swapped node whose incoming cart landed points at the to-claim; the
	// style stays, so the pointers go back to it (the flip's pointer verb).
	// The cart stays too, ordered away by nothing here: its seat and tile name
	// what it holds (StationNodeView.Part), and REQUEST swaps it.
	if proc, err := e.db.GetProcess(processID); err == nil && proc != nil {
		if err := e.pointProcessAtStyle(processID, proc.ActiveStyleID); err != nil {
			log.Printf("changeover cancel: point process %d's nodes at its style: %v", processID, err)
		}
	}
	unlockDoor()
	for _, ch := range spots {
		e.keepSpotsAt(ch.spot)
	}
	return nil
}

// clearEndedPointers clears each runtime order pointer of task's node that
// names an order that is over or gone, or one of the changeover's own (its
// episode's origin, own, or a leg the task links). One at a live order of the
// style that stays is kept: the line runs on with it. It reports whether the
// node has a runtime row.
// PIN: TestChangeoverCancel_KeepsThePointerAtALiveOldOrder
func (e *Engine) clearEndedPointers(task *processes.NodeTask, own string) bool {
	runtime, err := e.db.GetProcessNodeRuntime(task.ProcessNodeID)
	if err != nil || runtime == nil {
		return false
	}
	kept := func(id *int64) *int64 {
		if id == nil {
			return nil
		}
		o, err := e.db.GetOrder(*id)
		if err != nil || o == nil || protocol.IsTerminal(o.Status) || (own != "" && o.OriginID == own) || taskLinksLeg(task, o) {
			return nil
		}
		return id
	}
	if err := e.db.UpdateProcessNodeRuntimeOrders(task.ProcessNodeID, kept(runtime.ActiveOrderID),
		kept(runtime.StagedOrderID)); err != nil {
		log.Printf("changeover: update runtime orders for node %d: %v", task.ProcessNodeID, err)
	}
	return true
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
		_, err = askCore(e, protocol.AskSeatRepair, protocol.SeatRepairRequest{Node: seat.node, Saw: seat.saw}, 0, nil, seat)
	} else {
		_, err = askCore(e, protocol.AskReseat, protocol.ReseatRequest{Node: seat.node}, 0, nil, seat)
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
func applyReseat(e *Engine, a *protocol.EdgeAnswer, seat *seatAsk, _ *press) {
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
