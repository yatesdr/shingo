package engine

import (
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// changeover_old_orders.go: which orders a changeover is still clearing from
// the positions it changes. One function answers it (oldOrdersOf): the RELEASE
// doors refuse such an order (release G10), the tile and the Orders page offer
// it none (service StationService.oldOrders), and Core's act asked again names
// its position (startActStill).

// oldOrders is what a changeover is still clearing; the zero value is nothing.
type oldOrders struct {
	// at is each order it clears, by id, with the position the order is at.
	at map[int64]string
	// lines is every position of the lines those orders work, and waiting those
	// of them whose own position still waits: nothing new is ordered there.
	lines, waiting []string
	// in and origin are co's inputs and its episode, read to decide.
	in     *replanInputs
	origin string
}

// oldOrdersOf is the orders among live, each of co's process, that co is still
// clearing from a position it changes: it works the line there, is not co's
// own, and the act could still end it (actWouldEnd). At a position that waits
// every such order counts; at one gone over (switched, or passed by a cutover)
// only one made before START for a part the entering style does not run there;
// at one already ordered for, none. Nothing for no changeover, one cancelled or
// being cancelled, and one with no episode, whose orders cannot be told apart.
// What the rows in hand rule out costs no read.
// PIN: TestOldOrders_WhatAChangeoverStillClears
func (e *Engine) oldOrdersOf(co *processes.Changeover, live []domain.Order) (oldOrders, error) {
	if co == nil || (co.State != domain.ChangeoverActive && co.State != domain.ChangeoverCompleted) {
		return oldOrders{}, nil
	}
	over := co.State.IsTerminal()
	leftBefore := func(o *domain.Order) bool { return o.PayloadCode != "" && !o.CreatedAt.After(co.StartedAt) }
	live = slices.Clone(live)
	live = slices.DeleteFunc(live, func(o domain.Order) bool {
		return o.ProcessNodeID == nil || !actWouldEnd(&o) || (over && !leftBefore(&o))
	})
	if len(live) == 0 {
		return oldOrders{}, nil
	}
	tasks, err := e.db.ListChangeoverNodeTasks(co.ID)
	if err != nil {
		return oldOrders{}, err
	}
	waits := map[int64]bool{} // by process node: a position still to clear, true while it waits
	for i := range tasks {
		t := &tasks[i]
		live = slices.DeleteFunc(live, func(o domain.Order) bool { return taskLinksLeg(t, &o) })
		switch {
		case t.Situation == string(domain.SituationUnchanged):
		case t.State == domain.NodeTaskWaiting:
			waits[t.ProcessNodeID] = !over
		case domain.IsNodeTaskStateTerminal(t.State, t.Situation):
			waits[t.ProcessNodeID] = false
		}
	}
	if len(live) == 0 || len(waits) == 0 {
		return oldOrders{}, nil
	}
	origin, err := e.db.GetChangeoverOriginID(co.ID)
	if err != nil || origin == "" {
		return oldOrders{}, err
	}
	in, err := e.replanInputsOf(co)
	if err != nil {
		return oldOrders{}, err
	}
	old := oldOrders{at: map[int64]string{}, in: in, origin: origin}
	for _, n := range in.nodes {
		waiting, clears := waits[n.ID]
		if !clears {
			continue
		}
		line, found := in.positionsOf(n.CoreNodeName), false
		for i := range live {
			o := &live[i]
			at := in.nodeNameOf(o)
			if o.OriginID == origin || !slices.Contains(line, at) || !in.worksTheLine(o, at) ||
				(!waiting && (!leftBefore(o) || in.entersWith(o))) {
				continue
			}
			old.at[o.ID], found = at, true
		}
		if found {
			old.lines = append(old.lines, line...)
			if waiting {
				old.waiting = append(old.waiting, line...)
			}
		}
	}
	return old, nil
}

// OldOrdersAt is oldOrdersOf's orders with their positions, for the board
// (service StationService).
func (e *Engine) OldOrdersAt(co *processes.Changeover, live []domain.Order) (map[int64]string, error) {
	old, err := e.oldOrdersOf(co, live)
	return old.at, err
}

// actWouldEnd reports whether Core's act could still do something with the
// live order o: not one it already sent home, nor one delivered, which waits
// on its confirm.
func actWouldEnd(o *domain.Order) bool {
	return !protocol.IsTerminal(o.Status) && o.Status != orders.StatusDelivered && !release.SentHomeIn(o.ReleaseFacts)
}

// nodeNameOf is the core node name of o's process node, "" when the process has
// no such node.
func (in *replanInputs) nodeNameOf(o *domain.Order) string {
	for _, n := range in.nodes {
		if o.ProcessNodeID != nil && n.ID == *o.ProcessNodeID {
			return n.CoreNodeName
		}
	}
	return ""
}

// entersWith reports whether the entering style runs o's part at o's position.
func (in *replanInputs) entersWith(o *domain.Order) bool {
	at := in.nodeNameOf(o)
	return at != "" && slices.ContainsFunc(in.toClaims, func(c processes.NodeClaim) bool {
		return c.PayloadCode == o.PayloadCode && slices.Contains(c.Positions(), at)
	})
}
