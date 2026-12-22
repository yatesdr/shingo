package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// operator_cancel_request.go: an order sent for a line that Core has not taken
// (domain.Order.AwaitsCore). coreWaitAt is the one reading of it: the line's
// card says SENT, WAITING FOR CORE by it, a second REQUEST is answered by it
// (alreadySent), and the card's CANCEL acts by it (CancelRequest).

// Why the card offers no CANCEL while an order waits for Core to take it.
const (
	waitIsChangeovers = "It is the changeover's: only CANCEL on the changeover calls it off"
	waitRobotMoving   = "A robot is already moving for this line, so it cannot be called off here"
)

// coreWaitAt reads a node's rows for an order working its line that Core has
// not taken: what the card says of it, and what its CANCEL calls off: every
// order working the line (worksTheCell). A bin on its way to another of the
// line's positions is no part of its request, and stays. A pair with one leg
// taken reads as the pair neither of whose legs was: Core moves no robot for
// half a pair (coordinatedPairLegs). No CANCEL once a robot has moved, nor for
// a leg task links, which the changeover's own CANCEL calls off. Nil when no
// such order works the line, and at a loader, whose orders are Core's.
// PIN: TestCoreWait_WhatTheCardSays, TestCancelRequest_CallsOffWhatCoreHasNotTaken
// PIN: TestCancelRequest_LeavesTheBackItsBin
func coreWaitAt(claim *processes.NodeClaim, nodeID int64, rows []domain.Order, task *processes.NodeTask) (*domain.CoreWait, []domain.Order) {
	if claim == nil || claim.IsLoaderNode() {
		return nil, nil
	}
	links := task != nil && task.Situation != string(domain.SituationUnchanged)
	var legs []domain.Order
	awaits, changeover, moving := false, false, false
	for i := range rows {
		o := &rows[i]
		if o.ProcessNodeID == nil || *o.ProcessNodeID != nodeID || !worksTheCell(o, claim) {
			continue
		}
		legs = append(legs, *o)
		awaits = awaits || o.AwaitsCore()
		changeover = changeover || (links && taskLinksLeg(task, o))
		moving = moving || protocol.ChangeoverStartActionFor(o.Status) != protocol.ChangeoverStartCancel
	}
	switch {
	case !awaits:
		return nil, nil
	case changeover:
		return &domain.CoreWait{Why: waitIsChangeovers}, nil
	case moving:
		return &domain.CoreWait{Why: waitRobotMoving}, nil
	}
	return &domain.CoreWait{CanCancel: true}, legs
}

// cardCoreWait is coreWaitAt for the card, which acts on no order.
func cardCoreWait(claim *processes.NodeClaim, nodeID int64, rows []domain.Order, task *processes.NodeTask) *domain.CoreWait {
	wait, _ := coreWaitAt(claim, nodeID, rows, task)
	return wait
}

// alreadySentError answers a REQUEST at a line whose last one Core has not
// taken: the first press is saved and goes up when Core answers, so nothing is
// sent. A notice, not an error (Advisory).
type alreadySentError struct{ node string }

func (e *alreadySentError) Error() string  { return e.node + ": already sent, waiting for Core" }
func (e *alreadySentError) Advisory() bool { return true }

// alreadySent is alreadySentError when an order working node's line waits for
// Core to take it (coreWaitAt), else nil: the caller's own refusal stands, and
// it does too when the rows cannot be read.
func (e *Engine) alreadySent(node *processes.Node, claim *processes.NodeClaim) error {
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		log.Printf("[request] node %s: could not read its orders for one Core has not taken: %v", node.Name, err)
		return nil
	}
	if wait, _ := coreWaitAt(claim, node.ID, rows, nil); wait == nil {
		return nil
	}
	return &alreadySentError{node: node.Name}
}

// requestTakenError answers a CANCEL that found nothing waiting for Core: the
// order was taken, or had ended, since the card was drawn. A notice.
type requestTakenError struct{ node string }

func (e *requestTakenError) Error() string {
	return e.node + ": nothing here is waiting for Core any more, so nothing was cancelled"
}
func (e *requestTakenError) Advisory() bool { return true }

// CancelRequest is the CANCEL on a card that reads SENT, WAITING FOR CORE: it
// calls off the orders coreWaitAt names and returns how many. Core hears each
// cancel (AskCancel): an order Core has not taken ends here at the tap, and a
// pair's taken leg when Core's word ends it. It is a person's cancel, as the
// Orders page's is, so auto-reorder does not ask again until a REQUEST or a
// restart. Under the cell's lock, as REQUEST is, so it never meets a request
// with one leg made.
// PIN: TestCancelRequest_CallsOffWhatCoreHasNotTaken, TestCancelRequest_AtAKeepStagedLine
func (e *Engine) CancelRequest(nodeID int64) (int, error) {
	node, _, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return 0, err
	}
	cellMu := e.cellLockFor(claim)
	cellMu.Lock()
	defer cellMu.Unlock()
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		return 0, fmt.Errorf("orders of %s: %w", node.Name, err)
	}
	// The task as the card's view reads it, so the two agree on a changeover's leg.
	var task *processes.NodeTask
	g := newGuardReads(node)
	if co := g.changeover(e); co != nil {
		if task, err = g.taskAt(e, co); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("the changeover's task at %s: %w", node.Name, err)
		}
	}
	wait, legs := coreWaitAt(claim, node.ID, rows, task)
	switch {
	case wait == nil:
		return 0, &requestTakenError{node: node.Name}
	case !wait.CanCancel:
		return 0, fmt.Errorf("%s: %s", node.Name, wait.Why)
	}
	for i := range legs {
		err := e.orderMgr.AskCancel(legs[i].ID, ordermgr.CancelAsk{By: domain.CancelByPerson})
		if o, rerr := e.db.GetOrder(legs[i].ID); err != nil && rerr == nil && ordermgr.IsTerminal(o.Status) {
			continue // its partner's end ended it, or Core's word did
		}
		if err != nil {
			return i, fmt.Errorf("cancel order %d: %w", legs[i].ID, err)
		}
	}
	return len(legs), nil
}
