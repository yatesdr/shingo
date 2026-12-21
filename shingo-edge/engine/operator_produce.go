package engine

import (
	"fmt"
	"log"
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
// builds a ProducePlan and applies it, dispatching the orders that take the
// filled bin away and bring the next empty, with the swap's shape shared with
// consume (SwapDispatch). It only requests robots: the manifest, the ingest and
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
// about them, from the occupancy read to the orders, is one path, so a line
// with no bin, a press with a vacant paired position and a keep-staged spot get
// the same answer whichever button was pressed.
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
// are about the parts run only for the request that finalizes (produceAsk). A
// person's press on a kept spot the bins table cannot answer for is held and
// answered ErrAskPending (answerLocked).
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

	// The partial-empty prime reads what is on the cell's positions and what
	// empties are on their way, then creates, all inside one per-cell lock, so
	// a double-tap cannot send two empties to one vacant position.
	mu := e.primeNodeLock(claim)
	mu.Lock()
	defer mu.Unlock()

	res, err := e.produceLocked(g, node, runtime, claim, ask)
	return res, e.answerLocked(node, claim, ask.trigger, err, e.heldAgain(node.ID, claim,
		func(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) error {
			if ask.finalizes {
				if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
					return err
				}
			}
			_, err := e.produceLocked(g, node, runtime, claim, produceAsk{trigger: ask.trigger, finalizes: ask.finalizes, pick: ask.pick})
			return err
		}))
}

// produceLocked is produceRequest under the cell's lock, from the re-asked
// changeover gate to the orders; a held REQUEST fires through it too
// (heldAgain).
func (e *Engine) produceLocked(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, ask produceAsk) (*NodeOrderResult, error) {
	// Asked again under the lock, for every claim, for the reason
	// RequestNodeMaterial gives: a changeover start holds the lock of a
	// keep-staged line and of a press it changes (startLocksLine), so this
	// request may be let in only after the changeover is armed.
	g.recheck(e)
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	coming, err := e.guardLineRequest(node, runtime, claim)
	if err != nil {
		return nil, err
	}

	cell := e.claimOccupancy(claim)
	occupancy, heldByLanding := e.requestOccupancy(node, runtime, claim, cell)
	deck := Deck{Rows: cell.deck, Coming: coming, Kinds: e.CoreNodeKinds()}

	// The outgoing carrier is aimed at this claim's outbound, whatever stands
	// on the cell: Core holds the bin and sends a carrier of another part to its
	// own claim's outbound (dispatch's by-contents choice).
	atSpot, err := e.readSpotAtRequest(node, claim, cell)
	if err != nil {
		return nil, err
	}
	planClaim, takeSpare := requestClaim(claim, atSpot)

	plan, err := BuildProducePlan(node, runtime, planClaim, occupancy, deck)
	if err != nil {
		return nil, err
	}
	if !takeSpare && takesComingSpare(claim, atSpot, plan.Dispatch) {
		takeSpare, planClaim = true, claim
		if plan, err = BuildProducePlan(node, runtime, planClaim, occupancy, deck); err != nil {
			return nil, err
		}
	}
	if ask.pick > 0 && plan.Dispatch != nil {
		if err := nameRefillBin(plan.Dispatch, planClaim, ask.pick); err != nil {
			return nil, err
		}
	}
	if takeSpare && plan.SimpleMove {
		plan.SimpleSource, plan.FromSpot = spotNode(claim), true
	}
	// The count is the finalizing request's question: with no parts counted
	// the swap is dropped, and the chain still goes (an empty to a vacant
	// line, a press's clears and primes), so a cold press (RemainingUOPCached
	// 0, as an unwired counter always reads) is primed in one tap. With
	// nothing to clear or prime either, the request is refused.
	if ask.finalizes && plan.Dispatch != nil && runtime.RemainingUOPCached <= 0 {
		if plan.Chain.Count() == 0 {
			return nil, fmt.Errorf("node %s has no parts to finalize", node.Name)
		}
		plan.Dispatch = nil
	}
	// A head held by its own landing is gated as a vacant line is: Core's re-arm
	// of a swap's intermediate drop lands too (requestOccupancy).
	if err := e.gateLineRows(node, claim, plan.SimpleMove || heldByLanding); err != nil {
		return nil, err
	}
	if plan.SimpleMove {
		log.Printf("[produce-swap] node %s is empty (no bin), sending an empty from %s instead of a %s swap",
			node.Name, plan.SimpleSource, claim.SwapMode)
	}
	e.restartAtRequest(node, claim, ask.trigger)

	// The evacuate-direction episode, opened after the plan exists and before
	// any order. A round of clears and primes alone opens it too: the cell
	// episode is the cell's one circle (openEpisodeForProduce), which
	// RequestEmptyBin joins. expected_orders is ProducePlan.OrderCount, which
	// counts the chain, for both buttons.
	var origin ordermgr.Origin
	if ask.finalizes {
		origin = e.openEpisodeForProduce(node, runtime, claim, plan, ask.trigger)
	} else {
		origin = e.operatorRequestOrigin(node, claim, runtime.RemainingUOPCached, plan.OrderCount())
	}

	return e.applyProducePlan(node, runtime, claim, plan, origin)
}

// applyProduceEmptyLine creates the empty-line plan's one order: the spare on the
// spot moved to the line, named as the empty it is, or an empty retrieved from
// the inbound source. It takes the line's active slot, as the consume side's
// delivery does, so a second request waits for it.
func (e *Engine) applyProduceEmptyLine(node *processes.Node, claim *processes.NodeClaim, plan *ProducePlan, origin ordermgr.Origin) (*NodeOrderResult, error) {
	nodeID := node.ID
	autoConfirm := claim.AutoConfirm || e.cfg.AutoConfirm()
	var order *orders.Order
	var err error
	if plan.FromSpot {
		order, err = e.orderMgr.CreateMoveOrderCarryingTo(&nodeID, plan.SimpleSource, claim.CoreNodeName, "", autoConfirm, origin)
	} else {
		order, err = e.orderMgr.CreateRetrieveOrder(ordermgr.RetrieveSpec{Process: &nodeID, Delivery: claim.CoreNodeName,
			Source: plan.SimpleSource, Payload: claim.PayloadCode, Quantity: 1, Empty: true,
			AutoConfirm: autoConfirm, Origin: origin})
	}
	if err != nil {
		return nil, err
	}
	if err := e.db.SetProcessNodeRuntimeActiveOrder(nodeID, &order.ID); err != nil {
		log.Printf("produce: update runtime orders for node %d: %v", nodeID, err)
	}
	// A press's dependent positions get their chain alongside, outside the
	// runtime slots, as the consume side's downgrade does. The line's empty is
	// already on its way; a failed clear or prime is returned, not rolled back.
	chain, err := e.createClearsThenPrimes(node, claim, plan.Chain, 1, origin)
	if err != nil {
		return nil, err
	}
	return &NodeOrderResult{Order: order, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
}

// createClearsThenPrimes creates a press's chain (chainReadiness), for both
// roles: a clear per wrong carrier on a dependent position, then a prime per
// position; its caller creates the swap's legs after. The outbox drains by id,
// so Core ingests them as created: a clear (a named-bin move to the claim's
// outbound, CreateMoveOrderForBin) first, so Core's index pickup leaves that
// carrier to the move; a prime (carrierToPosition) next, so the pair waits for
// it; the swap last (a lone failed publish re-sent later can invert two). Each
// is created on the head node, so START's cancel and block reach it; none is
// tracked in runtime slots; both auto-confirm. quantity is a consume prime's
// count; an empty is one.
func (e *Engine) createClearsThenPrimes(node *processes.Node, claim *processes.NodeClaim, chain Readiness, quantity int64, origin ordermgr.Origin) ([]*orders.Order, error) {
	nodeID := node.ID
	out := make([]*orders.Order, 0, chain.Count())
	for _, row := range chain.Clear {
		co, err := e.orderMgr.CreateMoveOrderForBin(&nodeID, row.Node, claim.OutboundDestination, row.PayloadCode, row.BinID, origin)
		if err != nil {
			return nil, fmt.Errorf("clear %s: %w", row.Node, err)
		}
		out = append(out, co)
	}
	for _, pos := range chain.Prime {
		po, err := e.carrierToPosition(nodeID, claim, pos, quantity, origin)
		if err != nil {
			return nil, fmt.Errorf("prime %s: %w", pos, err)
		}
		out = append(out, po)
	}
	return out, nil
}

// carrierToPosition is the one maker of a carrier to a position of the claim's
// cell other than its line: a prime to an index press's position behind the
// front, a keep-staged refill to its spot. It is a plain retrieve from the
// claim's inbound source of what the cell carries (carriesEmpty), quantity a
// full's count (an empty is one), made on nodeID, the line's row. It names the
// press it serves (the claim's node), so a strict kanban admits it, and it works
// no cell (comingToAnotherPosition). It is confirmed by its placement whatever
// the claim says about receipts: nobody receives at that position, and an
// unconfirmed delivery there reads as still coming and holds the next pair.
func (e *Engine) carrierToPosition(nodeID int64, claim *processes.NodeClaim, pos string, quantity int64, origin ordermgr.Origin) (*orders.Order, error) {
	spec := carrierSpec(claim, pos, quantity)
	spec.Process, spec.Origin = &nodeID, origin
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

// primeNodeLock returns the per-cell prime mutex, creating it on first use.
// Keyed by the claim's CORE node name so every process_node row that shares
// one physical cell serialises against the same lock — the in-flight count it
// protects is itself scoped by delivery node, and a shared core node carries
// many process_node rows for one slot.
func (e *Engine) primeNodeLock(claim *processes.NodeClaim) cellLock {
	key := ""
	if claim != nil {
		key = claim.CoreNodeName
	}
	m, _ := e.primeResv.LoadOrStore(key, &lockcheck.Mutex[lockorder.Prime]{})
	return cellLock{mu: m.(*lockcheck.Mutex[lockorder.Prime]), e: e}
}

// cellLock is a cell's prime lock. A section under it may create orders, and a
// release wake raised there runs a release act, which takes node locks: nodes
// rank before cells (internal/lockorder), so the wake is never drained under
// the cell's lock. The section counts in flight, as a release act's does
// (lockNodes); on a started Edge the intent worker drains every wake anyway.
type cellLock struct {
	mu *lockcheck.Mutex[lockorder.Prime]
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

// occupancyKnownNodesOnly re-reads an "empty" telemetry answer as occupied when
// the node it names is not one Core knows: Core answers an unknown node as
// present and unoccupied, and a typo'd or reaped PairedCoreNode would read
// vacant and take a carrier every cycle. An empty known-node set (a fresh
// Edge, a restart) is no evidence a name is wrong, so it skips the check
// rather than suppress every prime (as coreNodeNameIsUnknown does in
// www/handlers_process_nodes.go). It runs under the cell's lock on every
// REQUEST, over the names derived when the list arrived (knownCoreNames).
// PIN: TestOccupancyKnownNodesOnly_ReadsTheListHeld
func (e *Engine) occupancyKnownNodesOnly(occ map[string]bool, nodeName string) map[string]bool {
	known, held := e.knownCoreNames()
	if held == 0 {
		log.Printf("[occupied-check] node %s: core node list is EMPTY, so the line's positions could not be "+
			"checked against Core's plant — reading telemetry as-is. This is not a pass: Core has "+
			"not been heard from.", nodeName)
		return occ
	}
	out := make(map[string]bool, len(occ))
	for name, occupied := range occ {
		out[name] = occupied
		if occupied || known[name] {
			continue
		}
		log.Printf("[occupied-check] node %s: position %q is not a node Core knows (%d known) — reading it "+
			"as occupied, no delivery or prime. Check the spelling against the node picker, or sync nodes if Core "+
			"has just been reconfigured.", nodeName, name, held)
		out[name] = true
	}
	return out
}

// recordKnownNodesOnly is occupancyKnownNodesOnly over Core's record of a set
// of positions: a name the record answers empty and Core's node list does not
// know cannot answer (it is never an empty), read by the same rule and logged
// the same way. Every other answer stands.
func (e *Engine) recordKnownNodesOnly(record map[string]binAnswer, nodeName string) map[string]binAnswer {
	occ := make(map[string]bool, len(record))
	for n, a := range record {
		occ[n] = a.bin()
	}
	known := e.occupancyKnownNodesOnly(occ, nodeName)
	out := make(map[string]binAnswer, len(record))
	for n, a := range record {
		if a == binNone && known[n] {
			a = binUnanswered
		}
		out[n] = a
	}
	return out
}

// openEpisodeForProduce opens or joins the evacuate-direction episode.
//
// Best-effort: observability must never fail an evacuation. A full bin gets
// taken away whether or not we could record why.
func (e *Engine) openEpisodeForProduce(
	node *processes.Node, runtime *processes.RuntimeState,
	claim *processes.NodeClaim, plan *ProducePlan, trigger string,
) ordermgr.Origin {
	// The claim's part on hand, the count the level sweep asks on
	// (RuntimeState.ClaimPartOnHand): none where the bin holds another part's
	// parts.
	remaining := runtime.ClaimPartOnHand(claim)
	// DISCRETIONARY on this side means an operator called a swap on a bin the
	// system does not consider full. Same rule as the consume side: flag it,
	// conclude nothing. The count may be wrong, the capacity may be wrong, or
	// the operator may be clearing the line for a reason the system cannot see.
	discretionary := trigger == protocol.EpisodeTriggerOperator &&
		claim.UOPCapacity > 0 && remaining < claim.UOPCapacity &&
		// A bin of another part's parts the system swaps at once.
		!runtime.HoldsAnotherPartsParts(claim)

	// No direction argument — see openCellEpisode. This path's claim is a produce
	// one, and RequestEmptyBin's claim is the SAME produce claim: both now open
	// or join the one episode for this cell's circle, where before this site
	// opened an evacuate row and that one opened a supply row for the same cell.
	originID, _, err := e.openCellEpisode(
		node.ProcessID, claim, trigger,
		plan.OrderCount(), remaining, discretionary,
	)
	if err != nil {
		e.logFn("demand_episode: open %s episode node=%s: %v", claim.Role, node.Name, err)
	}
	if originID == "" {
		// No episode, so nothing to attach to. Say NOTHING rather than
		// guessing: an unstated class lets Core classify, where a wrong one
		// here would be indistinguishable from a real answer.
		return ordermgr.Origin{}
	}
	return ordermgr.Attached(originID)
}

// applyProducePlan is the impure half of the produce-finalize pipeline:
// it manifests the filled bin, dispatches the planned complex orders,
// resets node UOP, and re-reads the resulting orders. Direction-specific
// glue around the shared SwapDispatch.
func (e *Engine) applyProducePlan(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, plan *ProducePlan, origin ordermgr.Origin) (*NodeOrderResult, error) {
	nodeID := node.ID
	if plan.SimpleMove {
		return e.applyProduceEmptyLine(node, claim, plan, origin)
	}

	// THE CHAIN FIRST, THEN THE SWAP (createClearsThenPrimes says why the order
	// is load-bearing). With no swap (a finalizing request with nothing counted)
	// the chain is the whole round: no manifest, no dispatch, and NO runtime
	// order slots, which belong to the head node's serial-order machinery for
	// swap cycles.
	chain, err := e.createClearsThenPrimes(node, claim, plan.Chain, 1, origin)
	if err != nil {
		return nil, err
	}
	if plan.Dispatch == nil {
		return &NodeOrderResult{PrimeOrders: chain, ProcessNodeID: nodeID}, nil
	}

	// No paperwork here, in any mode: the bin keeps filling until the
	// operator's RELEASE, which finalizes it (finalizeDepartingProduce). The
	// runtime ORDER pointers stamp below (release resolution and the
	// swap_ready gate depend on them).
	orderA, orderB, err := e.createSwapOrders(nodeID, 1, plan.Dispatch, origin)
	if err != nil {
		return nil, err
	}

	var orderBID *int64
	if orderB != nil {
		orderBID = &orderB.ID
	}
	if err := e.db.UpdateProcessNodeRuntimeOrders(nodeID, &orderA.ID, orderBID); err != nil {
		log.Printf("produce: update runtime orders for node %d: %v", nodeID, err)
	}
	if orderB != nil {
		// Return-error on failure: see comment in
		// operator_stations.go:LinkOrderSiblings call site.
		if err := e.db.LinkOrderSiblings(orderA.ID, orderB.ID); err != nil {
			return nil, fmt.Errorf("link order siblings %d↔%d: %w", orderA.ID, orderB.ID, err)
		}
	}

	orderA, err = e.refreshOrder(orderA.ID)
	if err != nil {
		return nil, err
	}
	if orderB != nil {
		orderB, err = e.refreshOrder(orderB.ID)
		if err != nil {
			return nil, err
		}
	}

	if orderB == nil {
		return &NodeOrderResult{Order: orderA, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
	}
	return &NodeOrderResult{OrderA: orderA, OrderB: orderB, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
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

// refreshOrder re-reads an order after the runtime-orders write so the
// caller sees the updated process_node_id linkage in the response.
func (e *Engine) refreshOrder(orderID int64) (*orders.Order, error) {
	o, err := e.db.GetOrder(orderID)
	if err != nil {
		log.Printf("produce: re-read order %d after runtime update: %v", orderID, err)
		return nil, fmt.Errorf("re-read order %d: %w", orderID, err)
	}
	return o, nil
}

// nameRefillBin names the operator's chosen held partial on the swap's fetch:
// the pickup at the node the claim's refill comes from (refillPickup: its
// keep-staged spot, else its inbound source), found by that node, not as the
// first Empty pickup (an index press's Robot 2 opens by lifting the empty on
// deck). Core lifts that bin where it stands. A swap that fetches nothing in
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
