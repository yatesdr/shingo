// wiring_completion.go — Order delivery and completion handling.
//
// handleOrderDelivered runs when fleet reports FINISHED. It sends the
// delivered notification and moves the order's carts to their drops
// immediately so telemetry is accurate; a cart its dropoff block recorded is
// there already (handleStoreBlockCompleted). handleOrderCompleted runs when
// Edge confirms receipt and advances compound orders. Both settle the
// order's carts, read with the order (settleCarts / completionNet): one
// arrival for one cart or several; the completion path is idempotent
// (skips carts already at their drops).

package engine

import (
	"fmt"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/service"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// codeCargoLedgerMismatch is the failure of a delivery whose cargo the ledger
// refuses: Core cannot tell what the robot holds, so its bins get no recovery
// (recoveryRefused) and are left for a person.
const codeCargoLedgerMismatch = "cargo_ledger_mismatch"

// handleOrderDelivered runs on fleet-reported FINISHED. Notifies Edge
// and moves the bin to its destination immediately so subsequent orders
// see accurate occupancy.
func (e *Engine) handleOrderDelivered(order *orders.Order) {
	// Apply the arrival first, so telemetry is accurate at once. A refusal
	// means the robot arrived carrying a bin the ledger says is another's: an
	// integrity fault, so the order fails loudly and returns, since the rest of
	// this function tells the Edge it was delivered. failOrderAndEmit runs
	// Lifecycle().Fail: the audit trail, the station's notice, the claims.
	// PIN: TestDeliveredWithForeignCargo_FailsLoud
	if refusal := e.applyBinArrivalForOrder(order); refusal != nil {
		claimant := "nobody"
		if refusal.ClaimedBy != nil {
			claimant = fmt.Sprintf("order %d", *refusal.ClaimedBy)
		}
		detail := fmt.Sprintf("cargo does not match the ledger: bin %d is claimed by %s, not by this "+
			"order (%s). Core cannot identify what the robot is carrying, so the delivery is not "+
			"recorded and the order is failed rather than reported delivered.",
			refusal.BinID, claimant, refusal.Context())
		e.logFn("FAIL: order=%d refused at %s — %s", order.ID, refusal.Site, detail)
		e.failOrderAndEmit(order.ID, codeCargoLedgerMismatch, detail)
		return
	}

	// Ship the cart so Edge can attribute PLC tick deltas to the right one: the
	// order's one cart, or, for an order that carries several, the cart its plan
	// leaves at the consuming (process) node (F1b, selectConsumingCart). Edge keeps
	// it on the order and checks the seat against it; the landing binds the
	// seat. Read from the carts the order was loaded with: no statement.
	binID, binDestNode, multiBin := deliveredCart(order)
	if binID == nil && multiBin {
		e.logFn("engine: order=%d multi-bin delivered: no cart set down last at process node %q — Edge multi-bin backstop alarm will fire (F1b no-match)",
			order.ID, order.ProcessNode)
	}

	// Diagnostic: an order that carries no cart at delivery ships none, so a
	// future "Edge isn't tracking ticks" investigation can grep for the cause.
	if binID == nil && !multiBin {
		e.logFn("engine: order=%d type=%s shipped order.delivered without bin_id (the order carries no cart at delivery — Edge tick attribution will be silent until next order)",
			order.ID, order.OrderType)
	}

	// A Core-born order that projects to nobody is heard by no station, nor is
	// a dig leg that only moves a blocker; a dig's retrieve leg is heard as the
	// station's order (materialNotice).
	stationID, orderUUID, ok := e.materialNotice(order)
	if !ok {
		return
	}
	// A station-aware order with no requester (no station, no Core actor) is
	// broadcast to every Edge, each checking the node by name (the Edge's
	// orders.HandleDeliveredNotice fallback). No door is known to issue one: a
	// Core page's manual move is station-unaware and returned above, and an
	// aware Core actor's order goes to the actor's name (materialStation).
	if stationID == "" {
		stationID = protocol.StationBroadcast
	}
	// An Edge binds nothing from this message: this Core announces every
	// carrier's drop on transit.bin_landed, in the arrival's transaction
	// (applyArrival above).
	if err := e.sendToEdge(protocol.TypeOrderDelivered, stationID, &protocol.OrderDelivered{
		OrderUUID:    orderUUID,
		DeliveredAt:  clock.Now().UTC(),
		BinID:        binID,
		DeliveryNode: order.DeliveryNode,
		BinDestNode:  binDestNode,
	}); err != nil {
		e.logFn("engine: delivered notification: %v", err)
	}
}

// materialStation is the station an order's material notices (order.delivered,
// bin_picked_up) go to, and false when they go to nobody. A station-known order
// sends to its requester: its own station, or the Core actor that asked (a
// name no Edge listens on, which keeps such an order out of the broadcast). A
// station-unaware one sends to the station it projects to, if any. The order
// is already read, so this adds no statement.
func materialStation(order *orders.Order) (string, bool) {
	if !order.StationUnaware {
		return order.Requester(), true
	}
	return order.ProjectsToStationUID, order.ProjectsToStationUID != ""
}

// materialNotice is where an order's material notices go (materialStation) and
// the order they name (orderTheEdgeHolds). An order names itself, except a
// station-unaware child: a dig's retrieve leg, the leg that brings the
// station's own bin (dispatch legProjects), whose UUID is one Core minted and
// the station has no row for, speaks as the station's order, one read, only
// for that leg. A leg that only moves a blocker projects to nobody and is told
// nobody (false). The landing names the same order in its own read
// (plantclaims.ResolveLandingAddress).
// PIN: TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder
func (e *Engine) materialNotice(order *orders.Order) (station, orderUUID string, ok bool) {
	station, ok = materialStation(order)
	if !ok {
		return "", "", false
	}
	return station, e.orderTheEdgeHolds(order).EdgeUUID, true
}

// deliveredCart is the cart order.delivered ships: the order's one cart, or for
// an order that carries several the one its plan sets down last at the
// consuming (process) node (selectConsumingCart). dest is that cart's drop node,
// shipped for every order: one cart may rest away from the process node (an
// evac's outbound, a redirected order's home), and the notice says where. multi
// reports an order of several carts.
// PIN: TestF1b_OneCartDelivered_SaysWhereItRests
func deliveredCart(order *orders.Order) (bin *int64, dest string, multi bool) {
	finals := order.FinalDrops()
	switch len(finals) {
	case 0:
		return nil, "", false
	case 1:
		b := finals[0].BinID
		return &b, domain.StepNode(order, *finals[0].DropStep), false
	}
	if c := selectConsumingCart(order, finals); c != nil {
		b := c.BinID
		return &b, domain.StepNode(order, *c.DropStep), true
	}
	return nil, "", true
}

// selectConsumingCart returns the cart the order leaves at its consuming
// (process) node — the cart that stays at the line and receives consume ticks.
// For a swap this is the SUPPLY cart set down at the line, NOT the one lifted
// off it. Its drop is the plan's (domain.StepNode), compared as the Edge
// delivery gate compares (dest == CoreNodeName).
//
// Returns nil when processNode is empty or no cart's last drop is there, so the
// caller ships no bin and the Edge's multi-bin backstop alarm fires rather than
// binding a guess.
func selectConsumingCart(order *orders.Order, finals []domain.Cart) *domain.Cart {
	if order.ProcessNode == "" {
		return nil
	}
	for i := range finals {
		if domain.StepNode(order, *finals[i].DropStep) == order.ProcessNode {
			return &finals[i]
		}
	}
	return nil
}

// applyBinArrivalForOrder moves the order's carts to where its plan sets each
// one down last, from handleOrderDelivered on fleet FINISHED, so telemetry is
// accurate at once; handleOrderCompleted's net later skips a cart already at
// its drop. It returns the first refusal when the claim guard declines a
// placement (arrival_guard.go). The carts are the order's rows, read with the
// order (orders.SelectCols): a single-cart order is the one-row case of the
// same settle. An order whose carts could not be read never got here: its
// read failed, and the settle fails closed with it.
func (e *Engine) applyBinArrivalForOrder(order *orders.Order) *ArrivalRefusal {
	if order.SourceNode == "" || order.DeliveryNode == "" {
		// Logged, not skipped silently: a "delivered but bin still at source"
		// order otherwise leaves no trace.
		e.logFn("delivery: order=%d type=%s carts=%d skipped arrival: missing source/delivery (source=%q delivery=%q)",
			order.ID, order.OrderType, len(order.Carts), order.SourceNode, order.DeliveryNode)
		return nil
	}

	// Release the order's destination-slot claims now that its bins have
	// arrived — the dispatch-time ClaimSlot has served its purpose. Without this
	// the happy path leaked slot claims until the terminal transition (the
	// TerminalizeOrder backstop at 'confirmed'), so a slot could stay
	// un-reclaimable in the Delivered→Confirmed window after its bin moved on.
	if err := e.db.UnclaimOrderSlots(order.ID); err != nil {
		e.logFn("engine: release slot claims for order %d on arrival: %v", order.ID, err)
	}

	finals := order.FinalDrops()
	if len(finals) == 0 {
		// SHADOWED: an order with no carts is a coordinator (it owns legs, and
		// carries nothing) or a defect (a door that held a cart wrote no row).
		// See service.NoteFolderShadow.
		owns, oerr := e.db.OrderOwnsNoCargo(order.ID)
		service.NoteFolderShadow(service.FolderSiteDeliverySettle, order.ID, owns, oerr)
		e.logFn("delivery: order=%d type=%s skipped arrival: the order carries no cart (source=%s delivery=%s)",
			order.ID, order.OrderType, order.SourceNode, order.DeliveryNode)
		return nil
	}
	if rs := e.settleCarts(order, finals); len(rs) > 0 {
		return rs[0]
	}
	e.releaseSettledLanes(order.ID)
	return nil
}

// releaseSettledLanes gives back a lane whose cart its dropoff block could not
// record (handleStoreBlockCompleted), once a settle has. A cart the settle could
// not place either keeps it until the completion net places it or the order
// ends. The order's delivered event, which follows, re-asks the lane.
// PIN: TestStoreBlock_ACartItCouldNotRecordKeepsTheLaneUntilTheSettle
func (e *Engine) releaseSettledLanes(orderID int64) {
	if e.dispatcher != nil {
		e.dispatcher.ReleaseLaneOccupancy(orderID)
	}
}

// noteEvictedGhosts announces the bins a placement displaced, in the journal
// and in each displaced bin's own history: helpers.EvictStaleGhostBinsTx moves
// the rows to _TRANSIT with a raw UPDATE and emits nothing, so without this the
// audit subscriber (wiring.go) writes no row for the bin an operator goes
// looking at. The action is "evicted", not "moved", so a reader can tell a
// displacement from a delivery and CMS books no transfer row for it.
// Scar: engine-eviction-audits-the-victim
func (e *Engine) noteEvictedGhosts(evicted []int64, what string, byBinID int64, atNode string) {
	if len(evicted) == 0 {
		return
	}
	e.logFn("WARN: %s of bin %d to %s evicted %d stale bin record(s) there — a delivery cannot "+
		"physically complete onto an occupied slot, so the completed delivery proves the slot was "+
		"empty; the stale bin is at _TRANSIT, recover via the anomalies page",
		what, byBinID, atNode, len(evicted))

	transit, err := e.db.GetNodeByDotName(domain.TransitNodeName)
	if err != nil || transit == nil {
		e.logFn("engine: resolve %s for eviction audit: %v", domain.TransitNodeName, err)
		return
	}
	for _, id := range evicted {
		ghost, gerr := e.db.GetBin(id)
		if gerr != nil || ghost == nil {
			e.logFn("engine: get evicted bin %d for its own audit row: %v", id, gerr)
			continue
		}
		e.Events.Emit(Event{Type: EventBinUpdated, Payload: BinUpdatedEvent{
			Action:      BinActionEvicted,
			BinID:       ghost.ID,
			PayloadCode: ghost.PayloadCode,
			ToNodeID:    transit.ID,
			NodeID:      transit.ID,
		}})
	}
}

// settleCarts places each of the order's carts at its last drop (finals,
// domain.Order.FinalDrops), all or nothing: every cart at delivery time, and one
// set down in a lane at its dropoff block (landFinalInLane).
//
// It returns one refusal per cart the claim guard declined (arrival_guard.go).
// A two-cart order can be refused for SOME of its carts, which is why this is a
// slice; and a refusal writes nothing at all (below).
func (e *Engine) settleCarts(order *orders.Order, finals []domain.Cart) []*ArrivalRefusal {
	var refusals []*ArrivalRefusal
	var instructions []orders.BinArrivalInstruction
	// fromNodeIDs[i] and dests[i] belong to instructions[i]: the From side is the
	// cart's own last lift (the CMS ledger books it, and the lane gate evaluates
	// the lane it left), the destination is where its plan sets it down last.
	var fromNodeIDs []int64
	var dests []*nodes.Node

	for _, c := range finals {
		destName := domain.StepNode(order, *c.DropStep)
		// Claim-based teleport guard: a late FINISHED on a stale order, or a cart
		// reclaimed between FINISHED and Core processing it, is not moved to its
		// drop. A compound child is exempt (refuseArrival): a reshuffle's legs
		// overlap claims by design, each claimed at its handover
		// (store.ClaimCompoundLegBinTx).
		guardBin, err := e.db.GetBin(c.BinID)
		if err != nil {
			e.logFn("engine: order %d bin %d get for delivery guard: %v", order.ID, c.BinID, err)
			continue
		}
		// Destination resolved BEFORE the guard so a refusal can say where the
		// cart was owed, not just who owns it — the diagnosable half.
		destNode, err := e.db.GetNodeByDotName(destName)
		if err != nil {
			e.logFn("engine: order %d bin %d dest node %q not found on delivery: %v", order.ID, c.BinID, destName, err)
			continue
		}
		// Already there is not a placement. Asked before ownership: a cart at its
		// drop is a finished delivery whoever holds the claim (a set-down recorded
		// at its block, or a repeated `delivered`), and so is one another order
		// has taken since (takenSinceItsLanding). Skipping strands no claim:
		// TerminalizeOrderWithReason releases them all.
		// PIN: TestMultiBinSettle_LandedBinGetsNoInstruction
		// Nor is a cart a person's set-down left lost: its robot came here without
		// it, and what stands here is another. PIN: TestHandMove_AFullSpotIsLostWithTheNote
		if guardBin.LostByHand || binAlreadyAt(guardBin, destNode.ID) || e.takenSinceItsLanding(order, guardBin, destNode) {
			continue
		}
		if r := e.recordArrivalRefusal(refuseArrival(order, guardBin, destNode.ID, arrivalSiteDelivery)); r != nil {
			refusals = append(refusals, r)
			continue
		}
		instructions = append(instructions, orders.BinArrivalInstruction{
			BinID:    c.BinID,
			ToNodeID: destNode.ID,
			Staged:   e.resolveNodeStaging(destNode),
		})
		fromNodeIDs = append(fromNodeIDs, e.stepNodeID(order, c.PickStep))
		dests = append(dests, destNode)
	}

	// A partial settlement is corruption, so nothing commits: a dig works lanes
	// and never reclaims a leg of another process's in-flight order, so one
	// refused cart is an integrity failure, and the order stops loudly with
	// nothing written (an assert before the commit, not a compensation after).
	// PIN: TestMultiBinSettle_RefusalWritesNothing
	if len(refusals) > 0 {
		for _, r := range refusals {
			e.logFn("ASSERT: order %d settlement refused for bin %d (%s; %s) — NOTHING IS WRITTEN. "+
				"%d of this order's %d carts were about to be placed and are not: a settlement that "+
				"finds one cart no longer belonging to this order is an integrity failure, and "+
				"digs work lanes rather than another process's in-flight legs, so this is not a race "+
				"the design permits (PLAN §R.26).",
				order.ID, r.BinID, r.Reason(), r.Context(), len(instructions), len(finals))
		}
		return refusals
	}
	if len(instructions) == 0 {
		return nil
	}

	// Through BinService, so each cart set down at a seat is announced in the
	// settle's transaction.
	evictedGhosts, err := e.binService.ApplyMultiBinArrival(order.ID, instructions)
	if err != nil {
		e.logFn("engine: delivery arrival for order %d: %v", order.ID, err)
		return nil
	}
	e.settled(order, instructions, fromNodeIDs, dests, evictedGhosts, "delivery")
	return nil
}

// stepNodeID is the node id of plan step i of the order, 0 when the step names
// no node that resolves (the CMS ledger books no From side and the lane gate
// skips it, which is the right degradation).
func (e *Engine) stepNodeID(order *orders.Order, i *int) int64 {
	if i == nil {
		return 0
	}
	name := domain.StepNode(order, *i)
	if name == "" {
		return 0
	}
	if n, err := e.db.GetNodeByDotName(name); err == nil && n != nil {
		return n.ID
	}
	return 0
}

// settled is what follows a settle's commit, at delivery or at the completion
// net: the evictions it caused, the burial shadow, a containment arrival, and
// one moved event per cart, from the cart's own last lift.
func (e *Engine) settled(order *orders.Order, instructions []orders.BinArrivalInstruction, fromNodeIDs []int64,
	dests []*nodes.Node, evictedGhosts []int64, what string) {
	if len(evictedGhosts) > 0 {
		by, at := int64(0), ""
		for i, inst := range instructions {
			if i > 0 {
				at += ", "
			}
			at += dests[i].Name
			by = inst.BinID
		}
		e.noteEvictedGhosts(evictedGhosts, fmt.Sprintf("%s of order %d", what, order.ID), by, at)
	}
	for i, inst := range instructions {
		// The burial shadow instrument: explicit, because the settle goes through
		// the store aggregate rather than BinService.ApplyArrival, which calls it
		// for itself. Post-commit and result-free.
		e.binService.NoteBurialShadow(inst.BinID, inst.ToNodeID, order.ID)
		e.stampContainmentArrival(inst.BinID, dests[i], order.PayloadCode, what)
		bin, err := e.db.GetBin(inst.BinID)
		if err != nil {
			e.logFn("engine: get bin %d for its %s event: %v", inst.BinID, what, err)
			continue
		}
		e.Events.Emit(Event{Type: EventBinUpdated, Payload: BinUpdatedEvent{
			Action:      BinActionMoved,
			BinID:       bin.ID,
			PayloadCode: bin.PayloadCode,
			FromNodeID:  fromNodeIDs[i],
			ToNodeID:    inst.ToNodeID,
			NodeID:      inst.ToNodeID,
			// Captured from the order, which is still in hand — the settle has
			// already released the cart's claim.
			RobotID: order.RobotID,
			OrderID: order.ID,
		}})
	}
}

// handleOrderCompleted runs when Edge confirms receipt. Cart movement already
// happened in handleOrderDelivered, so this is mostly paperwork (compound
// order advancement). The arrival is re-applied as an idempotent safety net —
// a cart already at its drop is skipped.
func (e *Engine) handleOrderCompleted(ev OrderCompletedEvent) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		e.logFn("engine: get order %d for completion: %v", ev.OrderID, err)
		return
	}
	e.handleOrderCompletedFor(ev, order)
}

// handleOrderCompletedFor is handleOrderCompleted with the order already read,
// which is how the completion event's handler calls it (one read for its
// notice gate and for this).
func (e *Engine) handleOrderCompletedFor(ev OrderCompletedEvent, order *orders.Order) {

	// If this is a child of a compound order, advance the parent
	if order.ParentOrderID != nil && e.dispatcher != nil {
		e.dispatcher.HandleChildOrderComplete(order)
	}

	if order.SourceNode == "" || order.DeliveryNode == "" {
		return
	}

	finals := order.FinalDrops()
	if len(finals) == 0 {
		// SHADOWED (silent skip): a coordinator relies on this returning, and so
		// does a defective order — the same branch for opposite reasons.
		owns, oerr := e.db.OrderOwnsNoCargo(order.ID)
		service.NoteFolderShadow(service.FolderSiteCompletionNet, order.ID, owns, oerr)
		return
	}
	e.completionNet(order, finals)
}

// completionNet re-applies the arrival of any cart still owed one, in one
// transaction. The completion events fire on (X → delivered) and again on
// (delivered → confirmed), so this runs twice per order; it is idempotent —
// the ordinary case is every cart already at its drop, and the second firing
// finds the order ended (reapplyRefused, for a compound child too). The rows
// are never deleted here: an order's carts are kept after it ends.
func (e *Engine) completionNet(order *orders.Order, finals []domain.Cart) {
	var instructions []orders.BinArrivalInstruction
	var fromNodeIDs []int64
	var dests []*nodes.Node

	for _, c := range finals {
		destName := domain.StepNode(order, *c.DropStep)
		destNode, err := e.db.GetNodeByDotName(destName)
		if err != nil {
			e.logFn("engine: order %d bin %d dest node %q not found for completion: %v", order.ID, c.BinID, destName, err)
			continue
		}
		bin, err := e.db.GetBin(c.BinID)
		if err != nil {
			e.logFn("engine: order %d bin %d get for the completion net: %v", order.ID, c.BinID, err)
			continue
		}
		if bin.LostByHand || e.takenSinceItsLanding(order, bin, destNode) {
			continue
		}
		// The net's question — is there anything left to re-apply? — is answered
		// by reapplyRefused, which documents itself (the terminal cut, the arrived
		// check, then the claim guard).
		if skip, r := reapplyRefused(order, bin, destNode.ID, arrivalSiteCompletionNet); skip {
			e.recordArrivalRefusal(r) // nil for the ordinary already-landed case
			continue
		}
		instructions = append(instructions, orders.BinArrivalInstruction{
			BinID:    c.BinID,
			ToNodeID: destNode.ID,
			Staged:   e.resolveNodeStaging(destNode),
		})
		fromNodeIDs = append(fromNodeIDs, e.stepNodeID(order, c.PickStep))
		dests = append(dests, destNode)
	}

	if len(instructions) == 0 {
		e.dbg("completion: order %d — every cart already at its drop, nothing to re-apply", order.ID)
		return
	}
	evictedGhosts, err := e.binService.ApplyMultiBinArrival(order.ID, instructions)
	if err != nil {
		e.logFn("engine: completion arrival for order %d: %v", order.ID, err)
		return
	}
	e.settled(order, instructions, fromNodeIDs, dests, evictedGhosts, "completion")
	e.releaseSettledLanes(order.ID)
	e.logFn("engine: order %d completion: %d cart(s) moved", order.ID, len(instructions))
}
