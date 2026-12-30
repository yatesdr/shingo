package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// NodeOrderResult is what an operator's material action returns. It carries
// no cycle mode: a reader keys on the orders.
// PIN: TestNodeOrderResultHasNoCycleMode
type NodeOrderResult struct {
	Order         *storeorders.Order `json:"order,omitempty"`
	OrderA        *storeorders.Order `json:"order_a,omitempty"`
	OrderB        *storeorders.Order `json:"order_b,omitempty"`
	ProcessNodeID int64              `json:"process_node_id"`
}

// primary is the order a caller that reports one order names: the plain order,
// or the first leg of a swap.
func (r *NodeOrderResult) primary() *storeorders.Order {
	switch {
	case r == nil:
		return nil
	case r.Order != nil:
		return r.Order
	}
	return r.OrderA
}

// RequestNodeMaterial is the operator's REQUEST for the supply direction, with
// the operator trigger for the demand episode. It checks neither AutoReorder
// nor the level, so an operator may ask at a node the system reads as fine;
// the level sweep asks requestNodeFromClaim with the autoreorder trigger.
func (e *Engine) RequestNodeMaterial(nodeID int64, quantity int64) (*NodeOrderResult, error) {
	return e.requestNodeMaterialFor(nodeID, quantity, protocol.EpisodeTriggerOperator)
}

// requestNodeMaterialFor reads the node, its runtime row and its claim
// (loadActiveNode) and asks. The level sweep, which holds those rows, asks
// requestNodeFromClaim with them and its gate's guard reads.
func (e *Engine) requestNodeMaterialFor(nodeID int64, quantity int64, trigger string) (*NodeOrderResult, error) {
	node, runtime, claim, err := loadActiveNode(e.db, nodeID)
	if err != nil {
		return nil, err
	}
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	if quantity < 1 {
		quantity = 1
	}

	return e.requestNodeFromClaim(nil, node, runtime, claim, quantity, trigger)
}

// requestNodeFromClaim is a consume line's REQUEST: the line's whole swap,
// whatever stands on it (planSwap), sent once nothing the line has in
// motion refuses it.
// PIN: TestRequest_SendsTheWholeSwapWhateverTheCopySays
func (e *Engine) requestNodeFromClaim(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, quantity int64, trigger string) (*NodeOrderResult, error) {
	// The guards read the changeover, the process, the claims and the task once
	// for the call (guardReads).
	g = readsFor(g, node)
	// The changeover gate (changeoverHolds): no outgoing-style relief while a
	// changeover is armed on this process, so a swap does not race the cutover.
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	// No outgoing-style relief when the press's live CATID says another part is
	// on it: the changeover gate's sibling, keyed on the part on the press.
	if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
		return nil, err
	}

	// One cell, one decision at a time: the guards' reads, the plan and the
	// apply run under the cell's lock, as the produce request does, so two
	// presses cannot both find the line free.
	mu := e.cellLockFor(claim)
	mu.Lock()
	defer mu.Unlock()

	// A changeover can arm while this request waits for the cell: its start
	// holds its lines' locks (lockCells). So the gate is asked again under
	// the lock, the changeover row re-read (recheck), and the request refused
	// rather than build an outgoing-style swap no changeover leg owns.
	g.recheck(e)
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	if err := e.guardLineRequest(node, runtime, claim); err != nil {
		return nil, err
	}
	swap, err := e.planSwap(node, claim, protocol.ClaimRoleConsume)
	if err != nil {
		return nil, err
	}

	// A source Core reports dry is not refused: the pair parks on
	// waiting_for_material until stock lands, and a second request meets the
	// swap in flight, so nothing re-arms it.
	// PIN: TestDrySource_APairQueuesAndDoesNotReArm

	e.restartAtRequest(node, claim, trigger)

	// The episode is the claim's part's: its count is that part on hand, the
	// count the level sweep asks on (RuntimeState.ClaimPartOnHand).
	remaining := runtime.ClaimPartOnHand(claim)
	origin := e.requestOrigin(node, claim, trigger, remaining, swap.orderCount(),
		trigger == protocol.EpisodeTriggerOperator && aboveReorderPoint(claim, remaining))
	return e.sendSwap(node, quantity, swap, origin)
}

// planSwap is the whole swap a request of role sends for a line, whatever stands
// on it. Core leaves out what the floor has already done as it sends the robots
// (shingo-core dispatch's fitToFloor).
func (e *Engine) planSwap(node *processes.Node, claim *processes.NodeClaim, role protocol.ClaimRole) (*SwapDispatch, error) {
	if claim.Role != role {
		return nil, fmt.Errorf("node %s is not a %s node", node.Name, role)
	}
	return buildSwapDispatchWith(node, claim, e.CoreNodeKinds())
}

// sendSwap creates a request's swap on its line (createSwapOrders), points the
// line's runtime row at its orders and links a pair. No paperwork is done here,
// in either role: a produce line's bin keeps filling until the operator's
// RELEASE, which finalizes it (finalizeDepartingProduce).
func (e *Engine) sendSwap(node *processes.Node, quantity int64, swap *SwapDispatch, origin orders.Origin) (*NodeOrderResult, error) {
	orderA, orderB, err := e.createSwapOrders(node.ID, quantity, swap, origin)
	if err != nil {
		return nil, err
	}
	e.asks.forgetRefused(requestsAt(node.CoreNodeName))
	var orderBID *int64
	if orderB != nil {
		orderBID = &orderB.ID
	}
	if err := e.db.UpdateProcessNodeRuntimeOrders(node.ID, &orderA.ID, orderBID); err != nil {
		e.logFn("station: update runtime orders for node %d: %v", node.ID, err)
	}
	if orderB == nil {
		orderA, err = e.reread(orderA.ID)
		return &NodeOrderResult{Order: orderA, ProcessNodeID: node.ID}, err
	}
	// The durable pair link: the runtime slots can be cleared before release,
	// and store.ResolveSwapPair (the release and ComputeSwapReady) finds the
	// pair by the sibling pointer. A failed link is returned, not swallowed: an
	// unlinked pair would never show RELEASE.
	if err := e.db.LinkOrderSiblings(orderA.ID, orderB.ID); err != nil {
		return nil, fmt.Errorf("link order siblings %d↔%d: %w", orderA.ID, orderB.ID, err)
	}
	if orderA, err = e.reread(orderA.ID); err != nil {
		return nil, err
	}
	if orderB, err = e.reread(orderB.ID); err != nil {
		return nil, err
	}
	return &NodeOrderResult{OrderA: orderA, OrderB: orderB, ProcessNodeID: node.ID}, nil
}

// reread is an order as stored after its line's runtime row and pair link were
// written, for the caller's answer.
func (e *Engine) reread(orderID int64) (*storeorders.Order, error) {
	o, err := e.db.GetOrder(orderID)
	if err != nil {
		return nil, fmt.Errorf("re-read order %d: %w", orderID, err)
	}
	return o, nil
}

// CanAcceptOrders reports whether a process node can accept a new order, and
// if not, a reason an operator can read: the changeover gate first, then the
// serial order constraint (an active or staged order still working the cell).
// A loader node (manual_swap, or a Core loader's window or position) keeps a
// multi-order queue and skips the serial constraint; the changeover gate
// still applies.
func (e *Engine) CanAcceptOrders(nodeID int64) (bool, string) {
	return e.canAcceptOrdersIn(nil, nodeID)
}

// canAcceptOrdersIn is CanAcceptOrders on a door call's guard reads (nil reads
// afresh). The level sweep, which holds the rows, asks canAcceptOrdersWith.
func (e *Engine) canAcceptOrdersIn(g *guardReads, nodeID int64) (bool, string) {
	// The changeover gate first, with no claim in hand (changeoverHolds): it
	// holds a participating position and admits a node that takes no part, such
	// as a loader feeding the line its empties. The node and changeover reads
	// fail open (an error reads as no changeover); the participant lookup
	// inside the gate fails closed.
	node, err := e.db.GetProcessNode(nodeID)
	if err == nil {
		g = readsFor(g, node)
		if ok, reason, decided := e.admitsByNode(g, node); decided {
			return ok, reason
		}
	}
	runtime, err := e.db.GetProcessNodeRuntime(nodeID)
	if err != nil || runtime == nil {
		return true, "" // no runtime state = available
	}
	return e.admitsByRuntime(runtime, e.claimAtNode(node))
}

// canAcceptOrdersWith is canAcceptOrdersIn on the rows the level sweep already
// holds: the node, its runtime row and the claim the sweep resolved, the
// rows canAcceptOrdersIn would read again, in the same order of questions. The
// claim stands in for claimAtNode's: a node a Core loader names is admitted
// before the claim is asked (admitsByNode), and at any other node claimAtNode
// is the stored claim the sweep resolved, by the same precedence
// (store.ActiveStyleFirst). PIN: TestLevelSweep_WhatTheAsksMint.
func (e *Engine) canAcceptOrdersWith(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) (bool, string) {
	g = readsFor(g, node)
	if ok, reason, decided := e.admitsByNode(g, node); decided {
		return ok, reason
	}
	if runtime == nil {
		return true, "" // no runtime state = available
	}
	return e.admitsByRuntime(runtime, claim)
}

// admitsByNode is the gate's first half, on the node row: the changeover gate,
// then a Core-owned loader's window or position. It returns the verdict, its
// reason, and whether it decided; when neither answers (false) the runtime row
// is asked next.
func (e *Engine) admitsByNode(g *guardReads, node *processes.Node) (bool, string, bool) {
	if co := g.changeover(e); co != nil {
		if hold, reason := e.changeoverHolds(g, co, node, nil); hold {
			return false, reason, true
		}
	}
	// A Core loader's window or position keeps the multi-order queue with no
	// stored manual_swap claim, as admitsByRuntime's loader shortcut does.
	if l, lerr := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName)); lerr == nil && l != nil {
		return true, "", true
	}
	return false, "", false
}

// admitsByRuntime is the gate's second half, on the runtime row and the node's
// configured claim: the serial order constraint.
func (e *Engine) admitsByRuntime(runtime *processes.RuntimeState, claim *processes.NodeClaim) (bool, string) {
	// A manual_swap node keeps a multi-order queue. The swap mode is read from
	// the configured claim (claimAtNode's), not active_claim_id: that pointer
	// can be stale, dangling or nil, and says nothing about how the window swaps.
	if claim.IsLoaderNode() {
		return true, ""
	}

	// orderWorksTheCell, not !IsTerminal: a departed leg is still live but is a
	// robot carrying a bin away from a filled cell (leg_departure.go). The
	// reason names the slot that holds the operator.
	for _, orderID := range []*int64{runtime.ActiveOrderID, runtime.StagedOrderID} {
		if orderID == nil {
			continue
		}
		order, err := e.db.GetOrder(*orderID)
		if err == nil && orderWorksTheCell(order) {
			if orderID == runtime.ActiveOrderID {
				return false, "active order in progress"
			}
			return false, "staged order in progress"
		}
	}
	return true, ""
}

// AbortNodeOrders is removed: cancelling a changeover start's live orders deadlocked its index legs.
