package engine

import (
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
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
// (holdStartAsk) is left to that tap.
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
		co, err := e.db.LatestProcessChangeover(procs[i].ID)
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

// actAskedAgain is a changeover's look at boot (restoreChangeoverState), at the
// ack its act is owed to, at Core's answer that the act came too late
// (AnswerExpired), and at a second CANCEL; nothing while an act of its own is
// out. One still unsent on the outbox is held in the ask book again (adoptAsk),
// so its answer is START's or CANCEL's as if no restart had come between. Then
// the changeover is decided at its one point, and its act asked again if it
// still waits on an order (actStill).
// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow, TestChangeoverStart_ItsActIsAskedAgainWhileAPositionWaits
// PIN: TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers, TestChangeoverStart_AnExpiredActIsAskedAgainWhenCoreAnswers
func (e *Engine) actAskedAgain(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil || e.actOutFor(co) {
		return
	}
	adopted := e.adoptActOnOutbox(co)
	e.changeoverPointFor(co)
	if adopted {
		log.Printf("changeover %d (%s): its act, still unsent, is held for Core's answer", co.ID, co.State)
		return
	}
	if co, err = e.db.GetProcessChangeoverByID(coID); err != nil || co == nil {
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
// while it still clears an old order (oldOrdersOf). An order the act would do
// nothing with does not count (actWouldEnd). A changeover with no episode asks
// nothing: Core could not tell its orders from the rest.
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

// startActStill is actStill for an open changeover, or one forced past an old
// order. It names the lines an old order still works and no other: a position
// already planned has orders made since, which Core would end too. (At one gone
// over it does end one made since for the style that runs: Core ends every order
// at a position it is told of but the changeover's own.) Nothing new is ordered
// where a position waits (changeoverHolds, and the keeper), so the spots only
// such lines keep are named with them, as START named them.
// PIN: TestChangeoverAct_AskedAgainNamesOnlyTheWaitingPositions
// PIN: TestForcedCutover_ItsActIsAskedAgainWhileAnOldOrderWorksThePosition
// PIN: TestChangeoverAct_ASwitchedPositionsOldOrderIsNamed
func (e *Engine) startActStill(co *processes.Changeover) (*protocol.ChangeoverAsk, error) {
	live, err := e.db.ListActiveOrdersByProcessStrict(co.ProcessID)
	if err != nil {
		return nil, err
	}
	old, err := e.oldOrdersOf(co, live)
	if err != nil || len(old.at) == 0 {
		return nil, err
	}
	process, err := e.db.GetProcess(co.ProcessID)
	if err != nil {
		return nil, err
	}
	names := old.lines
	for _, ch := range changeoverSpots(old.in.fromClaims, old.in.toClaims, old.in.nodes) {
		if ch.keptOnlyBy(old.waiting) {
			names = append(names, ch.spot)
		}
	}
	slices.Sort(names)
	return &protocol.ChangeoverAsk{Process: process.Name, Changeover: co.ID, Origin: old.origin,
		Nodes: slices.Compact(names)}, nil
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
