package engine

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// NodeOrderResult is what an operator's material action returns. It carries
// no cycle mode: a produce round with no swap and a consume downgrade would
// both read "simple", so a reader keys on the swap legs.
// PIN: TestNodeOrderResultHasNoCycleMode
type NodeOrderResult struct {
	Order  *storeorders.Order `json:"order,omitempty"`
	OrderA *storeorders.Order `json:"order_a,omitempty"`
	OrderB *storeorders.Order `json:"order_b,omitempty"`
	// PrimeOrders are a press's chain, created ahead of the swap or beside the
	// delivery to a vacant line: its clears, then its primes
	// (createClearsThenPrimes). Empty for any other claim, and for a press whose
	// dependent positions were ready.
	PrimeOrders   []*storeorders.Order `json:"prime_orders,omitempty"`
	ProcessNodeID int64                `json:"process_node_id"`
}

// primary is the order a caller that reports one order names: the plain order,
// the first leg of a swap, or the first order of the chain when the round has
// no swap (a cold press).
func (r *NodeOrderResult) primary() *storeorders.Order {
	switch {
	case r == nil:
		return nil
	case r.Order != nil:
		return r.Order
	case r.OrderA != nil:
		return r.OrderA
	case len(r.PrimeOrders) > 0:
		return r.PrimeOrders[0]
	}
	return nil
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

// cellRead is one bins-table read of a claim's cell (claimOccupancy).
type cellRead struct {
	// record is Core's bins record of the cell (coreRecordAt), keyed by core
	// node name, every position asked in it: the line and its dependent
	// positions, each a bin, none, or cannot answer.
	record map[string]binAnswer
	// deck is the row the table answered for each dependent position (what
	// stands there, for chainReadiness); a position it could not answer for
	// has none.
	deck map[string]protocol.NodeBinsRow
	spot spotRead
	// spotWhy is why the table could not answer for a kept spot (Actable's
	// reason, or NotActableUnwatched for no row); blank when it answered,
	// whatever it said, and for a claim that keeps no spot.
	spotWhy string
}

// claimOccupancy reads, from the bins table, occupancy for the head node plus
// the claim's dependent positions, the rows standing at those positions, and
// the claim's spot. A name the table cannot answer for reads occupied
// — the safe default that suppresses both the downgrade and any paired-prime
// emission, so a table that is not current cannot dispatch phantom deliveries.
func (e *Engine) claimOccupancy(claim *processes.NodeClaim) cellRead {
	occ := map[string]binAnswer{}
	if claim == nil {
		return cellRead{record: occ}
	}
	// The head is asked even when blank (isOccupied reads a blank or missing
	// name as occupied). The dependent positions are a press's alone: a
	// sequential partner is its own claim's line and is not asked.
	names := append([]string{claim.CoreNodeName}, claim.DependentPositions()...)
	// A KEEP-STAGED CLAIM ASKS ABOUT ITS SPOT IN THE SAME READ: one more name.
	// The spot's row is kept whole (whether a bin stands there and what it
	// carries) and stays out of the map, which answers only for the line's own
	// positions.
	asked := names
	spot := spotNode(claim)
	if spot != "" {
		asked = append(append([]string(nil), names...), spot)
	}
	// A name the table does not answer as empty or occupied reads occupied, the
	// suppressing answer: a stale "empty" would downgrade a swap to a move that
	// waits behind the bin it was meant to remove. A table BinsActable refuses
	// reads every name occupied and the spot unread (spotWhy). The log names
	// why: not_actable, unwatched (no row) or unknown (a name Core does not have).
	rows, err := e.binsForDecision(asked...)
	if err != nil {
		log.Printf("[occupied-check] nodes %v: occupancy=%s (%s), assuming occupied", names, OccupancyOutcome(err), binsWhy(err))
		for _, n := range names {
			occ[n] = binUnanswered
		}
		cell := cellRead{record: occ}
		if spot != "" {
			cell.spotWhy = binsWhy(err)
		}
		return cell
	}
	for _, n := range names {
		var why string
		occ[n], why = coreRecordAt(rows, n)
		switch why {
		case "":
		case NotActableUnwatched:
			log.Printf("[occupied-check] node %s: occupancy=%s, assuming occupied", n,
				OccupancyOutcome(&BinsNotCurrent{Node: n, Why: NotActableUnwatched}))
		default:
			log.Printf("[occupied-check] node %s: occupancy=unknown (state %q), assuming occupied", n, rows[n].State)
		}
	}
	cell := cellRead{record: occ}
	for _, pos := range claim.DependentPositions() {
		if r, ok := rows[pos]; ok {
			if cell.deck == nil {
				cell.deck = map[string]protocol.NodeBinsRow{}
			}
			cell.deck[pos] = r
		}
	}
	if r, ok := rows[spot]; ok && spot != "" {
		cell.spot = readOfBinsRow(r, e.PayloadBinTypes())
	} else if spot != "" {
		cell.spotWhy = NotActableUnwatched
	}
	return cell
}

// requestOccupancy is what a REQUEST reads of its cell's positions, for both
// roles (planVacantLine is one decision for both): Core's record of the cell
// (claimOccupancy's, through recordKnownNodesOnly, so a name Core's list does
// not know cannot answer) with the head read by the one answer to "is there a
// bin on this node" (binOnNode, through heldByItsOwnLanding, over the runtime
// row the request already holds: no read of its own), and every position read
// as REQUEST reads it: a bin unless the answer is none (binAnswer.bin). held
// reports a head held by its landing alone, which the caller gates as it gates
// a vacant line's delivery (gateLineRows). The process clock, the landing's
// lineside_at's.
func (e *Engine) requestOccupancy(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim,
	cell cellRead) (occupancy map[string]bool, held bool) {
	return heldByItsOwnLanding(node, runtime, claim, e.recordKnownNodesOnly(cell.record, node.Name), clock.Now())
}

// requestNodeFromClaim constructs orders using style_node_claims routing.
// Builds a ConsumePlan (pure validation + dispatch shape) and applies it.
// If the node is physically empty (no bin per Core telemetry), the planner
// downgrades any non-simple swap mode to a simple move — there is nothing
// to swap out. A person's press on a kept spot the bins table cannot answer
// for is held and answered ErrAskPending (answerLocked).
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

	// ONE CELL, ONE DECISION AT A TIME. The occupancy read, the plan and the
	// apply run under the cell's prime lock, as the produce request does: a
	// keep-staged spare this request takes must not be taken or sent back by a
	// second request or the keep-staged keeper deciding in the same moment.
	mu := e.primeNodeLock(claim)
	mu.Lock()
	defer mu.Unlock()

	res, err := e.requestNodeLocked(g, node, runtime, claim, quantity, trigger)
	return res, e.answerLocked(node, claim, trigger, err, e.heldAgain(node.ID, claim,
		func(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) error {
			if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
				return err
			}
			_, err := e.requestNodeLocked(g, node, runtime, claim, quantity, trigger)
			return err
		}))
}

// requestNodeLocked is requestNodeFromClaim under the cell's lock, from the
// re-asked changeover gate to the orders; a held REQUEST fires through it too
// (heldAgain).
func (e *Engine) requestNodeLocked(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, quantity int64, trigger string) (*NodeOrderResult, error) {
	autoConfirm := false
	if claim != nil {
		autoConfirm = claim.AutoConfirm || e.cfg.AutoConfirm()
	}
	// A changeover can arm while this request waits for the cell: its start
	// holds its lines' prime locks (lockCells). So the gate is asked again under
	// the lock, the changeover row re-read (recheck), and the request refused
	// rather than build an outgoing-style swap no changeover leg owns.
	g.recheck(e)
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	coming, err := e.guardLineRequest(node, runtime, claim)
	if err != nil {
		return nil, err
	}

	// Read through occupancyKnownNodesOnly, as the produce request reads it: Core
	// answers a node it does not have as present and empty, and a head or paired
	// position named wrong would read vacant on every request.
	cell := e.claimOccupancy(claim)
	occupancy, heldByLanding := e.requestOccupancy(node, runtime, claim, cell)
	deck := Deck{Rows: cell.deck, Coming: coming, Kinds: e.CoreNodeKinds()}

	// The evac leg lifts whatever is ON the cell, which is not always the style
	// being requested; it is aimed at this claim's outbound, and Core sends a
	// carrier of another part to its own claim's outbound (dispatch's
	// by-contents choice).
	atSpot, err := e.readSpotAtRequest(node, claim, cell)
	if err != nil {
		return nil, err
	}
	planClaim, takeSpare := requestClaim(claim, atSpot)

	plan, err := BuildConsumePlan(node, runtime, planClaim, quantity, occupancy, deck, autoConfirm)
	if err != nil {
		return nil, err
	}
	if !takeSpare && takesComingSpare(claim, atSpot, plan.Dispatch) {
		takeSpare = true
		if plan, err = BuildConsumePlan(node, runtime, claim, quantity, occupancy, deck, autoConfirm); err != nil {
			return nil, err
		}
	}
	// The downgrade ignores what the cell has in flight, so it could mint a
	// second delivery into a position a robot is coming to fill: gateLineRows
	// gates it here, before the log line, so "downgrading" means vacant AND
	// nothing coming. Not in BuildConsumePlan: the planner is pure, this a read.
	downgraded := plan.DowngradedFromSwapMode != ""
	if takeSpare && plan.SimpleMove && downgraded {
		plan.SimpleSource = spotNode(claim)
	}
	if err := e.gateLineRows(node, claim, downgraded || heldByLanding); err != nil {
		return nil, err
	}
	if downgraded {
		log.Printf("[request-material] node %s is empty (no bin), downgrading %s to simple delivery (chain: clear %d, prime %v)",
			node.Name, plan.DowngradedFromSwapMode, len(plan.Chain.Clear), plan.Chain.Prime)
	}

	// A source Core reports dry is not refused: the pair parks on
	// waiting_for_material until stock lands, and a second request meets the
	// swap in flight, so nothing re-arms it.
	// PIN: TestDrySource_APairQueuesAndDoesNotReArm

	e.restartAtRequest(node, claim, trigger)

	// The demand episode opens after the plan exists and before any order does,
	// so its expected orders are the plan's own count; every order from here on,
	// the primes and both swap legs included, belongs to it.
	origin := e.openEpisodeForConsume(node, runtime, claim, plan, trigger)

	return e.applyConsumePlan(node, claim, plan, origin)
}

// openEpisodeForConsume opens or joins the supply-direction episode for a
// consume request and returns the origin to stamp on its orders. It is
// best-effort: an episode that cannot be opened logs and returns no origin,
// and the request goes on.
func (e *Engine) openEpisodeForConsume(
	node *processes.Node, runtime *processes.RuntimeState,
	claim *processes.NodeClaim, plan *ConsumePlan, trigger string,
) orders.Origin {
	// The claim's part on hand, the count the level sweep asks on
	// (RuntimeState.ClaimPartOnHand): the episode is that part's.
	remaining := runtime.ClaimPartOnHand(claim)
	// Discretionary: an operator asked above the reorder point. It records that
	// it happened and says nothing about whether the count or the operator was
	// right.
	discretionary := trigger == protocol.EpisodeTriggerOperator &&
		claim.ReorderPoint > 0 && remaining > claim.ReorderPoint

	// No direction argument: the claim carries the role.
	originID, _, err := e.openCellEpisode(
		node.ProcessID, claim, trigger,
		plan.OrderCount(), remaining, discretionary,
	)
	if err != nil {
		e.logFn("demand_episode: open %s episode node=%s: %v", claim.Role, node.Name, err)
	}
	if originID == "" {
		// No episode: no origin, so Core classifies the order rather than read
		// a guess as a real answer.
		return orders.Origin{}
	}
	return orders.Attached(originID)
}

// applyConsumePlan is the impure half of the consume-request pipeline:
// it issues the move order or planned complex order(s), records the
// runtime-orders linkage, and re-reads the resulting orders. Direction-
// specific glue around the shared SwapDispatch.
func (e *Engine) applyConsumePlan(node *processes.Node, claim *processes.NodeClaim, plan *ConsumePlan, origin orders.Origin) (*NodeOrderResult, error) {
	nodeID := node.ID

	if plan.SimpleMove {
		order, err := e.orderMgr.CreateMoveOrder(&nodeID, plan.Quantity, plan.SimpleSource, plan.SimpleDest, plan.AutoConfirm, origin)
		if err != nil {
			return nil, err
		}
		if err := e.db.SetProcessNodeRuntimeActiveOrder(nodeID, &order.ID); err != nil {
			e.logFn("station: update runtime orders for node %d: %v", nodeID, err)
		}
		order, err = e.refreshOrderStation(order.ID)
		if err != nil {
			return nil, err
		}
		// The head order is already created and is not rolled back if a clear or
		// a prime fails; the error is returned so the operator sees that the
		// chain was incomplete.
		chain, err := e.createClearsThenPrimes(node, claim, plan.Chain, plan.Quantity, origin)
		if err != nil {
			return nil, err
		}
		return &NodeOrderResult{Order: order, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
	}

	// THE CHAIN FIRST, THEN THE SWAP: createClearsThenPrimes says why the order
	// is load-bearing.
	chain, err := e.createClearsThenPrimes(node, claim, plan.Chain, plan.Quantity, origin)
	if err != nil {
		return nil, err
	}
	orderA, orderB, err := e.createSwapOrders(nodeID, plan.Quantity, plan.Dispatch, origin)
	if err != nil {
		return nil, err
	}

	var orderBID *int64
	if orderB != nil {
		orderBID = &orderB.ID
	}
	if err := e.db.UpdateProcessNodeRuntimeOrders(nodeID, &orderA.ID, orderBID); err != nil {
		e.logFn("station: update runtime orders for node %d: %v", nodeID, err)
	}
	// The durable pair link: the runtime slots can be cleared before release,
	// and store.ResolveSwapPair (the release and ComputeSwapReady) finds the
	// pair by the sibling pointer. A failed link is returned, not swallowed: an
	// unlinked pair would never show RELEASE.
	if orderB != nil {
		if err := e.db.LinkOrderSiblings(orderA.ID, orderB.ID); err != nil {
			return nil, fmt.Errorf("link order siblings %d↔%d: %w", orderA.ID, orderB.ID, err)
		}
	}

	orderA, err = e.refreshOrderStation(orderA.ID)
	if err != nil {
		return nil, err
	}
	if orderB != nil {
		orderB, err = e.refreshOrderStation(orderB.ID)
		if err != nil {
			return nil, err
		}
	}

	if orderB == nil {
		return &NodeOrderResult{Order: orderA, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
	}
	return &NodeOrderResult{OrderA: orderA, OrderB: orderB, PrimeOrders: chain, ProcessNodeID: nodeID}, nil
}

// refreshOrderStation re-reads an order after the runtime-orders write
// using the consume side's e.logFn diagnostic surface.
func (e *Engine) refreshOrderStation(orderID int64) (*storeorders.Order, error) {
	o, err := e.db.GetOrder(orderID)
	if err != nil {
		e.logFn("station: re-read order %d after runtime update: %v", orderID, err)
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
