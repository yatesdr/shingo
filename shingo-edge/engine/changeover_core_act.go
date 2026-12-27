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
	"shingoedge/store/processes"
)

// changeover_core_act.go — a changeover's two asks of Core. START asks what
// Core would do with the station's orders still bringing a bin to the
// changeover's nodes (protocol.AskChangeoverLook, which writes nothing) and,
// when a robot would be sent home with a bin, waits on the operator's CONFIRM
// (ChangeoverConfirm). At CONFIRM the changeover's row and the act
// (protocol.AskChangeoverAct) are written in one transaction, its changing
// positions waiting; Core acts on what is true when the act arrives. Until it
// answers START orders nothing, and its refusal takes the START back
// (startAnswered). After its yes a waiting position is planned once nothing old
// works it (changeoverPoint). The Edge cancels none of those orders itself.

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
// wait (a refusal carrying ErrAskPending, errNoAnswerYet), refuses it having
// written nothing.
func (e *Engine) askChangeoverLook(door string, ask protocol.ChangeoverAsk) ([]protocol.ChangeoverOrder, error) {
	got, err := askOrRefuse[protocol.ChangeoverOrders](e, protocol.AskChangeoverLook, ask)
	switch {
	case errors.Is(err, ErrAskPending):
		return nil, errNoAnswerYet(corelink.Cannot(door, corelink.ErrCoreNotHeard).Error())
	case err != nil:
		return nil, fmt.Errorf("cannot %s — %w; nothing was changed", door, err)
	}
	return got.Orders, nil
}

// errNoAnswerYet is a refusal in the operator's words that ends when Core
// answers an ask already out: it carries ErrAskPending, so a reader deciding
// by type (WaitsOnCore) reads it as waiting on Core, not by its words.
type errNoAnswerYet string

func (err errNoAnswerYet) Error() string { return string(err) }
func (errNoAnswerYet) Unwrap() error     { return ErrAskPending }

// holdStartAsk takes the process's one START or CANCEL at a time (what names
// it): a second while one is deciding or acting is refused, waiting on Core
// (errNoAnswerYet). The returned func lets it go.
func (e *Engine) holdStartAsk(processID int64, what string) (func(), error) {
	if _, held := e.startAsks.LoadOrStore(processID, true); held {
		return nil, errNoAnswerYet("cannot " + what + " changeover — a start or cancel for this process is already waiting on Core")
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
	act, err := openAsk(e, protocol.AskChangeoverAct, ask, nil, nil)
	if err != nil {
		return nil, err
	}
	if _, err := store.EnqueueOutboxIn(tx, act.data, protocol.SubjectEdgeAsk); err != nil {
		act.forget()
		return nil, fmt.Errorf("enqueue the changeover's act: %w", err)
	}
	return act, nil
}

// changeoverAskOfOpen is the act's body for an open changeover: its nodes as
// START named them, from its two styles' claims as they stand and its stored
// positions, and its episode's origin, so Core leaves the changeover's own
// orders alone (CANCEL asks for those alone: OnlyOrigin).
func (e *Engine) changeoverAskOfOpen(co *processes.Changeover) (protocol.ChangeoverAsk, error) {
	in, err := e.replanInputsOf(co)
	if err == nil {
		err = e.readLine(co.ProcessID, in)
	}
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

// applyChangeoverAct is the act's answer, applied on arrival whether or not a
// tap waits, for the changeover it names: each order Core acted on logged,
// and one it sent home marked so (MarkOrderSentHome: the held confirm page
// and RELEASE's sent-home arm read it). It plans and cancels nothing: what the
// answer does to the changeover is HandleEdgeAnswer's, by the ask it answers
// (startAnswered, cancelRefused).
// PIN: TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear, TestChangeoverStart_AYesPlansNoPositionAnOldOrderWorks
func applyChangeoverAct(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, _ *press) {
	got, err := askInto[protocol.ChangeoverOrders](a)
	if err != nil {
		log.Printf("changeover: Core did not act (%v)", err)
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
}

// cancelRefused is a CANCEL's act refused by Core: a changeover still
// cancelling goes back to active (ReopenCancellingChangeover, under the door's
// mutex, so it never lands inside the cancel's writes), the stations are told,
// and its waiting positions are decided again (changeoverPoint); one already
// cancelled stays so, logged.
// PIN: TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear
func (e *Engine) cancelRefused(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil {
		return
	}
	e.cutoverMu.Lock()
	reopened, err := e.db.ReopenCancellingChangeover(coID)
	e.cutoverMu.Unlock()
	if err != nil || !reopened {
		log.Printf("changeover %d: Core refused its CANCEL; it reads %s, left so (%v)", coID, co.State, err)
		return
	}
	log.Printf("changeover %d: Core refused its CANCEL; the changeover is open again", coID)
	e.Events.Emit(Event{Type: EventChangeoverChanged, Payload: ChangeoverChangedEvent{ProcessID: co.ProcessID,
		Action: "cancel-refused"}})
	e.changeoverPoint(co.ProcessID)
}

// startAnswered is Core's answer to START's own act (pendingAsk.own), here
// alone, whether or not the tap still waits: a yes decides the changeover's
// positions (changeoverPoint), and a refusal takes the START back
// (takeStartBack). A refusal that finds nothing to take back, a changeover
// ended since or a position moved on, changes nothing: it is logged, and an
// open changeover is decided as at a yes, its act asked again from the rows.
// PIN: TestChangeoverStart_ARefusedActTakesTheStartBack, TestChangeoverStart_ARefusalThatTakesNothingBack
func (e *Engine) startAnswered(coID int64, a *protocol.EdgeAnswer) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil {
		log.Printf("changeover %d: read it at Core's answer to its START: %v", coID, err)
		return
	}
	if !a.OK() {
		took, err := e.takeStartBack(co, a.Sentence)
		if took {
			return
		}
		log.Printf("changeover %d (%s): Core refused its START (%s); it is past taking back, nothing is changed (%v)", coID,
			co.State, a.Sentence, err)
	}
	e.changeoverPoint(co.ProcessID)
}

// takeStartBack ends the changeover co as if START had not been pressed, on
// Core's refusal, sentence, of its act: marked under the door's mutex and the
// cells START decides under (MarkStartRefused: only while every position still
// waits, so after START has opened its episode and before anything is ordered),
// then ended by CANCEL's own writes (finishCancelIfClear), which boot finishes
// if the Edge stops in between. It reports whether the START was taken back.
func (e *Engine) takeStartBack(co *processes.Changeover, sentence string) (bool, error) {
	in, err := e.replanInputsOf(co)
	if err != nil {
		return false, err
	}
	marked, err := func() (bool, error) {
		e.cutoverMu.Lock()
		defer e.cutoverMu.Unlock()
		defer e.lockCells(in.lockedLines())()
		return e.db.MarkStartRefused(co.ID, domain.StartRefusedSentence(sentence))
	}()
	if err != nil || !marked {
		return false, err
	}
	log.Printf("changeover %d: Core refused its START (%s); the START is taken back", co.ID, sentence)
	e.changeoverPoint(co.ProcessID)
	return true, nil
}

// changingTask is the one answer to "is this position changing in an open
// changeover": the task of its process's open changeover at node while it is
// still to change what node runs (not an unchanged position, not yet
// terminal), with that changeover; nil when none. Every maker of an order to
// a position after START reads it and makes nothing old-style: Sequential
// Order B (ensureSequentialBackfill), Robot 3's follow-on
// (followOnOnPickup, none while the changeover is cancelling) and the
// keep-staged keeper (changeoverHoldsSpot). The RELEASE doors ask of the order
// instead: whether it is one the changeover still clears (oldOrdersOf).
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
// the Changeover page's waiting row.
func (e *Engine) noteWaiting(waiting map[int64]*processes.NodeTask, why string) {
	for _, t := range waiting {
		if err := e.db.SetChangeoverNodeTaskSkipNote(t.ID, why); err != nil {
			log.Printf("changeover: the reason on node task %d: %v", t.ID, err)
		}
	}
}
