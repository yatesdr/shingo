package engine

import (
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/orders"
)

// followOnOnPickup is Robot 3's one trigger: when a complex leg of a pair lifts
// the carrier off a position behind an index press's front that no leg of the
// pair sets down on, it orders that position its next carrier
// (carrierToPosition), on the lifting leg's origin, which the pair's plan
// counted. The pair's stored steps decide (followOnPositions), not the refill
// setting, so an edit between dispatch and lift neither doubles nor starves the
// back. It orders once: under the cell's lock, tried and not waited for
// (this runs in the message handler), and only when nothing already places a
// carrier there (LiveOrderPlacing, unreadable counting as placing); a miss is
// logged, and Core brings the back its bin as it sends the next swap. The claim is read target first.
// PIN: TestRobot3_TheStepsDecideNotTheSetting, TestRobot3_RobotTwosLiftOrdersTheBackItsCarrierOnce
func (e *Engine) followOnOnPickup(order *domain.Order, location string) {
	if order == nil || order.ProcessNodeID == nil || location == "" || order.OrderType != protocol.OrderTypeComplex {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil || node == nil {
		return
	}
	process, err := e.db.GetProcess(node.ProcessID)
	if err != nil || process == nil {
		return
	}
	claim := e.db.ResolveNodeClaim(process, node, store.TargetStyleFirst)
	if claim == nil || !slices.Contains(claim.DependentPositions(), location) {
		return
	}
	legs := e.pairSteps(order)
	if len(followOnPositions([]string{location}, legs...)) == 0 {
		return
	}
	// At a changing position (changingTask) only the changeover's own legs,
	// the pair its task links, whose plan counts their follow-ons, make one,
	// and none while the changeover is cancelling (its row).
	// PIN: TestRobot3_AChangingPositionGetsOnlyTheChangeoversFollowOn
	if task, co := e.changingTask(node); task != nil && (!taskLinksLeg(task, order) || co.State == domain.ChangeoverCancelling) {
		e.logFn("follow-on: order %d lifted %s, but %s is changing in changeover %d — no carrier made",
			order.ID, location, claim.CoreNodeName, task.ProcessChangeoverID)
		return
	}
	mu := e.cellLockFor(claim)
	if !mu.TryLock() {
		e.logFn("follow-on: order %d lifted %s, but %s's cell is being decided (its lock is held) — "+
			"no carrier made; Core brings %s one for the next swap", order.ID, location, claim.CoreNodeName, location)
		return
	}
	defer mu.Unlock()
	placing, err := e.db.LiveOrderPlacing(location)
	if err != nil {
		e.logFn("follow-on: order %d lifted %s: what is coming there cannot be read (%v) — no carrier made",
			order.ID, location, err)
		return
	}
	if placing != orders.PlacingNone {
		e.debugFn("follow-on: order %d lifted %s; a carrier is already coming there", order.ID, location)
		return
	}
	made, err := e.carrierToPosition(node.ID, claim, location, 1, e.liftingLegOrigin(order))
	if err != nil {
		e.logFn("follow-on: order %d lifted %s: the next carrier could not be ordered: %v", order.ID, location, err)
		return
	}
	e.logFn("follow-on: order %d lifted %s at %s; order %d brings it its next carrier (Robot %d)",
		order.ID, location, claim.CoreNodeName, made.ID, claim.RefillBy.RobotNumber())
}

// pairSteps is a leg's stored steps and its sibling's, the pair whose set-downs
// followOnPositions reads. A leg or sibling whose steps cannot be read adds
// none: a set-down it might have made is then unseen, and only a position no
// readable leg places on is owed.
func (e *Engine) pairSteps(order *domain.Order) [][]protocol.ComplexOrderStep {
	ids := []int64{order.ID}
	if order.SiblingOrderID != nil {
		ids = append(ids, *order.SiblingOrderID)
	}
	var legs [][]protocol.ComplexOrderStep
	for _, id := range ids {
		raw, err := e.db.GetOrderStepsJSON(id)
		if err != nil {
			continue
		}
		if steps, err := decodeSteps(raw); err == nil {
			legs = append(legs, steps)
		}
	}
	return legs
}
