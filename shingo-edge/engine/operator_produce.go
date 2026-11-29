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

// RequestProduceSwap (formerly FinalizeProduceNode — the /finalize route
// keeps its name) dispatches the order(s) to remove the filled bin and bring
// the next empty. Builds a ProducePlan (pure validation + dispatch shape)
// and then applies it. Swap-mode dispatch shape is shared with consume
// via SwapDispatch — the robot doesn't care whether the bin is filling
// or emptying, the choreography is the same.
//
// This call only REQUESTS robots, in every mode. The count splits at the
// operator's RELEASE (owner, 2026-09-30): the manifest, the ingest and the
// slot clear — the actual "finalize" — happen at the release of the leg that
// takes the bin away (finalizeDepartingProduce), because every part pressed
// between this call and RELEASE still belongs to the departing bin.
// RequestProduceSwap is the OPERATOR entry point for the evacuate direction —
// the mirror of RequestNodeMaterial, with the same dual-trigger shape. Tick-
// driven callers use requestProduceSwapFor with the autoreorder trigger.
//
// pick is the bin the operator chose from a finish-later claim's held partials
// (the REQUEST list): the swap's fetch names it, so Core lifts that carrier
// to finish and no other. 0 lets Core choose, oldest held first.
func (e *Engine) RequestProduceSwap(nodeID int64, pick int64) (*NodeOrderResult, error) {
	return e.requestProduceSwapPick(nodeID, protocol.EpisodeTriggerOperator, pick)
}

// requestProduceSwapFor is the automatic produce swap, on the rows the level
// sweep holds (the node, its runtime row and the claim it resolved, which
// loadActiveNode would read again) and its gate's guard reads (P5). Pinned by
// TestLevelSweep_WhatTheAsksMint.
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
// are about the parts run only for the request that finalizes (produceAsk).
func (e *Engine) produceRequest(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, ask produceAsk) (*NodeOrderResult, error) {
	// The guards read the changeover, the process, the claims and the task once
	// for the call (guardReads, decision 48).
	g := readsFor(ask.reads, node)
	// The changeover gate (A2, hop 2026-07-23, folded with the participant
	// gate: changeoverHolds): refuse outgoing-style relief while a changeover is
	// armed on this process — don't let a produce swap race the cutover.
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	// A5 (hop 2026-07-23): refuse outgoing-style relief when the press's live
	// CATID says the wrong part is physically on it — the ground-truth sibling
	// of the changeover guard above.
	if ask.finalizes {
		if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
			return nil, err
		}
	}

	// The partial-empty prime reads two things and then writes: what is
	// physically on the cell's positions, and what empties are already on
	// their way to them. Both reads and the create that follows sit inside one
	// per-cell lock so a double-tap cannot fire two empties at one vacant
	// position. Cheap: these are operator clicks and autoreorder ticks, not a
	// hot path.
	mu := e.primeNodeLock(claim)
	mu.Lock()
	defer mu.Unlock()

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
	atSpot, err := e.readSpotAtRequest(node, claim, cell.spot)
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
	// THE COUNT IS THE FINALIZING REQUEST'S QUESTION. It finalizes the filled bin
	// a swap takes away, so with no parts counted the swap is dropped, and the
	// chain still goes: an empty to a vacant line and a press's clears and primes
	// take nothing away. A cold press reads RemainingUOPCached == 0 (where the
	// counter tag is not wired it reads 0 always), and a cold press with a vacant
	// paired position is exactly the cell that needs priming, in one tap. With
	// nothing to clear or prime either, the request is refused as before.
	//
	// THE UNWIRED COUNTER HAS A SECOND READER, and this is the place a person
	// looking at RemainingUOPCached will be standing. binDrainedAtCoreNode asks
	// the same field whether a press position has been drained, and the
	// reuse-compatible-bins shortcut skips a press-index swap when it says yes.
	// At a press whose counter is not wired that predicate answers "drained" for
	// every position. It gates nothing today (ReuseCompatibleBins has no plantspec
	// key and no fixture sets it, so it takes an operator flipping the Edge
	// column AND running a changeover), but enabling that flag before wiring the
	// counter would skip swaps that need to happen. Wire the counter first.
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
	e.clearStrandedPark(node, claim, cell.park)
	e.rearmKeepStaged(node, claim)
	e.goAtRequest(node, ask.trigger)

	// The evacuate-direction episode, opened after the plan exists and before
	// any order does — same ordering and same reasoning as the consume side.
	//
	// A round of clears and primes alone (a cold press) opens the episode HERE
	// TOO, deliberately. A prime is a supply move and this is nominally the
	// evacuate entry point, but the cell episode is direction-agnostic by design
	// (see openEpisodeForProduce below): this path and RequestEmptyBin already
	// join the ONE episode for this cell's circle rather than opening a row each.
	// Splitting a supply episode out for such a round would re-create exactly
	// the two-rows-for-one-cell shape that change removed. expected_orders comes
	// from ProducePlan.OrderCount, which counts the chain, for both buttons.
	//
	// A produce node's level runs the OTHER WAY: it fills toward capacity
	// rather than draining toward a reorder point, so "needs attention" is a
	// HIGH reading. The episode still means one thing — this process needs
	// material moved, in this direction — which is why direction is part of the
	// episode key and not a separate kind.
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

// createClearsThenPrimes creates a press's chain (chainReadiness), in this
// order: a clear per wrong carrier on a dependent position, then a prime per
// position, for both roles. Its caller creates the swap's legs after it.
//
// THE ORDER IS LOAD-BEARING. The outbox drains by id over one partition, so
// Core ingests these orders in the order they are created here, and the swap's
// legs after them. A clear first: its named-bin move is what Core's index
// pickup meets when it reserves, and it leaves that carrier to the move
// instead of taking it onto the press (waiting_for_outside). A prime next: it
// is the carrier coming to the position, which the pair then waits for rather
// than fetching a second (W5's "coming"). The swap last, so Core never reserves
// it against a position whose clear or prime it has not yet seen. The residual
// is a lone failed publish re-sent after a later one (protocol/outbox), which
// can invert two of them; accepted.
//
// A clear is a named-bin move of the carrier the bins table holds there to the
// claim's outbound (CreateMoveOrderForBin: it lifts that bin or none, and never
// while a leg places there, which chainReadiness already left out). A prime
// is a carrier to a position other than the line (carrierToPosition).
// quantity is the request's for a consume prime; an empty is one.
//
// Each is created on the head node, as the primes always were, so START's
// cancel and block reach them; none is tracked in runtime slots (those belong
// to the head's serial-order machinery for swap cycles). Both auto-confirm. No
// re-read: every create returns the stored row.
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

// carrierToPosition is the one maker of a carrier to a position of the
// claim's cell other than its line: a prime to an index press's position
// behind the front, a keep-staged refill to its spot. A plain retrieve from
// the claim's inbound source of what the cell carries (carriesEmpty): an
// empty to a produce cell, a full of its part to a consume one (quantity, a
// full's count; an empty is one). nodeID is the row it is made on, the line's.
//
// IT NAMES THE PRESS IT SERVES (the claim's node), so a strict kanban admits
// it, and it is a carrier coming to another position (comingToAnotherPosition)
// that works no cell.
//
// IT IS ALWAYS CONFIRMED BY ITS PLACEMENT, whatever the claim or the plant
// says about receipts: no operator stands at that position to receive it, and
// a delivered, unconfirmed order there reads as still coming, to the Edge and
// to Core, which holds the next pair on waiting_for_outside until Core's sweep
// confirms it (up to ten minutes a cycle). A prime was confirmed by the merged
// auto-confirm signal; a consume prime was a move.
func (e *Engine) carrierToPosition(nodeID int64, claim *processes.NodeClaim, pos string, quantity int64, origin ordermgr.Origin) (*orders.Order, error) {
	spec := carrierSpec(claim, pos, quantity)
	spec.Process, spec.Origin = &nodeID, origin
	return e.orderMgr.CreateRetrieveOrder(spec)
}

// carrierSpec is the retrieve carrierToPosition creates, without the row it is
// made on or the demand it serves. Pure, so a dry run can show the follow-on
// Robot 3's lift makes from the spec the runtime creates rather than a copy of
// it. Pinned by TestRobot3_TheFollowOnsRetrieveSpec.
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

// occupancyKnownNodesOnly re-reads an "empty" telemetry answer as occupied
// when the node it names is not one Core knows.
//
// Core reports an unknown node as a PRESENT entry with Occupied=false
// (shingo-core/www/handlers_telemetry.go) — "there is no bin at a place that
// does not exist", which is true and is the wrong sentence to prime on. A
// typo'd or scenesync-reaped PairedCoreNode would read vacant forever and take a
// carrier every cycle. The missing-entry default already covers a node Core
// declined to answer about; this covers the node Core answered about and does
// not have.
//
// AND IT MUST KNOW WHETHER IT HAD THE INPUT TO CHECK. An EMPTY node set is not
// evidence that a name is wrong — a fresh Edge, a restart or a Kafka gap all
// present that way, and Core answers node-bins over a different transport than
// the node-list sync. So an empty set SKIPS the check and says so, rather than
// suppressing every prime during the startup window and handing the cell back
// the un-sourceable swap this whole path exists to prevent. Same reading as
// coreNodeNameIsUnknown in www/handlers_process_nodes.go.
//
// It runs under the cell's lock on every REQUEST, and reads the names derived
// when the list arrived (knownCoreNames): a name Core's list is keyed by, or the
// bare name of a group child kept qualified (SetCoreNodes keeps the qualified
// form when two children collide on one bare name). No copy of the list per
// REQUEST: TestOccupancyKnownNodesOnly_ReadsTheListHeld.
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
	remaining := 0
	if runtime != nil {
		remaining = runtime.RemainingUOPCached
	}
	// DISCRETIONARY on this side means an operator called a swap on a bin the
	// system does not consider full. Same rule as the consume side: flag it,
	// conclude nothing. The count may be wrong, the capacity may be wrong, or
	// the operator may be clearing the line for a reason the system cannot see.
	discretionary := trigger == protocol.EpisodeTriggerOperator &&
		claim.UOPCapacity > 0 && remaining < claim.UOPCapacity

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

// dispatchComplexLeg issues a single complex order with the right auto-
// confirm wiring. Direction-agnostic — produce passes quantity=1 (the
// bin), consume passes the operator-requested quantity. processNodeName
// is the line node both legs of a swap belong to (= claim.CoreNodeName);
// threaded into ComplexOrderRequest.ProcessNode so Core picks the line
// bin for order.BinID.
// dispatchComplexLeg creates one leg of a swap.
//
// THE ORIGIN IS ON THE SIGNATURE AND PASSED BY THE CALLER, never resolved
// inside. This function is SHARED with origin-less callers, and a lookup here
// would have to guess which episode a leg belongs to from the node — which is
// exactly the read-time attribution the stamp-forward rule exists to avoid.
// The caller knows, because the caller opened the episode.
//
// Both legs of a pair are given the SAME origin: one fire of the plan is one
// demand served by two rows.
// dispatchPairedLeg is dispatchComplexLeg for a leg whose uuid was minted with
// its partner's. Same wiring; the only difference is that the uuid arrives
// rather than being invented inside the create.
//
// createSwapOrders is its one caller.
func (e *Engine) dispatchPairedLeg(nodeID int64, quantity int64, steps []protocol.ComplexOrderStep, deliveryNode, processNodeName string, autoConfirm bool, siblingUUID, orderUUID string, origin ordermgr.Origin) (*orders.Order, error) {
	dn := deliveryNode
	if autoConfirm {
		dn = ""
	}
	return e.orderMgr.CreateComplexOrderPaired(&nodeID, quantity, dn, processNodeName, steps, autoConfirm, "", siblingUUID, orderUUID, origin)
}

// createSwapOrders creates a normal swap's orders in creation order
// (SwapDispatch.Orders), the second naming the first as its sibling and back.
// quantity is the consume request's, 1 on produce (the bin).
//
// BOTH UUIDS BEFORE EITHER CREATE, for the consume and the produce request
// alike, as the changeover does. Each leg goes in already naming its partner,
// so neither is ever unpaired and creation order stops being a correctness
// input (CreateComplexOrderPaired). The consume request once minted leg A's
// uuid inside its create, so A reached Core naming no sibling and was a solo
// order on its own intake pass: the pair rule never saw it. Creation ORDER is
// unchanged and still deliberate: the outbox drains strictly ORDER BY id, so A
// is the leg Core is asked for first.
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
// keep-staged spot, else its inbound source). Core lifts that bin where it
// stands, so the carrier the operator chose is the one that comes, and no
// other is sought.
//
// BY THE NODE, NOT "THE FIRST EMPTY PICKUP". When Robot 2 refills an index
// press its leg opens by lifting the empty on deck, which is Empty-flagged and
// no fetch, and the pick was named there, on a bin that is not at that node.
//
// A swap that fetches nothing in its pair (sequential: the backfill is made
// after the removal) cannot carry the pick, and refuses it by name rather than
// dropping it.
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
