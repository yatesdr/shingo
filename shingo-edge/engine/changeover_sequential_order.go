// changeover_sequential_order.go: a sequential pair's changeover legs, in the
// order the release gate already requires.

package engine

import (
	"fmt"
	"log"
	"slices"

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
// the leg leaves it so for Retry on the node's row.
// PIN: TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery, TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers

// pullingSideHeld reports whether action is the pulling side of a sequential
// pair whose partner has a leg that has not delivered: one this plan created
// (its action is applied first), or one made before a side the changeover left
// out was put back to waiting (swapFilledSides).
// PIN: TestCutover_ASideLeftOutThatThePairStillRunsOnWaitsForItsPartner
func (e *Engine) pullingSideHeld(co *processes.Changeover, action changeover.NodeAction) bool {
	partner, ok := e.sequentialPartnerToHoldFor(action)
	return ok && e.partnerLegUndelivered(co, partner)
}

// partnerLegUndelivered reports whether partner's task in co has a
// next-material leg that has not delivered: what holds the pulling side's leg,
// at START (pullingSideHeld) and at a Retry (HeldForPartner).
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
	return e.partnerOffTheLine(action.NodeID)
}

// HeldForPartner is the name of the partner whose new bin changeover co's task
// t waits for: t is a swap not ordered yet, or in error, on the pulling side of
// a sequential pair whose partner's leg has not delivered. "" for any other
// task. Retry's door refuses it and its row on the Changeover page offers no
// Retry, on this one answer. The delivery orders a swap not ordered yet
// (heldLegAfterDelivery); one in error is Retry's from then on.
// PIN: TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers, TestRetry_ASideInErrorWaitsForItsPartner
func (e *Engine) HeldForPartner(co *processes.Changeover, t *processes.NodeTask) string {
	if t.Situation != string(SituationSwap) || (t.State != domain.NodeTaskSwapRequired && t.State != domain.NodeTaskError) {
		return ""
	}
	partner, ok := e.partnerOffTheLine(t.ProcessNodeID)
	if !ok || !e.partnerLegUndelivered(co, partner) {
		return ""
	}
	return partner.Name
}

// partnerOffTheLine is the partner of node nodeID on a sequential pair whose
// line pulls from the node and not from the partner; ok=false for any other.
func (e *Engine) partnerOffTheLine(nodeID int64) (*processes.Node, bool) {
	node, err := e.db.GetProcessNode(nodeID)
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

// heldLeg is the pulling side of a Sequential pair whose leg waits for its
// partner's: its task in the open changeover co, and the two sides' core nodes.
type heldLeg struct {
	co               *processes.Changeover
	task             *processes.NodeTask
	pulling, partner string
}

// heldLegAfterDelivery creates the held pulling side's leg when its partner's
// changeover leg delivers (heldLegBehind), under START's lines and from the
// rows read again there, as Retry does, so the two make one leg between them.
// The leg is planned again from the held task alone: its claims, its situation,
// the pulling bit as the start read it, and the two styles' tooling. One that
// cannot be planned stays not ordered, with the reason on its row for the
// page's Retry and Skip.
// PIN: TestRetry_AndTheHeldLegsMakerMakeOneLegBetweenThem, TestSequentialChangeover_AHeldLegThatCannotBePlannedSaysWhy
func (e *Engine) heldLegAfterDelivery(orderID int64, processNodeID *int64, why string) {
	held := e.heldLegBehind(orderID, processNodeID)
	if held == nil {
		return
	}
	in, err := e.replanInputsOf(held.co)
	if err != nil {
		log.Printf("changeover: %s's held leg: %v", held.pulling, err)
		return
	}
	defer e.lockCells(in.lockedLines())()
	if held = e.heldLegBehind(orderID, processNodeID); held == nil {
		return
	}
	action, err := e.planHeldPullingLeg(held, in)
	if err != nil {
		log.Printf("changeover: %s's held leg was not planned: %v", held.pulling, err)
		if err := e.db.SetChangeoverNodeTaskSkipNote(held.task.ID, err.Error()); err != nil {
			log.Printf("changeover: the reason on node task %d: %v", held.task.ID, err)
		}
		return
	}
	log.Printf("changeover: %s's leg is created now that %s's leg %d is %s", held.pulling, held.partner, orderID, why)
	e.applyNodeAction(held.task, action)
}

// heldLegBehind is the leg that waits for order orderID at processNodeID, nil
// for none. The order must be its task's current next-material leg, so a
// retried partner's delivery counts and a failed one does not, nor one Core
// sent home (redirectedOffItsTask). The held task must still have no order and
// be in the state the start created it in. None while the changeover is
// cancelling.
// PIN: TestSequentialChangeover_APartnerDeliveredWhileItsChangeoverIsCancellingMakesNoLeg
func (e *Engine) heldLegBehind(orderID int64, processNodeID *int64) *heldLeg {
	if processNodeID == nil {
		return nil
	}
	node, err := e.db.GetProcessNode(*processNodeID)
	if err != nil || node == nil {
		return nil
	}
	co, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil || co == nil || co.State == domain.ChangeoverCancelling {
		return nil
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	if err != nil || task == nil || task.NextMaterialOrderID == nil || *task.NextMaterialOrderID != orderID ||
		e.redirectedOffItsTask(orderID, task, node) {
		return nil
	}
	claim := e.claimAtNode(node)
	if claim.ABPartner() == "" {
		return nil
	}
	pulling := e.processNodeByCore(node.ProcessID, claim.PairedCoreNode)
	if pulling == nil {
		return nil
	}
	held, err := e.db.GetChangeoverNodeTaskByNode(co.ID, pulling.ID)
	if err != nil || held == nil || held.NextMaterialOrderID != nil || held.OldMaterialReleaseOrderID != nil ||
		held.Situation != string(SituationSwap) || held.State != domain.NodeTaskSwapRequired {
		return nil
	}
	return &heldLeg{co: co, task: held, pulling: pulling.CoreNodeName, partner: node.CoreNodeName}
}

// planHeldPullingLeg plans the held task's action as the start would have, from
// its changeover's inputs in.
func (e *Engine) planHeldPullingLeg(held *heldLeg, in *replanInputs) (changeover.NodeAction, error) {
	claimed := func(claims []processes.NodeClaim, id *int64) *processes.NodeClaim {
		i := slices.IndexFunc(claims, func(c processes.NodeClaim) bool { return id != nil && c.ID == *id })
		if i < 0 {
			return nil
		}
		return &claims[i]
	}
	diff := ChangeoverNodeDiff{CoreNodeName: held.pulling, Situation: SituationSwap,
		FromClaim: claimed(in.fromClaims, held.task.FromClaimID), ToClaim: claimed(in.toClaims, held.task.ToClaimID)}
	if diff.FromClaim == nil || diff.ToClaim == nil {
		return changeover.NodeAction{}, fmt.Errorf("%s: a style of this changeover no longer runs this position", held.pulling)
	}
	plan := BuildChangeoverPlan([]ChangeoverNodeDiff{diff}, in.nodes, e.cfg.AutoConfirm(),
		map[string]bool{held.pulling: true, held.partner: false}, in.tooling, e.changeoverPlaces(in.fromClaims, in.toClaims))
	if len(plan.Actions) != 1 {
		return changeover.NodeAction{}, fmt.Errorf("%s: the plan orders nothing here", held.pulling)
	}
	return plan.Actions[0], plan.Actions[0].Err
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
