package engine

import (
	"fmt"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	ordermgr "shingoedge/orders"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// RequestProduceSwap is the operator's entry point for the evacuate direction
// (the route keeps the name /finalize), the mirror of RequestNodeMaterial: it
// sends the line's swap, which takes the filled bin away and brings the next
// empty (SwapDispatch). It only requests robots: the manifest, the ingest and
// the slot clear happen at the release of the leg that takes the bin away
// (finalizeDepartingProduce), since every part pressed until then belongs to
// the departing bin. pick is the bin the operator chose from a finish-later
// claim's held partials, which the swap's fetch names; 0 lets Core choose,
// oldest held first. Tick-driven callers use requestProduceSwapFor.
func (e *Engine) RequestProduceSwap(nodeID int64, pick int64) (*NodeOrderResult, error) {
	return e.requestProduceSwapPick(nodeID, protocol.EpisodeTriggerOperator, pick)
}

// requestProduceSwapFor is the automatic produce swap, on the rows the level
// sweep holds (the node, its runtime row and the claim it resolved, which
// loadActiveNode would read again) and its gate's guard reads.
// PIN: TestLevelSweep_WhatTheAsksMint
func (e *Engine) requestProduceSwapFor(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, trigger string) (*NodeOrderResult, error) {
	return e.produceRequest(node, runtime, claim, produceAsk{trigger: trigger, finalizes: true, reads: g})
}

func (e *Engine) requestProduceSwapPick(nodeID int64, trigger string, pick int64) (*NodeOrderResult, error) {
	node, runtime, claim, err := loadActiveNode(e.db, nodeID)
	if err != nil {
		return nil, err
	}
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	return e.produceRequest(node, runtime, claim, produceAsk{trigger: trigger, finalizes: true, pick: pick})
}

// produceAsk is how the two buttons onto a produce line differ. Everything else
// about them, from the guards to the orders, is one path.
type produceAsk struct {
	// trigger is the episode's trigger for a request that finalizes.
	trigger string
	// finalizes is the produce request: it finalizes the filled bin a swap takes
	// away, so the guards about the parts are its own. The press's live part
	// (guardCatidMismatch) must be the style's, and a swap needs parts counted.
	// The empty-bin request asks for an empty whatever is counted and whatever
	// part the press reports, and joins the cell's episode as an operator's ask.
	finalizes bool
	// pick is the operator's chosen held partial (RequestProduceSwap), named
	// on the swap's fetch; 0 for none.
	pick int64
	// reads are the door call's guard reads (the sweep's), nil to read afresh.
	reads *guardReads
}

// produceRequest is the one door onto a produce line's plan. The guards that
// are about sending a robot to the line run for both buttons; the guards that
// are about the parts run only for the request that finalizes (produceAsk). It
// sends the line's whole swap, whatever stands on it (planSwap).
// PIN: TestRequest_SendsTheWholeSwapWhateverTheCopySays
func (e *Engine) produceRequest(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, ask produceAsk) (*NodeOrderResult, error) {
	// The guards read the changeover, the process, the claims and the task once
	// for the call (guardReads).
	g := readsFor(ask.reads, node)
	// The changeover gate (changeoverHolds): refuse outgoing-style relief
	// while a changeover is armed on this process, so a produce swap does not
	// race the cutover.
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	// Refuse outgoing-style relief when the press's live CATID says the wrong
	// part is physically on it, the ground-truth sibling of the changeover
	// guard above.
	if ask.finalizes {
		if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
			return nil, err
		}
	}

	// One cell, one decision at a time, as at a consume line
	// (requestNodeFromClaim).
	mu := e.cellLockFor(claim)
	mu.Lock()
	defer mu.Unlock()

	// Asked again under the lock, for every claim, for the reason
	// RequestNodeMaterial gives: a changeover start holds its lines' locks
	// (startLockedLines), so this request may be let in only after the
	// changeover is armed.
	g.recheck(e)
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	if err := e.guardLineRequest(node, runtime, claim); err != nil {
		return nil, err
	}
	swap, err := e.planSwap(node, claim, protocol.ClaimRoleProduce)
	if err != nil {
		return nil, err
	}
	if ask.pick > 0 {
		if err := nameRefillBin(swap, claim, ask.pick); err != nil {
			return nil, err
		}
	}
	// The count is the finalizing request's question, asked of the bin this Edge
	// has at the line. With no bin there is nothing to finalize.
	if ask.finalizes && runtime.ActiveBinID != nil && runtime.RemainingUOPCached <= 0 {
		return nil, fmt.Errorf("node %s has no parts to finalize", node.Name)
	}
	e.restartAtRequest(node, claim, ask.trigger)
	return e.sendSwap(node, 1, swap, e.produceOrigin(node, runtime, claim, ask, swap.orderCount()))
}

// produceOrigin is the line's demand episode for a produce request
// (requestOrigin). Both buttons join the one episode of the cell's circle; they
// differ in what an operator's early ask is: a bin sent away that the system
// does not count full (a bin of another part's parts it swaps at once), or an
// empty asked for above the reorder point.
func (e *Engine) produceOrigin(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, ask produceAsk, expected int) ordermgr.Origin {
	if !ask.finalizes {
		remaining := runtime.RemainingUOPCached
		return e.requestOrigin(node, claim, protocol.EpisodeTriggerOperator, remaining, expected, aboveReorderPoint(claim, remaining))
	}
	remaining := runtime.ClaimPartOnHand(claim)
	early := ask.trigger == protocol.EpisodeTriggerOperator && claim.UOPCapacity > 0 &&
		remaining < claim.UOPCapacity && !runtime.HoldsAnotherPartsParts(claim)
	return e.requestOrigin(node, claim, ask.trigger, remaining, expected, early)
}

// carrierToPosition is the one maker of a carrier to a position of the claim's
// cell other than its line: the bin Robot 3 brings an index line's back. It is a
// plain retrieve from the claim's inbound source of what the cell carries
// (carriesEmpty), quantity a full's count (an empty is one), made on node, the
// line's row. A claim with no source makes none (requireInboundSource). It names
// the line it serves (the claim's node), so a strict kanban admits it, and it
// works no cell (comingToAnotherPosition). It is confirmed by its placement
// whatever the claim says about receipts: nobody receives at that position, and
// an unconfirmed delivery there reads as still coming.
func (e *Engine) carrierToPosition(node *processes.Node, claim *processes.NodeClaim, pos string, quantity int64, origin ordermgr.Origin) (*orders.Order, error) {
	if err := requireInboundSource(node, claim); err != nil {
		return nil, err
	}
	spec := carrierSpec(claim, pos, quantity)
	spec.Process, spec.Origin = &node.ID, origin
	return e.orderMgr.CreateRetrieveOrder(spec)
}

// carrierSpec is the retrieve carrierToPosition creates, without the row it is
// made on or the demand it serves. Pure, so a dry run can show the follow-on
// Robot 3's lift makes from the spec the runtime creates rather than a copy of
// it. PIN: TestRobot3_TheFollowOnsRetrieveSpec.
func carrierSpec(claim *processes.NodeClaim, pos string, quantity int64) ordermgr.RetrieveSpec {
	empty := carriesEmpty(claim)
	if empty {
		quantity = 1
	}
	return ordermgr.RetrieveSpec{Delivery: pos, Source: claim.InboundSource, Payload: claim.PayloadCode,
		Quantity: quantity, Empty: empty, AutoConfirm: true, Press: claim.CoreNodeName}
}

// cellLockFor returns the per-cell mutex, creating it on first use.
// Keyed by the claim's CORE node name, so every process_node row that shares
// one line takes the same lock.
func (e *Engine) cellLockFor(claim *processes.NodeClaim) cellLock {
	key := ""
	if claim != nil {
		key = claim.CoreNodeName
	}
	m, _ := e.cellLocks.LoadOrStore(key, &lockcheck.Mutex[lockorder.Cell]{})
	return cellLock{mu: m.(*lockcheck.Mutex[lockorder.Cell]), e: e}
}

// cellLock is a cell's lock. A section under it may create orders, and a
// release wake raised there runs a release act, which takes node locks: nodes
// rank before cells (internal/lockorder), so the wake is never drained under
// the cell's lock. The section counts in flight, as a release act's does
// (lockNodes); on a started Edge the intent worker drains every wake anyway.
type cellLock struct {
	mu *lockcheck.Mutex[lockorder.Cell]
	e  *Engine
}

func (c cellLock) Lock() {
	c.mu.Lock()
	c.e.sectionBegins()
}

func (c cellLock) TryLock() bool {
	if !c.mu.TryLock() {
		return false
	}
	c.e.sectionBegins()
	return true
}

func (c cellLock) Unlock() {
	c.mu.Unlock()
	c.e.sectionEnds()
}

// dispatchPairedLeg creates one leg of a swap whose uuid was minted with its
// partner's, with its auto-confirm wiring; quantity is 1 on produce (the bin)
// and the request's on consume, and processNodeName (the claim's
// CoreNodeName) rides ComplexOrderRequest.ProcessNode so Core picks the line
// bin for order.BinID. The origin is the caller's, which opened the episode,
// never resolved here; both legs of a pair carry the same one.
// createSwapOrders is its one caller.
func (e *Engine) dispatchPairedLeg(nodeID int64, quantity int64, steps []protocol.ComplexOrderStep, deliveryNode, processNodeName string, autoConfirm bool, siblingUUID, orderUUID string, origin ordermgr.Origin) (*orders.Order, error) {
	dn := deliveryNode
	if autoConfirm {
		dn = ""
	}
	return e.orderMgr.CreateComplexOrderPaired(&nodeID, quantity, dn, processNodeName, steps, autoConfirm, "", siblingUUID, orderUUID, origin)
}

// createSwapOrders creates a normal swap's orders in creation order
// (SwapDispatch.Orders), each naming the other as its sibling: both uuids are
// minted before either create (CreateComplexOrderPaired), so neither leg is
// ever unpaired. The order is still deliberate: the outbox drains by id, so
// the first leg is the one Core is asked for first. quantity is the consume
// request's, 1 on produce.
func (e *Engine) createSwapOrders(nodeID, quantity int64, d *SwapDispatch, origin ordermgr.Origin) (orderA, orderB *orders.Order, err error) {
	if len(d.Orders) == 0 || len(d.Orders) > 2 {
		return nil, nil, fmt.Errorf("a normal swap of %d orders: want one or a pair", len(d.Orders))
	}
	uuids := []string{ordermgr.NewOrderUUID(), ""}
	if len(d.Orders) == 2 {
		uuids[1] = ordermgr.NewOrderUUID()
	}
	made := make([]*orders.Order, 2)
	for i, o := range d.Orders {
		if made[i], err = e.dispatchPairedLeg(nodeID, quantity, o.Steps, o.DeliveryNode, d.ProcessNode, o.AutoConfirm,
			uuids[1-i], uuids[i], origin); err != nil {
			return nil, nil, err
		}
	}
	return made[0], made[1], nil
}

// nameRefillBin names the operator's chosen held partial on the swap's fetch:
// the pickup at the node the claim's refill comes from (refillPickup), found by
// that node, not as the first Empty pickup (an index press's Robot 2 opens by
// lifting the empty on deck). Core lifts that bin where it stands. A swap that fetches nothing in
// its pair (sequential: the backfill comes later) refuses the pick by name.
func nameRefillBin(d *SwapDispatch, claim *processes.NodeClaim, binID int64) error {
	fetch := refillPickup(nil, claim).Node
	for _, o := range d.Orders {
		steps := o.Steps
		for i := range steps {
			if fetch != "" && steps[i].Action == protocol.ActionPickup && steps[i].Node == fetch {
				steps[i].BinID = binID
				return nil
			}
		}
	}
	return fmt.Errorf("%s: this swap fetches no carrier in its pair (%s), so it cannot bring the held partial you chose; "+
		"request it without a pick and the next carrier is chosen for you", claim.CoreNodeName, domain.SwapModeWord(claim.SwapMode))
}
