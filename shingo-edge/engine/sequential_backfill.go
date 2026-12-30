// sequential_backfill.go — a sequential position's Order B, the backfill.
//
// A sequential position is served by two robots one after the other: Order A
// drives to the line, waits for the station's RELEASE, lifts the old bin and
// takes it away; Order B brings the new one. B is created when the station's
// RELEASE of A at the line node goes out (ensureSequentialBackfill, from the
// release act's commit), not before, or when Core skips A because the line
// holds no bin to take away. Either followed by a stop before B was created is
// found again at start (recoverSequentialBackfills).
// PIN: TestSequentialBackfill_WhenTheSecondRobotIsCalled, TestSequentialBackfill_ASkippedRemovalMakesB, TestSequentialBackfill_ARestartBetweenTheReleaseAndB

package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/release"
	"shingoedge/store/orders"
)

// ensureSequentialBackfill creates Order B for a sequential position once its
// Order A, the position's active order, has been released at the line node or
// skipped by Core, and when it was never given one. Called for each leg whose
// release went out (Engine.commitAct), for each skipped order
// (handleNodeOrderCompleted) and once per start (recoverSequentialBackfills).
// Anything else returns with nothing made.
func (e *Engine) ensureSequentialBackfill(orderID int64) {
	order, err := e.db.GetOrder(orderID)
	if err != nil || order.ProcessNodeID == nil {
		return
	}
	skipped := order.Status == protocol.StatusSkipped
	if protocol.IsTerminal(order.Status) && !skipped {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil {
		return
	}
	runtime, err := e.db.EnsureProcessNodeRuntime(node.ID)
	if err != nil {
		return
	}

	// Only act on the active order (Order A) for this node. A start has already
	// cleared the pointer at a skipped one (store clearEndedOrderPointers).
	if active := runtime.ActiveOrderID; (active == nil && !skipped) || (active != nil && *active != order.ID) {
		return
	}
	// Don't create backfill if one already exists
	if runtime.StagedOrderID != nil {
		return
	}
	// Nor if A was ever given one (its link to B): a B that ended early, which
	// clears the position's pointer to it, is not made again at the next start.
	if order.SiblingOrderID != nil {
		return
	}

	claim := e.claimAtNode(node)
	if claim == nil || claim.SwapMode != protocol.SwapModeSequential {
		return
	}
	// A changing position (changingTask) gets no Order B: B would bring the
	// outgoing claim's carrier, and the changeover's own legs bring the
	// incoming one.
	// PIN: TestSequentialBackfill_AChangingPositionGetsNone
	if task, _ := e.changingTask(node); task != nil {
		log.Printf("sequential backfill: no Order B for node %s — it is changing in changeover %d",
			node.Name, task.ProcessChangeoverID)
		return
	}
	planA, ok := e.orderSteps(order)
	at := waitBeforeLift(planA, claim.CoreNodeName)
	if !ok || at < 0 || (!skipped && !releasedThrough(order, at)) {
		return // not a removal, or not released at the line yet
	}

	// One position, one inbound carrier: a steady-state Order A only removes,
	// so B is its refill, but a changeover's Order A brings the new carrier
	// back itself and a B beside it would hold the slot for ever. The guard
	// reads what A does (orderRefillsNodeItself); an unreadable plan skips the
	// mint, since a waiting position costs less than a deadlock.
	// PIN: TestSequentialChangeover_OnePositionGetsOneCarrier, TestSequentialSteadyState_RemovalStillMintsTheBackfill
	if e.orderRefillsNodeItself(order, claim.CoreNodeName) {
		log.Printf("sequential backfill: no Order B for node %s — Order A %d already brings %s its replacement",
			node.Name, order.ID, claim.CoreNodeName)
		return
	}

	if err := requireInboundSource(node, claim); err != nil {
		log.Printf("sequential backfill: no Order B: %v", err)
		return
	}
	steps := BuildSequentialBackfillSteps(claim)
	nodeID := node.ID
	// Attributed to the demand that produced Order A, whose plan counted this
	// order as its follow-on (SwapDispatch.FollowOns): it carries A's own
	// origin (liftingLegOrigin), not the cell's open episode, which would count
	// a rerequest on every healthy cycle.
	// PIN: TestSequentialBackfill_IsCountedAndCarriesItsRemovalsOrigin
	orderB, err := e.orderMgr.CreateComplexOrder(&nodeID, 1, claim.CoreNodeName, claim.CoreNodeName, steps,
		e.liftingLegOrigin(order)) // delivery_node = CoreNodeName → resets UOP
	if err != nil {
		log.Printf("sequential backfill for node %s: %v", node.Name, err)
		return
	}
	if err := e.db.SetProcessNodeRuntimeStagedOrder(nodeID, &orderB.ID); err != nil {
		log.Printf("update runtime orders for node %d: %v", nodeID, err)
	}
	// A failed link is logged and the act goes on: B exists and is on its way.
	// The link is what keeps a start from making a second B after this one
	// ends (the SiblingOrderID guard above).
	// PIN: TestSequentialBackfill_ACancelledBIsNotMadeAgainAtAStart
	if err := e.db.LinkOrderSiblings(order.ID, orderB.ID); err != nil {
		log.Printf("link sequential siblings %d↔%d: %v", order.ID, orderB.ID, err)
	}
	log.Printf("sequential backfill: created Order B %d for node %s (Order A %d is %s)", orderB.ID, node.Name, order.ID, order.Status)
}

// waitBeforeLift is the number of the station wait in front of a plan's lift at
// line: the last one at line before the first lift there, -1 for none.
func waitBeforeLift(steps []protocol.ComplexOrderStep, line string) int {
	at, waits := -1, 0
	for _, s := range steps {
		if s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) {
			if s.Node == line {
				at = waits
			}
			waits++
			continue
		}
		if s.Action == protocol.ActionPickup && s.Node == line {
			break
		}
	}
	return at
}

// releasedThrough reports whether an order's release of its station wait at has
// gone out: its sent intent is for that wait or a later one, or Core has since
// staged it at a later station wait (which consumes the intent,
// release.Intent.OnStaged).
func releasedThrough(o *orders.Order, at int) bool {
	if in, err := release.DecodeIntent(o.ReleaseIntent); err == nil && in != nil && in.Sent() && in.StationWait >= at {
		return true
	}
	return o.StationWait != nil && *o.StationWait > at
}

// recoverSequentialBackfills is ensureSequentialBackfill once at start, for
// every position with an active order and no Order B (the release of a
// sequential Order A went out and the Edge stopped before B was created), and
// for every skipped order whose demand is still open and nothing followed (Core
// skipped A, and the same stop). Its cost is the start's only: the positions,
// one runtime row each, and one read of the skipped orders.
func (e *Engine) recoverSequentialBackfills() {
	nodes, err := e.db.ListProcessNodes()
	if err != nil {
		e.logFn("sequential backfill: read the positions at start: %v", err)
		return
	}
	for i := range nodes {
		rt, err := e.db.GetProcessNodeRuntime(nodes[i].ID)
		if err != nil || rt == nil || rt.ActiveOrderID == nil || rt.StagedOrderID != nil {
			continue
		}
		e.ensureSequentialBackfill(*rt.ActiveOrderID)
	}
	skipped, err := e.db.ListSkippedWithOpenDemand()
	if err != nil {
		e.logFn("sequential backfill: read the skipped orders at start: %v", err)
	}
	for _, id := range skipped {
		e.ensureSequentialBackfill(id)
	}
}
