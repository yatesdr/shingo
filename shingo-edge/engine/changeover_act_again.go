package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// changeover_act_again.go — a changeover's act asked again. Core ends the
// orders a changeover waits on only when told (protocol.AskChangeoverAct), and
// one telling can miss: the act expires with Core away, a restart loses its
// answer, or Core answers it before an order pressed ahead of it arrives. So
// the rule is read off the rows (actStill): while a changing position waits on
// an order the act would end, the act is asked again, one at a time. The
// minute pass looks (sweepChangeovers) and the next heartbeat ack asks
// (setAskKinds), so with Core away no act piles up on the outbox. Core's act
// takes no order twice (dispatch's ChangeoverOrders).
// PIN: TestChangeoverStart_ItsActIsAskedAgainWhileAPositionWaits, TestChangeoverAct_AskedAgainOnlyForWhatCoreWouldEnd

// sweepChangeovers is the minute pass's look at each process's changeover: an
// open one is decided at its one point (changeoverPointFor), for an end no
// event followed, and its act is owed to the next ack while it still waits on
// an order (actStill), as is that of the last one, forced past a position
// still waiting. A process whose START or CANCEL is being taken now
// (holdStartAsk) is left to that tap. A process with none open and none
// waiting costs three reads.
// PIN: TestChangeoverStart_TheMinutePassPlansAWaitingPosition
func (e *Engine) sweepChangeovers() {
	procs, err := e.db.ListProcesses()
	if err != nil {
		log.Printf("changeover: list the processes: %v", err)
		return
	}
	for i := range procs {
		if _, tapped := e.startAsks.Load(procs[i].ID); tapped {
			continue
		}
		co, err := e.lastChangeover(procs[i].ID)
		if err == nil && co != nil && !co.State.IsTerminal() {
			e.changeoverPointFor(co)
			co, err = e.db.GetProcessChangeoverByID(co.ID)
		}
		if err != nil || co == nil {
			continue
		}
		ask, err := e.actStill(co)
		if err != nil {
			log.Printf("changeover %d: read what it waits on: %v", co.ID, err)
			continue
		}
		if ask != nil && !e.actOutFor(co) {
			e.asks.mu.Lock()
			e.oweActLocked(co.ID)
			e.asks.mu.Unlock()
		}
	}
}

// lastChangeover is the process's open changeover, else its newest, nil for
// none.
func (e *Engine) lastChangeover(processID int64) (*processes.Changeover, error) {
	co, err := e.db.GetActiveProcessChangeover(processID)
	if !errors.Is(err, sql.ErrNoRows) {
		return co, err
	}
	recent, err := e.db.ListRecentProcessChangeovers(processID, 1)
	if err != nil || len(recent) == 0 {
		return nil, err
	}
	return &recent[0], nil
}

// oweActLocked owes changeover coID's act to the next ack (setAskKinds).
// Caller holds e.asks.mu.
func (e *Engine) oweActLocked(coID int64) {
	if e.asks.actsOwed == nil {
		e.asks.actsOwed = map[int64]bool{}
	}
	e.asks.actsOwed[coID] = true
}

// actOutFor reports whether the act co needs in the state it reads, CANCEL's
// or START's, is out and not past its expiry.
func (e *Engine) actOutFor(co *processes.Changeover) bool {
	return e.actOut(func(p *pendingAsk) bool {
		if co.State == domain.ChangeoverCancelling {
			return p.cancels == co.ID
		}
		return p.starts == co.ID
	})
}

// actAskedAgain asks changeover coID's act again if it still waits on an order
// (actStill), unless one is out: at boot after its one point
// (restoreChangeoverState), at the ack one is owed to, at Core's answer that
// the act came too late (AnswerExpired), and at a second CANCEL. One still
// unsent on the outbox is held in the ask book again (adoptAsk), so Core's
// refusal of it is told.
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow, TestChangeoverStart_ItsActIsAskedAgainWhileAPositionWaits
// PIN: TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers, TestChangeoverStart_AnExpiredActIsAskedAgainWhenCoreAnswers
func (e *Engine) actAskedAgain(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil || e.actOutFor(co) {
		return
	}
	if e.adoptActOnOutbox(co) {
		log.Printf("changeover %d (%s): its act, still unsent, is held for Core's answer", co.ID, co.State)
		return
	}
	ask, err := e.actStill(co)
	if err == nil && ask == nil {
		return
	}
	if err == nil {
		var act *outAsk
		if act, err = e.openAsk(protocol.AskChangeoverAct, *ask, nil, nil); err == nil {
			if _, err = e.db.EnqueueOutbox(act.data, protocol.SubjectEdgeAsk); err != nil {
				act.forget()
			} else {
				act.leave()
			}
		}
	}
	if errors.Is(err, errActAsked) {
		return
	}
	if err != nil {
		log.Printf("changeover %d (%s): its act could not be asked again: %v", co.ID, co.State, err)
		return
	}
	log.Printf("changeover %d (%s): still waiting on an order; its act is asked again for %s", co.ID, co.State,
		strings.Join(ask.Nodes, ", "))
}

// adoptActOnOutbox holds co's act still unsent on the outbox, CANCEL's or
// START's by co's state, and not past its expiry, in the ask book (adoptAsk),
// reporting whether one was.
func (e *Engine) adoptActOnOutbox(co *processes.Changeover) bool {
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
			json.Unmarshal(ask.Body, &body) != nil || body.Changeover != co.ID ||
			body.OnlyOrigin != (co.State == domain.ChangeoverCancelling) {
			continue
		}
		if e.adoptAsk(env.ID, ask.Kind, body, env.ExpiresAt) {
			return true
		}
	}
	return false
}

// actStill is the act changeover co still needs, nil for none: a cancelling
// one's while an order of its own works a position it changes, any other's
// while an order not its own works a waiting position. An order the act would
// do nothing with does not count (actWouldEnd). A changeover whose episode
// cannot be read asks nothing: Core could not tell its orders from the rest.
func (e *Engine) actStill(co *processes.Changeover) (*protocol.ChangeoverAsk, error) {
	switch co.State {
	case domain.ChangeoverActive, domain.ChangeoverCompleted:
		return e.startActStill(co)
	case domain.ChangeoverCancelling:
	default:
		return nil, nil
	}
	live, err := e.db.ListActiveOrdersByProcessStrict(co.ProcessID)
	if err != nil {
		return nil, err
	}
	at, err := e.ownAtWork(co, slices.DeleteFunc(live, func(o domain.Order) bool { return !actWouldEnd(&o) }))
	if err != nil || at == nil {
		return nil, err
	}
	ask, err := e.changeoverAskOfOpen(co)
	if err != nil {
		return nil, err
	}
	ask.OnlyOrigin = true
	return &ask, nil
}

// startActStill is actStill for an open changeover, or one forced past a
// waiting position. It names the waiting positions an order still works and no
// other: a position already planned has orders made since, which Core would
// end too. Nothing new is ordered at one that waits (changeoverHolds, and the
// keeper), so while co is open the spots only such lines keep are named with
// them, as START named them. Once co is over the keeper fills those for the
// style running, and an order for a part that style runs there is the line's.
// PIN: TestChangeoverAct_AskedAgainNamesOnlyTheWaitingPositions
// PIN: TestForcedCutover_ItsActIsAskedAgainWhileAnOldOrderWorksThePosition
func (e *Engine) startActStill(co *processes.Changeover) (*protocol.ChangeoverAsk, error) {
	waiting := e.waitingTasks(co.ID)
	if len(waiting) == 0 {
		return nil, nil
	}
	origin := e.changeoverOrigin(co.ID).ID
	if origin == "" {
		return nil, nil
	}
	process, err := e.db.GetProcess(co.ProcessID)
	if err != nil {
		return nil, err
	}
	in, err := e.replanInputsOf(co)
	if err != nil {
		return nil, err
	}
	live, err := e.db.ListActiveOrdersByProcessStrict(co.ProcessID)
	if err != nil {
		return nil, err
	}
	over := co.State.IsTerminal()
	live = slices.DeleteFunc(live, func(o domain.Order) bool {
		return !actWouldEnd(&o) || (over && (o.PayloadCode == "" || in.entersWith(&o)))
	})
	clear := e.clearTasks(co, in, waiting, live)
	var lines, names []string
	for _, n := range in.nodes {
		if waiting[n.ID] != nil && clear[n.ID] == nil {
			lines = append(lines, in.positionsOf(n.CoreNodeName)...)
		}
	}
	if len(lines) == 0 {
		return nil, nil
	}
	names = append(names, lines...)
	for _, ch := range changeoverSpots(in.fromClaims, in.toClaims, in.nodes) {
		if !over && ch.keptOnlyBy(lines) {
			names = append(names, ch.spot)
		}
	}
	slices.Sort(names)
	return &protocol.ChangeoverAsk{Process: process.Name, Changeover: co.ID, Origin: origin,
		Nodes: slices.Compact(names)}, nil
}

// actWouldEnd reports whether Core's act could still do something with the
// live order o: not one it already sent home, nor one delivered, which waits
// on its confirm.
func actWouldEnd(o *domain.Order) bool {
	return o.Status != orders.StatusDelivered && !release.SentHomeIn(o.ReleaseFacts)
}

// entersWith reports whether the entering style runs o's part at o's position.
func (in *replanInputs) entersWith(o *domain.Order) bool {
	return slices.ContainsFunc(in.nodes, func(n processes.Node) bool {
		return o.ProcessNodeID != nil && n.ID == *o.ProcessNodeID &&
			slices.ContainsFunc(in.toClaims, func(c processes.NodeClaim) bool {
				return c.PayloadCode == o.PayloadCode && slices.Contains(c.Positions(), n.CoreNodeName)
			})
	})
}

// keptOnlyBy reports whether every line that keeps or kept the spot is one of
// lines.
func (ch spotChange) keptOnlyBy(lines []string) bool {
	for _, c := range []*processes.NodeClaim{ch.keeper, ch.leaver} {
		if c != nil && !slices.Contains(lines, c.CoreNodeName) {
			return false
		}
	}
	return true
}

// startActTaken is Core's OK to a START's act: a refusal of an earlier one is
// no longer said on the positions still waiting (startActRefused).
// PIN: TestChangeoverAct_ARefusalsNoteGoesWithTheNextAnswer
func (e *Engine) startActTaken(coID int64) {
	for _, t := range e.waitingTasks(coID) {
		if strings.HasPrefix(t.SkipNote, actRefusedSaid) {
			e.noteWaiting(map[int64]*processes.NodeTask{t.ProcessNodeID: t}, "")
		}
	}
}
