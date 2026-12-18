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
	"shingoedge/engine/changeover"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_core_act.go — a changeover's two asks of Core. START asks what
// Core would do with the station's orders still bringing a bin to the
// changeover's nodes (protocol.AskChangeoverLook, which writes nothing) and,
// when a robot would be sent home with a bin, waits on the operator's CONFIRM
// (ChangeoverConfirm). At CONFIRM the changeover's row and the act
// (protocol.AskChangeoverAct) are written in one transaction, its changing
// positions waiting (domain.NodeTaskWaiting); Core acts on what is true when
// the act arrives, and its answer plans the waiting positions with the planner
// Retry runs (planWaitingPositions). The Edge cancels none of those orders
// itself.

// ChangeoverConfirm is a START that waits on the operator: Core's look found a
// robot it would send home with a bin. Nothing was written. The operator's
// CONFIRM starts again, confirmed, and Core acts on what is true then;
// CANCEL leaves everything as it was. Sentence is the one message the HMI
// shows; Orders is each robot, for the page held after CONFIRM.
type ChangeoverConfirm struct {
	Sentence string                     `json:"sentence"`
	Orders   []protocol.ChangeoverOrder `json:"orders"`
}

func (c *ChangeoverConfirm) Error() string { return "confirm the changeover: " + c.Sentence }

// changeoverConfirmFor is the confirm Core's look asks for, nil when no robot
// is sent home with a bin (no message: START goes on). A faulted robot is
// called out so the operator gets help.
// PIN: TestChangeoverConfirm_TheSentence
func changeoverConfirmFor(look []protocol.ChangeoverOrder) *ChangeoverConfirm {
	var home, faulted []protocol.ChangeoverOrder
	for _, o := range look {
		switch {
		case o.Verdict == protocol.ChangeoverFaulted:
			faulted = append(faulted, o)
		case o.SendsHome():
			home = append(home, o)
		}
	}
	n := len(home) + len(faulted)
	if n == 0 {
		return nil
	}
	parts := []string{fmt.Sprintf("%d robot%s in process.", n, plural(n))}
	switch {
	case len(home) == 1 && n == 1:
		parts = append(parts, "It will be sent home with its bin.")
	case len(home) == 2 && n == 2:
		parts = append(parts, "Both will be sent home with their bins.")
	case len(home) == n:
		parts = append(parts, fmt.Sprintf("All %d will be sent home with their bins.", n))
	case len(home) == 1:
		parts = append(parts, "One will be sent home with its bin.")
	case len(home) > 0:
		parts = append(parts, fmt.Sprintf("%d will be sent home with their bins.", len(home)))
	}
	for _, o := range faulted {
		robot := "A robot"
		if o.Robot != "" {
			robot = "Robot " + o.Robot
		}
		parts = append(parts, robot+" has faulted: its job is cancelled and recovery is tried. Get the team lead.")
	}
	return &ChangeoverConfirm{Sentence: strings.Join(parts, " "), Orders: look}
}

// changeoverAskOf is the body of the plan's two asks: its process and one list
// of node names, the changing positions and the changing spots (askNodeSet).
func changeoverAskOf(plan *changeoverPlan) protocol.ChangeoverAsk {
	return protocol.ChangeoverAsk{Process: plan.process.Name, Nodes: askNodeSet(plan)}
}

// askChangeoverLook is START's or CANCEL's question (door names which, for the
// refusal): what Core would do with each order still the process's at the
// changeover's nodes. A Core that does not answer the kind, or not within the
// wait, refuses it having written nothing.
func (e *Engine) askChangeoverLook(door actDoor, ask protocol.ChangeoverAsk) ([]protocol.ChangeoverOrder, error) {
	got, err := askOrRefuse[protocol.ChangeoverOrders](e, protocol.AskChangeoverLook, ask)
	switch {
	case errors.Is(err, ErrAskPending):
		return nil, fmt.Errorf("cannot %s — Core did not answer in time; nothing was changed, %s", door.cannot, door.again)
	case err != nil:
		return nil, fmt.Errorf("cannot %s — %w; nothing was changed", door.cannot, err)
	}
	return got.Orders, nil
}

// holdStartAsk takes the process's one START or CANCEL at a time (what names
// it): a second while one is deciding or acting, or while an answer to a
// changeover act is applied (claimActAnswer), is refused. The returned func
// lets it go.
func (e *Engine) holdStartAsk(processID int64, what string) (func(), error) {
	if _, held := e.startAsks.LoadOrStore(processID, true); held {
		return nil, fmt.Errorf("cannot %s changeover — a start or cancel for this process is already waiting on Core", what)
	}
	return sync.OnceFunc(func() { e.startAsks.Delete(processID) }), nil
}

// askChangeoverActIn writes the act for changeover coID into tx's outbox, held
// in the ask book first; the caller awaits it after the commit, or forgets it
// when the transaction fails. The log line is the Edge's record of the nodes
// it named, for whoever reads why a position waits.
func (e *Engine) askChangeoverActIn(tx *sql.Tx, ask protocol.ChangeoverAsk, coID int64) (*outAsk, error) {
	ask.Changeover = coID
	e.logFn("changeover %d: asking Core to act on the orders still coming to %s", coID, strings.Join(ask.Nodes, ", "))
	act, err := e.openAsk(protocol.AskChangeoverAct, ask, nil, nil)
	if err != nil {
		return nil, err
	}
	if _, err := store.EnqueueOutboxIn(tx, act.data, protocol.SubjectEdgeAsk); err != nil {
		act.forget()
		return nil, fmt.Errorf("enqueue the changeover's act: %w", err)
	}
	return act, nil
}

// askChangeoverActFor asks Core's act again for an open changeover (Retry on a
// waiting position): the answer plans its waiting positions on arrival.
func (e *Engine) askChangeoverActFor(co *processes.Changeover) error {
	if err := e.refuseWithoutCoresAct(retryDoor); err != nil {
		return err
	}
	ask, err := e.changeoverAskOfOpen(co)
	if err != nil {
		return err
	}
	_, err = e.Ask(protocol.AskChangeoverAct, ask, AskWait)
	if errors.Is(err, ErrAskPending) {
		return nil // answered later; the answer plans the positions
	}
	return err
}

// changeoverAskOfOpen is the act's body for an open changeover: its nodes as
// START named them, from its two styles' claims as they stand and its stored
// positions, and its episode's origin, so Core leaves the changeover's own
// orders alone (CANCEL asks for those alone: OnlyOrigin).
func (e *Engine) changeoverAskOfOpen(co *processes.Changeover) (protocol.ChangeoverAsk, error) {
	in, err := e.replanInputsOf(co)
	if err != nil {
		return protocol.ChangeoverAsk{}, err
	}
	process, err := e.db.GetProcess(co.ProcessID)
	if err != nil {
		return protocol.ChangeoverAsk{}, err
	}
	plan := &changeoverPlan{process: process, diffs: in.diffs, fromClaims: in.fromClaims, toClaims: in.toClaims}
	ask := changeoverAskOf(plan)
	positions, err := e.changedPositionsOf(co.ID)
	if err != nil {
		return protocol.ChangeoverAsk{}, err
	}
	ask.Nodes = append(ask.Nodes, positions...)
	ask.Changeover = co.ID
	ask.Origin = e.changeoverOrigin(co.ID).ID
	return ask, nil
}

// changedPositionsOf is the stored positions a changed press of changeover
// coID indexes over (askNodeSet's, as START wrote them).
func (e *Engine) changedPositionsOf(coID int64) ([]string, error) {
	tasks, err := e.db.ListChangeoverNodeTasks(coID)
	if err != nil {
		return nil, err
	}
	changed := map[int64]bool{}
	for _, t := range tasks {
		changed[t.ID] = t.Situation != string(domain.SituationUnchanged)
	}
	stored, err := e.db.ListChangeoverParticipants(coID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range stored {
		if p.Role == domain.ParticipantRoleIndexedOver && p.OwningTaskID != nil && changed[*p.OwningTaskID] {
			out = append(out, p.CoreNodeName)
		}
	}
	return out, nil
}

// claimActAnswer takes Core's answer to changeover coID's START act (START at
// CONFIRM, Retry), noted in actsAnswered, for its caller to apply under the
// process's START or CANCEL hold (holdStartAsk), and returns the hold's
// release. ok false: a tap holds the process, and takes the answer once it
// lets go, or the answer was taken. Whoever notes an answer then claims it,
// so exactly one applies it.
func (e *Engine) claimActAnswer(processID, coID int64) (letGo func(), ok bool) {
	letGo, err := e.holdStartAsk(processID, "apply")
	if err != nil {
		return nil, false
	}
	if _, mine := e.actsAnswered.LoadAndDelete(coID); !mine {
		letGo()
		return nil, false
	}
	return letGo, true
}

// applyChangeoverAct is the act's answer, applied on arrival whether or not a
// tap waits, for the changeover it names while that changeover is open (a
// late answer for an ended one does nothing). A CANCEL's (OnlyOrigin) cancels
// the changeover on the Edge at once (applyCancelAnswer), its act's entry
// still out, so nothing makes an order for it in between. A START's is noted
// (actsAnswered), then claimed (claimActAnswer) unless a tap holds the
// process, which takes it as it lets go, and plans the waiting positions
// (planWaitingPositions). A refusal changes nothing: START's positions wait
// for Retry, a CANCEL's changeover stays open (cancelRefused).
// PIN: TestChangeoverCancel_AppliesOnCoresAnswer
func applyChangeoverAct(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk) {
	got, err := askInto[protocol.ChangeoverOrders](a)
	if err != nil {
		log.Printf("changeover: Core did not act (%v); a START's waiting positions wait for Retry, "+
			"a CANCEL changed nothing", err)
		return
	}
	for _, o := range got.Orders {
		log.Printf("changeover: process %s: Core %s order %s at %s (robot %q): %s", got.Process, o.Verdict, o.OrderUUID,
			o.Node, o.Robot, o.Why)
		if o.Verdict == protocol.ChangeoverRedirect {
			if err := e.db.MarkOrderSentHome(o.OrderUUID); err != nil {
				log.Printf("changeover: mark order %s sent home: %v", o.OrderUUID, err)
			}
		}
	}
	if got.Changeover == 0 {
		return
	}
	co, err := e.db.GetProcessChangeoverByID(got.Changeover)
	if err != nil || co == nil || co.State.IsTerminal() {
		return
	}
	if got.OnlyOrigin {
		e.applyCancelAnswer(co)
		return
	}
	e.actsAnswered.Store(co.ID, true)
	if letGo, ok := e.claimActAnswer(co.ProcessID, co.ID); ok {
		defer letGo()
		e.planWaitingPositions(co, nil)
	}
}

// applyCancelAnswer is CANCEL's writes on Core's answer to its act
// (cancelChangeoverWrites), with no START answer left to plan. The stations
// are told of the cancel here (EventChangeoverChanged), whenever the answer
// comes.
// PIN: TestOperatorStations_CancelChangeover_ALateAnswerTellsTheStations
func (e *Engine) applyCancelAnswer(co *processes.Changeover) {
	e.actsAnswered.Delete(co.ID)
	if err := e.cancelChangeoverWrites(co.ProcessID, co.ID); err != nil {
		log.Printf("changeover %d: Core answered its CANCEL; this station could not record the cancel: %v", co.ID, err)
		return
	}
	e.Events.Emit(Event{Type: EventChangeoverChanged, Payload: ChangeoverChangedEvent{ProcessID: co.ProcessID,
		Action: "cancelled"}})
}

// cancelRefused is a CANCEL's act refused, by Core or its expiry: nothing
// changed, and a START answer for changeover coID held while the CANCEL's act
// was out (planWaitingPositions) plans its waiting positions now.
func (e *Engine) cancelRefused(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil || co.State.IsTerminal() {
		return
	}
	if letGo, ok := e.claimActAnswer(co.ProcessID, coID); ok {
		defer letGo()
		e.planWaitingPositions(co, nil)
	}
}

// planWaitingPositions plans every waiting position of the open changeover co
// once Core has acted on what was coming there (while its CANCEL's act is out,
// cancelOut, it plans nothing and notes the answer for cancelRefused), under
// the cells START decided under: startPlan, START's plan at CONFIRM, when START
// plans; else START's plan as Retry builds it (replanOf); applied to the
// waiting positions alone through START's applier (applyChangeoverPlan). A
// position still waiting after it, the plan having nothing for it or holding
// its leg for a sequential partner, is put as START inserted one before
// (swap_required), where Skip, REQUEST and the partner's delivery find it
// (heldLegAfterDelivery).
func (e *Engine) planWaitingPositions(co *processes.Changeover, startPlan *changeover.Plan) {
	if e.cancelOut(co.ID) {
		e.actsAnswered.Store(co.ID, true)
		e.logFn("changeover %d: Core answered its act; its CANCEL's act is out, so the positions wait on it", co.ID)
		return
	}
	in, err := e.replanInputsOf(co)
	if err != nil {
		log.Printf("changeover %d: plan the waiting positions: %v", co.ID, err)
		return
	}
	defer e.lockCells(in.lockedLines())()
	now, err := e.db.GetProcessChangeoverByID(co.ID)
	if err != nil || now == nil || now.State.IsTerminal() {
		return
	}
	waiting := e.waitingTasks(co.ID)
	if len(waiting) == 0 {
		return
	}
	var plan changeover.Plan
	if startPlan != nil {
		plan = *startPlan
	} else if plan, err = e.replanOf(in); err != nil {
		e.noteWaiting(waiting, err.Error())
		return
	}
	var mine changeover.Plan
	for _, a := range plan.Actions {
		if waiting[a.NodeID] != nil {
			mine.Actions = append(mine.Actions, a)
		}
	}
	e.applyChangeoverPlan(now, mine)
	for _, t := range e.waitingTasks(co.ID) {
		if err := e.db.UpdateChangeoverNodeTaskState(t.ID, domain.NodeTaskSwapRequired); err != nil {
			log.Printf("changeover %d: node %s left waiting: %v", co.ID, t.NodeName, err)
		}
	}
}

// changingTask is the one answer to "is this position changing in an open
// changeover": the task of its process's open changeover at node while it is
// still to change what node runs (not an unchanged position, not yet
// terminal), with that changeover; nil when none. Every maker of an order to
// a position after START reads it and makes nothing old-style: Sequential
// Order B (ensureSequentialBackfill), Robot 3's follow-on
// (followOnOnPickup, none while the changeover's CANCEL is out: cancelOut) and
// the keep-staged keeper (keepSpotLocked); the RELEASE doors read it too, to
// refuse a tap at a position waiting on Core's act (loadWaitsOnCore).
// PIN: TestChangingTask_AnOpenTaskStillToChange
func (e *Engine) changingTask(node *processes.Node) (*processes.NodeTask, *processes.Changeover) {
	co, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil || co == nil {
		return nil, nil
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	if err != nil || task == nil || task.Situation == string(domain.SituationUnchanged) ||
		domain.IsNodeTaskStateTerminal(task.State, task.Situation) {
		return nil, nil
	}
	return task, co
}

// taskLinksLeg reports whether task links order, or its sibling, as one of
// its legs (the supply or the old bin's release).
func taskLinksLeg(task *processes.NodeTask, order *domain.Order) bool {
	for _, id := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
		if id != nil && (*id == order.ID || (order.SiblingOrderID != nil && *id == *order.SiblingOrderID)) {
			return true
		}
	}
	return false
}

// waitingTasks is changeover coID's waiting tasks by process node.
func (e *Engine) waitingTasks(coID int64) map[int64]*processes.NodeTask {
	tasks, err := e.db.ListChangeoverNodeTasks(coID)
	if err != nil {
		log.Printf("changeover %d: list node tasks: %v", coID, err)
		return nil
	}
	waiting := map[int64]*processes.NodeTask{}
	for i := range tasks {
		if tasks[i].State == domain.NodeTaskWaiting {
			waiting[tasks[i].ProcessNodeID] = &tasks[i]
		}
	}
	return waiting
}

// noteWaiting puts why the waiting positions were not planned on each, for
// the Changeover page beside Retry.
func (e *Engine) noteWaiting(waiting map[int64]*processes.NodeTask, why string) {
	for _, t := range waiting {
		if err := e.db.SetChangeoverNodeTaskSkipNote(t.ID, why); err != nil {
			log.Printf("changeover: the reason on node task %d: %v", t.ID, err)
		}
	}
}
