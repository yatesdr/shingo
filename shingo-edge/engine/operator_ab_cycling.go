package engine

import (
	"database/sql"
	"fmt"
	"log"
	"shingo/protocol"
	"shingoedge/orders"

	"shingoedge/store/processes"
)

// flipTargetReady returns "" when this position can feed the line now, or an
// operator-readable reason why not. A RELEASE on the partner still moves the
// line here and its count waits (commitFlip logs the reason); release.withFlip
// refuses when a carrier is still bound here (loadFlip). A failed read answers
// ready (a failed changeover read, as steady state), as does a side with no
// task or no order. Produce leans on the reuse skip's invariant: a parked side
// holds an empty of the running style's carrier.
//
//	UNCHANGED      the plan moves nothing at this side (DiffStyleClaims, the
//	               reuse shortcuts, applyAlreadyDone)
//	DELIVERED      its changeover order delivered or confirmed; a consume side
//	               must also hold the incoming style's material
//	ENDED WITHOUT  failed, cancelled or skipped: no carrier came, so the
//	  A DELIVERY   sentence says to order another, not to wait
//	STEADY STATE   no changeover: ready when a bin is present
//
// PIN: TestFlipGuard_SkippedSideIsReadyImmediately, TestFlipGuard_NamesTheOrderUntilTheTargetDelivers
func (e *Engine) flipTargetReady(node *processes.Node) string {
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		return ""
	}
	changeover, err := e.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil || changeover == nil {
		// STEADY STATE.
		if rt.ActiveBinID == nil {
			return fmt.Sprintf("%s has no bin on it", node.CoreNodeName)
		}
		return ""
	}
	task, err := e.db.GetChangeoverNodeTaskByNode(changeover.ID, node.ID)
	if err != nil || task == nil {
		return ""
	}
	if task.Situation == string(SituationUnchanged) {
		return "" // UNCHANGED: the plan moves nothing at this side
	}
	if task.NextMaterialOrderID == nil {
		return ""
	}
	order, oErr := e.db.GetOrder(*task.NextMaterialOrderID)
	if oErr != nil || order == nil {
		return ""
	}
	// Delivered or confirmed, not !IsTerminal: failed, cancelled and skipped
	// are terminal with no carrier delivered, and produce asks nothing after.
	// PIN: TestFlipGuard_AFailedOrCancelledOrderIsNotADelivery
	switch order.Status {
	case orders.StatusDelivered, orders.StatusConfirmed:
		// The delivery happened. Fall through to consume's own questions.
	case orders.StatusFailed, orders.StatusCancelled, orders.StatusSkipped:
		return fmt.Sprintf("%s's changeover order %d ended %s — no new carrier was delivered, so this "+
			"position still holds the outgoing style's; order another before flipping",
			node.CoreNodeName, order.ID, order.Status)
	default:
		return fmt.Sprintf("%s's changeover order %d has not delivered (%s) — release it first",
			node.CoreNodeName, order.ID, order.Status)
	}
	// A consume side must also hold material, and the incoming style's. The
	// runtime's active_claim_id names whose because the changeover's delivery
	// advances it (advanceClaimOnRelease). An unreadable to-claim answers ready.
	// PIN: TestFlipReadiness_StopsRefusingOnceTheClaimAdvances
	claim := e.claimAtNode(node)
	if claim != nil && claim.Role == protocol.ClaimRoleConsume {
		if rt.RemainingUOPCached <= 0 {
			return fmt.Sprintf("%s holds no material to feed the line", node.CoreNodeName)
		}
		toClaim, tErr := e.db.GetStyleNodeClaimByNode(changeover.ToStyleID, node.CoreNodeName)
		if tErr == nil && toClaim != nil && rt.ActiveClaimID != nil && *rt.ActiveClaimID != toClaim.ID {
			return fmt.Sprintf("%s still holds the outgoing style's material — release it first",
				node.CoreNodeName)
		}
	}
	return ""
}

// pairedNodeOf resolves the other half of an A/B pair from a node's active
// claim. The release's load (loadFlip), whose partner commitFlip writes, and
// the landing's relight (lightDarkSequentialPair) both resolve it here, so the
// question and the write agree on which row the partner is.
func (e *Engine) pairedNodeOf(node *processes.Node) (*processes.Node, error) {
	claim := e.claimAtNode(node)
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	if claim.PairedCoreNode == "" {
		return nil, fmt.Errorf("node %s is not part of an A/B pair", node.Name)
	}
	nodes, err := e.db.ListProcessNodesByProcess(node.ProcessID)
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		if nodes[i].CoreNodeName == claim.PairedCoreNode {
			return &nodes[i], nil
		}
	}
	return nil, fmt.Errorf("paired node %s not found", claim.PairedCoreNode)
}

// writePullSide puts the pull bit on one side of a pair and takes it off the
// other, in one transaction, so a tick between the two writes cannot read both
// sides inactive or both active and attribute to the wrong bucket. The other
// writer of active_pull is tooling evacuate's clear
// (clearActivePullForEvacuate), which darkens both sides on purpose. The
// callers are the release's commitFlip (releasing a sequential position says
// the line has moved) and the landing's relight of a pair evacuate left dark
// (lightDarkSequentialPair).
func (e *Engine) writePullSide(activeID, partnerID int64) error {
	if err := e.db.Transaction(func(tx *sql.Tx) error {
		if err := processes.SetActivePull(tx, activeID, true); err != nil {
			return fmt.Errorf("set active pull node=%d: %w", activeID, err)
		}
		if err := processes.SetActivePull(tx, partnerID, false); err != nil {
			return fmt.Errorf("set active pull paired-node=%d: %w", partnerID, err)
		}
		return nil
	}); err != nil {
		log.Printf("ab_cycling: atomic pull write node=%d paired=%d: %v", activeID, partnerID, err)
		return err
	}
	return nil
}
