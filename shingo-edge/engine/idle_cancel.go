package engine

import (
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/counters"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// idle_cancel.go: the one cancel rule. When a line has counted no part for its
// idle hour, the Edge sends back the robots parked at that line waiting on a
// person (a lone order or a whole swap pair, every live leg staged at a station
// wait this Edge authored: parkedLeg), tells Core, and holds the positions'
// auto-reorder idle until the line counts a part or a person restarts it. The
// hour starts at the latest of the last counted part, the last changeover's
// end, the line's switch turned on, the position's last restart and when the
// group parked; it stands down while a changeover is open or the counter has
// not read since boot. It runs first in reconcileDemand and writes the hold
// before it cancels (orders.Manager.AskCancel). See docs/sweeps-and-monitors.md, "Edge — the idle cancel rule".
// PIN: TestIdleCancel_TheHourSendsBackAParkedPairAndSwitchesOff, TestIdleCancel_WhatItLeavesAlone, TestIdleCancel_APartAfterTheStopEndsTheOff, TestIdleCancel_APairThatParksAtALineIdleForHours

// idleCancelLines is the rule's pass over every line the poll reads.
func (e *Engine) idleCancelLines() {
	points, err := e.db.ListPolledReportingPoints()
	if err != nil {
		e.logFn("idle-cancel: read the lines' counters: %v — this pass cancels nothing", err)
		return
	}
	now := e.reconcilerClock().Now()
	idle := e.cfg.IdleCancelAfter()
	for i := range points {
		e.idleCancelLine(&points[i], now, idle)
	}
}

// idleCancelLine is the rule for one line: end the rule's idle holds a counted
// part has passed, make Core's the rule's at a line stopped for its hour
// (takeIdleHolds), then, if the line has been idle its hour, send back what is
// parked there.
func (e *Engine) idleCancelLine(rp *counters.ReportingPoint, now time.Time, idle time.Duration) {
	if rp.LastPollAt == nil {
		return // never read: no clock yet
	}
	part := *rp.LastPollAt
	e.endIdleOffs(rp.ProcessID, rp.LastPartAt, now, idle)
	if !e.stationHealth.readSinceBoot(rp.PLCName, rp.TagName) {
		return
	}
	if rp.LastPartAt != nil && now.Sub(*rp.LastPartAt) >= idle {
		e.takeIdleHolds(rp.ProcessID, *rp.LastPartAt)
	}
	if now.Sub(part) < idle {
		return
	}
	open, lastEnd, err := processes.ChangeoverBounds(e.db.DB, rp.ProcessID)
	if err != nil {
		e.logFn("idle-cancel: process %d: read its changeovers: %v — this pass cancels nothing", rp.ProcessID, err)
		return
	}
	if open {
		return
	}
	since := latest(part, lastEnd)
	if now.Sub(since) < idle {
		return
	}
	rows, err := storeorders.ListActiveStrictByProcess(e.db.DB, rp.ProcessID)
	if err != nil {
		e.logFn("idle-cancel: process %d: read its live orders: %v — this pass cancels nothing", rp.ProcessID, err)
		return
	}
	parked := parkedGroups(rows)
	if len(parked) == 0 {
		return
	}
	p, err := e.db.GetProcess(rp.ProcessID)
	if err != nil || p == nil {
		e.logFn("idle-cancel: process %d: read its switch: %v — this pass cancels nothing", rp.ProcessID, err)
		return
	}
	if f := p.AutoReorderLastFlip; f != nil && f.TurnedOn {
		since = latest(since, f.At) // a person turned the line on
	}
	var groups []parkedGroup
	for _, g := range parked {
		if now.Sub(latest(since, g.stagedAt)) >= idle {
			groups = append(groups, g) // parked past its hour; robots that arrived within it wait
		}
	}
	if len(groups) == 0 {
		return
	}
	nodes, err := e.db.ListProcessNodesByProcess(rp.ProcessID)
	if err != nil {
		e.logFn("idle-cancel: process %d: read its positions: %v — this pass cancels nothing", rp.ProcessID, err)
		return
	}
	byID := make(map[int64]*processes.Node, len(nodes))
	for i := range nodes {
		byID[nodes[i].ID] = &nodes[i]
	}
	for _, g := range groups {
		node := byID[g.position]
		if node == nil {
			continue
		}
		e.sendBackParked(rp.ProcessID, node, g, since, now, idle)
	}
}

// idleOffWatch is when the rule looks for its own holds to end at a line:
// pending while one may wait there for a part (from a start, and from each
// send-back, until the line is seen running), and the last part it looked at.
// A line running past its last look holds none: the rule wrote each at a
// moment the line had counted nothing for its hour, and a part since then has
// ended it (EndIdleHolds).
type idleOffWatch struct {
	checked time.Time
	pending bool
}

// endIdleOffs ends the idle rule's holds at a line its last counted part has
// passed (processes.EndIdleHolds); Core's give-up is not the rule's until the
// line has stopped (takeIdleHolds). It runs the statement once per line after a
// start, then only where a hold of the rule's may still wait and the line has
// counted since the last look.
func (e *Engine) endIdleOffs(processID int64, lastPart *time.Time, now time.Time, idle time.Duration) {
	if lastPart == nil {
		return // no part counted since this clock began: nothing has restarted
	}
	v, seen := e.idleOffs.Load(processID)
	w, _ := v.(idleOffWatch)
	if seen && (!w.pending || !lastPart.After(w.checked)) {
		return
	}
	n, err := processes.EndIdleHolds(e.db.DB, processID, *lastPart)
	if err != nil {
		e.logFn("idle-cancel: process %d: end its idle holds: %v", processID, err)
		return
	}
	if n > 0 {
		e.logFn("idle-cancel: process %d counted a part after its idle holds were set: %d ended", processID, n)
		e.nudgeBoards()
	}
	e.idleOffs.Store(processID, idleOffWatch{checked: *lastPart, pending: now.Sub(*lastPart) >= idle})
}

// noteIdleHold marks a line as holding an idle hold of the rule's, which the
// next part it counts ends (endIdleOffs).
func (e *Engine) noteIdleHold(processID int64) {
	v, _ := e.idleOffs.Load(processID)
	w, _ := v.(idleOffWatch)
	w.pending = true
	e.idleOffs.Store(processID, w)
}

// takeIdleHolds makes Core's give-ups at a line the rule's own, the line having
// counted no part for its hour (its last was lastPart) with its counter read:
// from here the next part it counts ends them, whether this station is running
// then or not. Core may give up at a line that runs on, and a part there ends
// nothing; a line this station could not read, or that ran while it was off,
// has not been seen stopped.
// PIN: TestIdleCancel_CoresGiveUpAcrossARestart, TestIdleCancel_APartAfterTheStopEndsTheOff
func (e *Engine) takeIdleHolds(processID int64, lastPart time.Time) {
	n, err := processes.TakeIdleHolds(e.db.DB, processID, lastPart)
	if err != nil {
		e.logFn("idle-cancel: process %d: take Core's give-ups at its stop: %v", processID, err)
		return
	}
	if n > 0 {
		e.logFn("idle-cancel: process %d has stopped: %d of Core's give-up(s) there end at the next part it counts", processID, n)
		e.noteIdleHold(processID)
	}
}

// sendBackParked sends back one parked group at node, the line silent since
// since. Under the position's release lock and its cell lock, it reads the
// group and the position again: a RELEASE or a REQUEST that won the locks has
// moved a leg or stamped a restart, a leg staged again has a later arrival,
// and the group is left. Then it writes the idle hold and cancels each leg.
func (e *Engine) sendBackParked(processID int64, node *processes.Node, g parkedGroup, since, now time.Time, idle time.Duration) {
	unlock := e.lockNode(node.ID)
	defer unlock()
	cell := e.cellLockFor(&processes.NodeClaim{CoreNodeName: node.CoreNodeName})
	if !cell.TryLock() {
		e.logFn("idle-cancel: node %s: the cell is being decided (its lock is held) — this pass sends nothing back, the next re-asks", node.Name)
		return
	}
	defer cell.Unlock()

	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil {
		e.logFn("idle-cancel: node %s: read its runtime row: %v — nothing sent back", node.Name, err)
		return
	}
	since = latest(since, rt.AutoReorder.RestartedAt)
	for _, id := range g.orderIDs {
		o, err := e.db.GetOrder(id)
		if err != nil || !parkedLeg(o) {
			return // moved, ended or unreadable since the pass read it
		}
		since = latest(since, stagedAt(o))
	}
	if now.Sub(since) < idle {
		return // someone said go here, or the robots parked, within the hour
	}
	if _, err := processes.HoldKeeper(e.db.DB, node.ID, processes.KeeperHoldRow{Keeper: domain.KeeperAutoReorder,
		Held: domain.HoldIdle, At: now, By: domain.KeeperByIdleRule, Why: domain.IdleOffNote(idleWords(idle))}); err != nil {
		e.logFn("idle-cancel: node %s: write the idle hold: %v — nothing sent back", node.Name, err)
		return
	}
	e.noteIdleHold(processID)
	for _, id := range g.orderIDs {
		if err := e.orderMgr.AskCancel(id, ordermgr.CancelAsk{Reason: protocol.CancelReasonLineIdle, Actor: protocol.CancelActorEdge}); err != nil {
			e.logFn("idle-cancel: node %s: cancel order %d: %v", node.Name, id, err)
			continue
		}
		e.logFn("idle-cancel: node %s: order %d sent back — nothing has happened at the line since %s (its last part, changeover end, restart or the robots' arrival)",
			node.Name, id, since.Format(time.RFC3339))
	}
	e.nudgeBoards()
}

// parkedGroup is a lone order or a swap pair the rule may send back: every
// live leg parked (parkedLeg), all at one position. stagedAt is the latest
// arrival among its legs (zero for a leg staged before the column existed).
type parkedGroup struct {
	position int64
	orderIDs []int64
	stagedAt time.Time
}

// parkedGroups groups a line's live orders by their swap link and keeps the
// groups whose every live leg is parked at one position. A partner that has
// ended is not in rows and does not hold its leg back.
func parkedGroups(rows []storeorders.Order) []parkedGroup {
	byID := make(map[int64]*storeorders.Order, len(rows))
	for i := range rows {
		byID[rows[i].ID] = &rows[i]
	}
	partner := map[int64]int64{}
	for i := range rows {
		o := &rows[i]
		if o.SiblingOrderID == nil {
			continue
		}
		if _, live := byID[*o.SiblingOrderID]; live {
			partner[o.ID], partner[*o.SiblingOrderID] = *o.SiblingOrderID, o.ID
		}
	}
	seen := map[int64]bool{}
	var out []parkedGroup
	for i := range rows {
		o := &rows[i]
		if seen[o.ID] {
			continue
		}
		legs := []*storeorders.Order{o}
		seen[o.ID] = true
		if p, ok := partner[o.ID]; ok && !seen[p] {
			legs = append(legs, byID[p])
			seen[p] = true
		}
		g, ok := parkedGroupOf(legs)
		if ok {
			out = append(out, g)
		}
	}
	return out
}

// parkedGroupOf is legs as one group when every leg is parked at one position,
// its orders in id order: the rows come newest first by a created_at kept to
// the second, so the pass's cancels went in either order by whether the legs'
// creation straddled a second (TestCancelDoorPin_IdleRule).
func parkedGroupOf(legs []*storeorders.Order) (parkedGroup, bool) {
	var g parkedGroup
	for _, o := range legs {
		if !parkedLeg(o) || o.ProcessNodeID == nil {
			return parkedGroup{}, false
		}
		if g.position != 0 && g.position != *o.ProcessNodeID {
			return parkedGroup{}, false
		}
		g.position = *o.ProcessNodeID
		g.orderIDs = append(g.orderIDs, o.ID)
		g.stagedAt = latest(g.stagedAt, stagedAt(o))
	}
	slices.Sort(g.orderIDs)
	return g, len(g.orderIDs) > 0
}

// stagedAt is when the leg's robot parked (orders.staged_at), zero when the
// row has none.
func stagedAt(o *storeorders.Order) time.Time {
	if o.StagedAt == nil {
		return time.Time{}
	}
	return *o.StagedAt
}

// parkedLeg reports whether an order is a robot parked at a station wait for a
// person's RELEASE, on a row this Edge authored: staged, at a wait Core named
// the station's, not held at a lane gate Core owns, and not released already (a
// release intent on the row is the system's wait, not a person's). A blank wait
// kind is not the station's here, though the board reads it so: it is a leg the
// boot reconcile staged with no wait named, which may be at Core's lane wait. A
// leg whose cancel is sent is not parked, or every pass until Core's word would
// write the hold again.
// PIN: TestCancelDoorPin_IdleRule, TestIdleCancel_ARobotCoreReleasedIsNotSentBack
func parkedLeg(o *storeorders.Order) bool {
	return o != nil && o.Status == protocol.StatusStaged && o.WaitKind == protocol.WaitKindStation &&
		!o.LaneHeld && o.AuthoredBy == storeorders.AuthoredByEdge && o.ReleaseIntent == "" && !o.CancelSent
}

// latest is the later of two times; a zero time is earlier than any.
func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// idleWords is the idle hour as the board says it: "1 h", "10 min", "1 h 30 min".
func idleWords(d time.Duration) string {
	d = d.Round(time.Minute)
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h == 0:
		return fmt.Sprintf("%d min", m)
	case m == 0:
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}
