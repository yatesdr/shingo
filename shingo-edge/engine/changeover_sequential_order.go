// changeover_sequential_order.go: a sequential pair's changeover legs, in the
// order the release gate already requires.

package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// The pulling side's leg waits for the other side's. On a sequential pair the
// release of the pulling position moves the line onto its partner, so the
// release gate (flipTargetReady) refuses it until the partner's changeover leg
// has delivered. The pulling side's leg is created then, not at START: Core
// claims a leg's pickup bins at dispatch, so a leg parked at its wait would
// hold bins the partner may need. A partner's failure creates nothing; its
// retried leg's delivery does (created before the retry, the pulling leg would
// claim its bins ahead of it). The held task keeps its state with no order, so
// it reads as a swap still to request, and an Edge that stops before creating
// the leg leaves it so for the operator's REQUEST on the node.
// PIN: TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery, TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers

// pullingSideHeld reports whether action is the pulling side of a sequential
// pair whose partner's leg, created by this plan, has not delivered. plan is
// the whole plan; the partner's leg is read after its action was applied.
func (e *Engine) pullingSideHeld(co *processes.Changeover, plan changeover.Plan, action changeover.NodeAction) bool {
	partner, ok := e.sequentialPartnerToHoldFor(action)
	if !ok {
		return false
	}
	partnerPlanned := false
	for _, a := range plan.Actions {
		if a.NodeID == partner.ID && a.Err == nil && a.SupplyOrder != nil &&
			a.Situation == string(SituationSwap) {
			partnerPlanned = true
		}
	}
	return partnerPlanned && e.partnerLegUndelivered(co, partner)
}

// partnerLegUndelivered reports whether partner's task in co has a
// next-material leg that has not delivered: what holds the pulling side's leg,
// at START (pullingSideHeld) and at a Retry (ReplanChangeoverNode).
func (e *Engine) partnerLegUndelivered(co *processes.Changeover, partner *processes.Node) bool {
	task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, partner.ID)
	if err != nil || task == nil || task.NextMaterialOrderID == nil {
		return false
	}
	o, err := e.db.GetOrder(*task.NextMaterialOrderID)
	return err == nil && o != nil && o.Status != orders.StatusDelivered && o.Status != orders.StatusConfirmed
}

// sequentialPartnerToHoldFor resolves the partner of a swap action on the
// pulling side of a sequential pair: the action's node pulls, its partner does
// not. ok=false for anything else.
func (e *Engine) sequentialPartnerToHoldFor(action changeover.NodeAction) (*processes.Node, bool) {
	if action.Err != nil || action.SupplyOrder == nil || action.Situation != string(SituationSwap) {
		return nil, false
	}
	node, err := e.db.GetProcessNode(action.NodeID)
	if err != nil || node == nil {
		return nil, false
	}
	claim := e.claimAtNode(node)
	if claim.ABPartner() == "" {
		return nil, false
	}
	partner := e.processNodeByCore(node.ProcessID, claim.PairedCoreNode)
	if partner == nil {
		return nil, false
	}
	own, oErr := e.db.GetProcessNodeRuntime(node.ID)
	other, pErr := e.db.GetProcessNodeRuntime(partner.ID)
	if oErr != nil || pErr != nil || own == nil || other == nil || !own.ActivePull || other.ActivePull {
		return nil, false
	}
	return partner, true
}

// createHeldPullingLeg is heldLegAfterDelivery on the status event, for an
// order whose status is not Core's versioned word (an older Core's): its
// delivered or confirmed. A versioned order's runs from Core's order.delivered
// instead (onDeliveredMessage), the message that carries the delivery, so a
// status the Edge learns late or twice cannot make the leg.
func (e *Engine) createHeldPullingLeg(changed OrderStatusChangedEvent) {
	switch protocol.Status(changed.NewStatus) {
	case orders.StatusDelivered, orders.StatusConfirmed:
	default:
		return
	}
	if changed.ProcessNodeID == nil || e.statusIsCoresWord(changed.OrderID) {
		return
	}
	e.heldLegAfterDelivery(changed.OrderID, changed.ProcessNodeID, changed.NewStatus)
}

// heldLegAfterDelivery creates the held pulling side's leg when its partner's
// changeover leg delivers: its current next-material leg, so a retried
// partner's delivery counts and a failed one does not, nor one Core sent home
// (redirectedOffItsTask). The leg is planned again
// from the held task alone: its claims, its situation, the pulling bit as the
// start read it, and the two styles' tooling. The task is left alone unless it
// still has no order and is in the state the start created it in, and while
// the changeover is cancelling.
// PIN: TestSequentialChangeover_APartnerDeliveredWhileItsChangeoverIsCancellingMakesNoLeg
func (e *Engine) heldLegAfterDelivery(orderID int64, processNodeID *int64, why string) {
	if processNodeID == nil {
		return
	}
	node, err := e.db.GetProcessNode(*processNodeID)
	if err != nil || node == nil {
		return
	}
	co, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil || co == nil || co.State == domain.ChangeoverCancelling {
		return
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	if err != nil || task == nil || task.NextMaterialOrderID == nil || *task.NextMaterialOrderID != orderID ||
		e.redirectedOffItsTask(orderID, task, node) {
		return
	}
	claim := e.claimAtNode(node)
	if claim.ABPartner() == "" {
		return
	}
	pulling := e.processNodeByCore(node.ProcessID, claim.PairedCoreNode)
	if pulling == nil {
		return
	}
	held, err := e.db.GetChangeoverNodeTaskByNode(co.ID, pulling.ID)
	if err != nil || held == nil || held.NextMaterialOrderID != nil || held.OldMaterialReleaseOrderID != nil ||
		held.Situation != string(SituationSwap) || held.State != domain.NodeTaskSwapRequired {
		return
	}
	action, ok := e.planHeldPullingLeg(co, held, pulling.CoreNodeName, node.CoreNodeName)
	if !ok {
		return
	}
	log.Printf("changeover: %s's leg is created now that %s's leg %d is %s", pulling.CoreNodeName,
		node.CoreNodeName, orderID, why)
	e.applyNodeAction(held, action)
}

// planHeldPullingLeg plans the held task's action as the start would have.
func (e *Engine) planHeldPullingLeg(co *processes.Changeover, held *processes.NodeTask, pullingCore, partnerCore string) (changeover.NodeAction, bool) {
	if held.FromClaimID == nil || held.ToClaimID == nil || co.FromStyleID == nil {
		return changeover.NodeAction{}, false
	}
	from, fErr := e.db.GetStyleNodeClaim(*held.FromClaimID)
	to, tErr := e.db.GetStyleNodeClaim(*held.ToClaimID)
	fromClaims, fcErr := e.db.ListStyleNodeClaims(*co.FromStyleID)
	toClaims, tcErr := e.db.ListStyleNodeClaims(co.ToStyleID)
	nodes, nErr := e.db.ListProcessNodesByProcess(co.ProcessID)
	if fErr != nil || tErr != nil || fcErr != nil || tcErr != nil || nErr != nil || from == nil || to == nil {
		log.Printf("changeover: %s's held leg cannot be planned: the claims or nodes cannot be read", pullingCore)
		return changeover.NodeAction{}, false
	}
	diff := ChangeoverNodeDiff{CoreNodeName: pullingCore, Situation: SituationSwap, FromClaim: from, ToClaim: to}
	plan := BuildChangeoverPlan([]ChangeoverNodeDiff{diff}, nodes, e.cfg.AutoConfirm(),
		map[string]bool{pullingCore: true, partnerCore: false}, planToolingChangeover(fromClaims, toClaims, e.nodeStateAt(co.ProcessID)),
		e.changeoverPlaces(fromClaims, toClaims))
	if len(plan.Actions) != 1 || plan.Actions[0].Err != nil {
		log.Printf("changeover: %s's held leg did not plan: %+v", pullingCore, plan.Actions)
		return changeover.NodeAction{}, false
	}
	return plan.Actions[0], true
}

// processNodeByCore is the process's node named coreNode, nil when none.
func (e *Engine) processNodeByCore(processID int64, coreNode string) *processes.Node {
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return nil
	}
	if n := findNodeByCoreName(nodes, coreNode); n != nil {
		cp := *n
		return &cp
	}
	return nil
}
