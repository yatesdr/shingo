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

// NodeOrderResult is what an operator's material action returns.
//
// NO cycle_mode. It had no reader anywhere — and worse, it could not have
// been a useful one: a produce round with no swap and a consume downgrade both
// report "simple", so the one discrimination anyone would reach for it to make
// is the one it cannot make; a reader keys on the swap legs, and a test
// forbids the cycle_mode reading. A field that is unread AND fenced off by a
// test is not costing a line, it is a trap; the round-3 body audit is what
// settled removing it.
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

// RequestNodeMaterial is the OPERATOR entry point for the supply direction.
//
// The trigger matters to the demand episode and cannot be inferred here:
// neither entry point checks AutoReorder or the level, so an operator can
// request on a node the system considers perfectly fine. Tick-driven callers
// use requestNodeMaterialFor with the autoreorder trigger instead.
func (e *Engine) RequestNodeMaterial(nodeID int64, quantity int64) (*NodeOrderResult, error) {
	return e.requestNodeMaterialFor(nodeID, quantity, protocol.EpisodeTriggerOperator)
}

// requestNodeMaterialFor reads the node, its runtime row and its claim
// (loadActiveNode) and asks. The level sweep, which holds those rows, asks
// requestNodeFromClaim with them and its gate's guard reads (P5).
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
	park protocol.NodeBinsRow
}

// claimOccupancy reads, from the bins table, occupancy for the head node plus
// the claim's dependent positions, the rows standing at those positions, and
// the claim's spot and park. A name the table cannot answer for reads occupied
// — the safe default that suppresses both the downgrade and any paired-prime
// emission, so a table that is not current cannot dispatch phantom deliveries.
func (e *Engine) claimOccupancy(claim *processes.NodeClaim) cellRead {
	occ := map[string]binAnswer{}
	if claim == nil {
		return cellRead{record: occ}
	}
	// The head node unconditionally, EVEN IF BLANK: the map is keyed by the
	// names asked about and isOccupied treats a missing key as occupied, so
	// dropping a blank head here would change a suppressing answer into a
	// permissive one. The extensions come from the claim's geometry, and only
	// for a press — a sequential partner is its own claim's line, not a
	// position this cell's swap works, and must not be queried.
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
	// A SINGLE-ROBOT CLAIM ASKS ABOUT ITS OUTBOUND STAGING TOO, in the same read,
	// for a bin a cancelled changeover's leg left parked there (parkAsked). Its
	// row stays out of the map as well.
	if parkAsked(claim) {
		asked = append(append([]string(nil), asked...), claim.OutboundStaging)
	}
	// THE MAP IS FILLED FROM THE REQUESTED NAMES, and every name the bins table
	// does not answer as a place that is empty or occupied reads `occupied` —
	// the suppressing answer (site 11 of the reads). Downstream,
	// BuildConsumePlan only downgrades a swap mode or emits a paired prime when
	// a node reads NOT occupied, so an all-occupied map suppresses both: a
	// stale "empty" would downgrade a swap to a simple move that then waits
	// behind the resident bin it was meant to remove. So:
	//   - a table that may not be decided from (BinsActable): every name
	//     occupied, the spot unread, no park;
	//   - a name with no row (not on the watch list): occupied;
	//   - a name Core has no node for, or a group: occupied (an unknown name
	//     is never an empty; over HTTP Core answered it as an empty node).
	//
	// Which it was is logged in the OccupancyOutcome vocabulary, an
	// over-ordering incident being reconstructable from logs: not_actable for
	// the table's rule, unwatched for a missing row, unknown for a name Core
	// does not have.
	rows, err := e.binsForDecision(asked...)
	if err != nil {
		log.Printf("[occupied-check] nodes %v: occupancy=%s (%s), assuming occupied", names, OccupancyOutcome(err), binsWhy(err))
		for _, n := range names {
			occ[n] = binUnanswered
		}
		return cellRead{record: occ}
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
	if parkAsked(claim) && claim.OutboundStaging != claim.CoreNodeName {
		cell.park = rows[claim.OutboundStaging]
	}
	if r, ok := rows[spot]; ok && spot != "" {
		cell.spot = readOfBinsRow(r, e.PayloadBinTypes())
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
// to swap out.
func (e *Engine) requestNodeFromClaim(g *guardReads, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, quantity int64, trigger string) (*NodeOrderResult, error) {
	// The guards read the changeover, the process, the claims and the task once
	// for the call (guardReads, decision 48).
	g = readsFor(g, node)
	// The changeover gate (A2, hop 2026-07-23, folded with the participant
	// gate: changeoverHolds): refuse outgoing-style relief while a changeover is
	// armed on this process — don't let a produce/consume swap race the cutover.
	if err := e.guardChangeover(g, node, claim); err != nil {
		return nil, err
	}
	// A5 (hop 2026-07-23): refuse outgoing-style relief when the press's live
	// CATID says the wrong part is physically on it — the ground-truth sibling
	// of the changeover guard above.
	if err := e.guardCatidMismatchIn(g, node, claim); err != nil {
		return nil, err
	}

	autoConfirm := false
	if claim != nil {
		autoConfirm = claim.AutoConfirm || e.cfg.AutoConfirm()
	}
	// ONE CELL, ONE DECISION AT A TIME. The occupancy read, the plan and the
	// apply run under the cell's prime lock, as the produce request does: a
	// keep-staged spare this request takes must not be taken or sent back by a
	// second request or the keep-staged keeper deciding in the same moment.
	mu := e.primeNodeLock(claim)
	mu.Lock()
	defer mu.Unlock()

	// A CHANGEOVER CAN ARM WHILE THIS REQUEST WAITS FOR THE CELL. A changeover
	// start holds the prime lock of a keep-staged line and of a press it changes
	// for its whole body, so a request that passed the gate above can be let in
	// only after the changeover is armed. Asked again under the lock, for every
	// claim, it is refused like any request against an armed changeover instead
	// of building an outgoing-style swap that no changeover leg owns. Only the
	// changeover row is read again (recheck).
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
	atSpot, err := e.readSpotAtRequest(node, claim, cell.spot)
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
	// THE DOWNGRADE IS THE ONE DECISION THAT IGNORES WHAT THIS CELL ALREADY HAS
	// IN FLIGHT, and it is the decision that mints a second delivery into a
	// position a robot is on its way to fill. Gate it here (gateLineRows, as the
	// produce request does), before the log line below, so "downgrading … to
	// simple delivery" keeps meaning what it says: the position is vacant AND
	// nothing is coming. Here and not in BuildConsumePlan because the planner is
	// pure and the witness is a DB read.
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

	// A SOURCE CORE REPORTS DRY QUEUES (owner: "queue is correct, it's trying
	// to source a part"). The pair is created and parks on waiting_for_material,
	// and goes when stock lands. The Springfield 2026-07-21 churn that a refusal
	// here once prevented (two legs created and cancelled together, hundreds of
	// times in one changeover) needed the evac to die alone and cancel its
	// supply; under the pair rule Core parks both legs of a pair together, and
	// the episode counts the parked pair, so nothing re-arms it
	// (TestDrySource_APairQueuesAndDoesNotReArm).

	e.clearStrandedPark(node, claim, cell.park)
	e.rearmKeepStaged(node, claim)
	e.goAtRequest(node, trigger)

	// The demand episode is opened HERE — after the plan exists and before any
	// order does. That ordering is the whole reason expected_orders can be the
	// plan's own order count rather than a guess: the system's stated intent,
	// captured once, at the moment it is stated.
	//
	// Everything from here on belongs to this episode, including the primes and
	// both swap legs. Choreography is not demand.
	origin := e.openEpisodeForConsume(node, runtime, claim, plan, trigger)

	return e.applyConsumePlan(node, claim, plan, origin)
}

// openEpisodeForConsume opens or joins the supply-direction episode for a
// consume request.
//
// Best-effort throughout: observability must never fail a material request. A
// cell that needs a bin gets its bin whether or not we could record why.
func (e *Engine) openEpisodeForConsume(
	node *processes.Node, runtime *processes.RuntimeState,
	claim *processes.NodeClaim, plan *ConsumePlan, trigger string,
) orders.Origin {
	remaining := 0
	if runtime != nil {
		remaining = runtime.RemainingUOPCached
	}
	// DISCRETIONARY: an operator asked on a node the system reads as fine.
	// Either the ledger is wrong, or the reorder point is too low, or the
	// operator knows something the count does not. FLAG, DO NOT CONCLUDE —
	// this records that it happened and says nothing about who was right.
	discretionary := trigger == protocol.EpisodeTriggerOperator &&
		claim.ReorderPoint > 0 && remaining > claim.ReorderPoint

	// No direction argument: the claim carries the role, and this path's claim is
	// a consume one. Passing the word here was how the backfill site came to pass
	// the wrong word at its own.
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
	// Durable supply ↔ evac linkage. The runtime slots above can be
	// dropped by completion-time cleanup (per-order terminal clear, or a
	// changeover cancel) before release fires; the sibling
	// pointer survives so ReleaseStagedOrders and the supply guard can
	// still identify the pair.
	//
	// Return-error on failure: ComputeSwapReady's order-graph predicate
	// keys on the sibling pointer. A silent linkage miss here would
	// leave the operator with a pair the system can't recognize as
	// coordinated — swap_ready stays false, modal shows WAITING FOR
	// OTHER ROBOT with no escape. Aborting is the safer failure mode
	// because orderA/orderB are still recoverable via admin orders.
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

// CanAcceptOrders reports whether a process node can accept new orders.
// Returns false with a human-readable reason if the node is unavailable.
// Consolidates all availability checks: active/staged order, changeover.
//
// For manual_swap nodes, the serial order constraint (ActiveOrderID/StagedOrderID)
// is skipped — manual_swap uses a multi-order queue where multiple non-terminal
// orders are allowed simultaneously. The changeover check still applies.
func (e *Engine) CanAcceptOrders(nodeID int64) (bool, string) {
	return e.canAcceptOrdersIn(nil, nodeID)
}

// canAcceptOrdersIn is CanAcceptOrders on a door call's guard reads (nil reads
// afresh). The level sweep, which holds the rows, asks canAcceptOrdersWith.
func (e *Engine) canAcceptOrdersIn(g *guardReads, nodeID int64) (bool, string) {
	// The changeover first, regardless of runtime state: the one changeover
	// gate (changeoverHolds) with no claim in hand. It holds the positions the
	// changeover takes part in — an indexed-over one always, a task one unless
	// the changeover changes nothing there — and admits a node that takes no
	// part, e.g. a loader that supplies empties to the line (the Springfield
	// field report). The outer reads (the node, the changeover row) stay
	// FAIL-OPEN: an error there is indistinguishable from "no changeover
	// running", the overwhelmingly common case; the participant lookup inside
	// the gate fails CLOSED.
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
// holds (P5): the node, its runtime row and the claim the sweep resolved, the
// rows canAcceptOrdersIn would read again, in the same order of questions. The
// claim stands in for claimAtNode's: a node a Core loader names is admitted
// before the claim is asked (admitsByNode), and at any other node claimAtNode
// is the stored claim the sweep resolved, by the same precedence
// (store.ActiveStyleFirst). Pinned by TestLevelSweep_WhatTheAsksMint.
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
	// A window/position of a Core-owned loader uses the multi-order queue even
	// without a per-style manual_swap claim (Core-owned loader refactor): mirror
	// the claim-based shortcut in admitsByRuntime so a synth-claim loader node
	// isn't held to the serial single-order constraint.
	if l, lerr := e.loaders().LoaderForNode(domain.NodeID(node.CoreNodeName)); lerr == nil && l != nil {
		return true, "", true
	}
	return false, "", false
}

// admitsByRuntime is the gate's second half, on the runtime row and the node's
// configured claim: the serial order constraint.
func (e *Engine) admitsByRuntime(runtime *processes.RuntimeState, claim *processes.NodeClaim) (bool, string) {
	// manual_swap nodes use a multi-order queue — skip the serial order constraint.
	//
	// SwapMode IS CONFIGURATION, so it is read from the node's configured claim
	// rather than by dereferencing active_claim_id. That pointer is written by
	// eighteen paths and can be stale, dangling, or nil, and none of those states
	// says anything about how this window swaps; a node whose claim row was
	// deleted would silently lose its multi-order queue and start refusing the
	// operator's second tap. claim answers the configuration question:
	// claimAtNode's, from the style the process is running or the node's Core
	// loader (canAcceptOrdersWith says why the sweep's claim is the same).
	if claim.IsLoaderNode() {
		return true, ""
	}

	// orderWorksTheCell, not !IsTerminal: a DEPARTED leg is still a live order
	// but is no longer this cell's business — it is a robot carrying a bin away
	// from a cell whose positions are all filled. See leg_departure.go.
	//
	// The reason strings are unchanged. An operator refused here is being told
	// which slot is holding them, and that has not moved.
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

// (AbortNodeOrders removed 2026-07-28. Its only caller was
// StartProcessChangeover, which used it to cancel every in-flight order on the
// nodes a changeover was about to touch. On a press-index swap those orders are
// frequently carrying the empty carriers the changeover's own index legs must
// pick up, so cancelling them mid-delivery deadlocks the changeover it was
// meant to clear the way for. StartProcessChangeover now refuses and names the
// blocking order instead — see nodesWithOrdersInFlight.)
