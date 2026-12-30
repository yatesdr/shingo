// capacity.go — dispatch's face on the dropoff-capacity gate.
//
// The gate, its history and its account of every arm live with the planner
// since B2 (dispatch/plan/capacity.go, plan.DropoffCapacity). This file says
// the planner's verdict in dispatch's queue vocabulary, so the gate's eleven
// callers ask it exactly as they did.

package dispatch

import (
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store/nodes"
)

// CapacityDB is the gate's read interface; see plan.CapacityDB.
type CapacityDB = plan.CapacityDB

// CapacityBlock is the structured result of a blocked dropoff-capacity check —
// the queue code (always QueueWaitingForSlot when blocked), the engineer-only
// cause naming which shape of block it was, and the params the operator sentence
// is generated from. Replaces the pre-formatted reason string so a caller parks
// the order through the shared formatter door, never with free text.
type CapacityBlock struct {
	Cause  QueueCause
	Params QueueParams
	// Stated is the cart as a group's gate settled it (plan.CapacityVerdict.Stated).
	Stated binresolver.BinTypeStatement
	// Node is the destination a physical node's block read (plan.CapacityVerdict.Node).
	Node *nodes.Node
	// Err is the read that failed (plan.CapacityVerdict.Err).
	Err error
}

// CheckDropoffCapacity returns (false, zero) when the named delivery node can
// accept a bin now, and (true, block) when it cannot: plan.DropoffCapacity's
// verdict, its cause under dispatch's name (the same string,
// TestPlanCausesAreDeclaredQueueCauses) and its params copied field for field.
// Callers write block.Cause through: the five causes have different releasers.
// excludeOrderID is the caller's own order, so a gate checking from inside the
// order's own dispatch cannot see itself; 0 when it has none (previews).
func CheckDropoffCapacity(db CapacityDB, deliveryNode string, excludeOrderID int64) (blocked bool, block CapacityBlock) {
	blocked, v := plan.DropoffCapacity(db, deliveryNode, excludeOrderID)
	return capacityBlockOf(blocked, v)
}

// CheckDropoffCapacityOver is CheckDropoffCapacity with the destination read by
// name through byName, a complex attempt's one read of its plan (attemptNodes):
// plan.DropoffCapacityOver, said the same way.
func CheckDropoffCapacityOver(db CapacityDB, byName plan.NodeByName, deliveryNode string, excludeOrderID int64) (
	blocked bool, block CapacityBlock) {
	blocked, v := plan.DropoffCapacityOver(db, byName, deliveryNode, excludeOrderID)
	return capacityBlockOf(blocked, v)
}

func capacityBlockOf(blocked bool, v plan.CapacityVerdict) (bool, CapacityBlock) {
	if !blocked {
		return false, CapacityBlock{}
	}
	return true, CapacityBlock{Cause: queueCauseOf(v.Cause), Params: queueParamsOf(v.Params), Stated: v.Stated, Node: v.Node, Err: v.Err}
}

// CheckDropoffCapacityAt is CheckDropoffCapacityForType for a caller holding the
// node as well as the cart.
func CheckDropoffCapacityAt(db CapacityDB, node *nodes.Node, deliveryNode string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityBlock) {
	blocked, v := plan.DropoffCapacityAt(db, node, deliveryNode, excludeOrderID, stated)
	return capacityBlockOf(blocked, v)
}

// CheckDropoffCapacityForType is CheckDropoffCapacity for a caller that holds
// the arriving cart: plan.DropoffCapacityForType, said the same way.
func CheckDropoffCapacityForType(db CapacityDB, deliveryNode string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityBlock) {
	blocked, v := plan.DropoffCapacityForType(db, deliveryNode, excludeOrderID, stated)
	return capacityBlockOf(blocked, v)
}
