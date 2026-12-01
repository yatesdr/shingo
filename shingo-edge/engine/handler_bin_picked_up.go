// handler_bin_picked_up.go: the Edge handler for SubjectBinPickedUp, which Core
// sends when a robot has physically lifted a bin (its fleet poller's per-block
// FINISHED, wiring_block_completed.go on Core). SEND PARTIAL BACK is the flow
// it exists for: after RELEASE PARTIAL the cell keeps cycling and every tick
// still charges the released bin (runtime.ActiveBinID points at it) until the
// robot lifts it; at the pickup the Edge flushes the bin's deltas, then clears
// ActiveBinID, and later ticks hold until the next carrier binds. An Edge crash
// in the pickup window can charge a tick or two to a bin already gone; no
// reconciler heals it, and Core records any delta it then refuses on its ledger.

package engine

import (
	"log"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// HandleBinPickedUp processes a Core BinPickedUp notification. Best-effort:
// failures log and continue rather than rejecting the envelope, and
// attribution that goes wrong shows at Core as refused-delta ledger rows.
//
// location is the Core node name where the pickup occurred (BinPickedUp.Location
// on the wire envelope). It decides which seat the carrier left: the seat at
// that place that holds the lifted carrier (leaveSeatsAtLift), whichever
// order lifted it. A supply leg's pickup at a remote source (the supermarket)
// names a place and a carrier no seat of ours holds, so it leaves nothing.
func (e *Engine) HandleBinPickedUp(orderUUID string, binID int64, location string) {
	e.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: orderUUID, BinID: binID, Location: location})
}

// HandleBinPickedUpMessage is HandleBinPickedUp with the whole message: the
// lift's generation (Epoch) and time (PickedUpAt) that the late-lift rule
// (takeTicksAfterLift) and the departed carrier's generation
// (carrierLeftAtPickup) read. A message without an Epoch (from a Core that
// predates it) takes nothing out after the lift.
func (e *Engine) HandleBinPickedUpMessage(bp protocol.BinPickedUp) {
	orderUUID, location := bp.OrderUUID, bp.Location
	order, err := e.db.GetOrderByUUID(orderUUID)
	if err != nil || order == nil {
		// Unknown order — Edge may have GC'd a terminal order, or the
		// envelope is for a different station. Log and move on.
		e.logFn("bin_picked_up: order uuid=%s not found", orderUUID)
		return
	}
	// A lift anywhere is a held placer's wake (G7), before every filter below.
	e.onPickupForIntents(order)

	// The order's own work, which reads the order and the claim. The
	// departure stamp is not seat work: single_robot departs at
	// OutboundStaging and a press's cell pickups can be front or back, so it
	// writes one column on the order row and touches no runtime slot.
	e.stampDepartureIfLeftCell(order, location)
	// And the auto_push unloader's re-pull, for the same reason it sits here: it
	// reads the order and the window's claim and touches no runtime slot.
	e.rePullOnEmptyOutPickup(order, location)
	// And the keep-staged keeper, when the lift was at the line's spot: the
	// refill behind the spare is ordered now, not at the swap's end.
	e.keepSpotOnPickup(order, location)
	e.followOnOnPickup(order, location)
	// And a changeover evac's drop task, when the evac lifted at its own node.
	e.advanceEvacDropOnPickup(order, location)

	// === The seat's work: the carrier leaves the seat it was lifted from ===
	e.leaveSeatsAtLift(order, bp)
}

// pickupLocationIs reports whether a pickup's location names the node
// coreNodeName; an empty location names nothing (the gate fails closed). Core's
// location is the fleet's un-normalized string and CoreNodeName is trimmed on
// write, so both are trimmed (the location's trim is the one that matters), and
// neither is case-folded: a case mismatch is a real configuration error, loud
// on purpose. Any other transform on either side can turn this match into
// "never", silently.
// PIN: TestRegression_BinPickedUpWhitespaceLocationMatches, TestRegression_BinPickedUpEmptyLocationFailsClosed
func pickupLocationIs(location, coreNodeName string) bool {
	here := strings.TrimSpace(location)
	return here != "" && here == strings.TrimSpace(coreNodeName)
}

// advanceEvacDropOnPickup advances a changeover evac's drop task to line_cleared
// (terminal for a drop) when the evac lifts its carrier at its own node: a drop
// with the evacuate marker waits for the line to be physically clear, and the
// pickup is that moment, so the cutover guard and the rollups unblock now, not
// at the order's completion. A non-evac drop was stamped terminal at plan time,
// so this is a no-op for it. Keyed on the order: the task is this evac's.
func (e *Engine) advanceEvacDropOnPickup(order *domain.Order, location string) {
	if order.ProcessNodeID == nil {
		return
	}
	task, err := e.db.GetChangeoverNodeTaskByEvacOrderID(order.ID)
	if err != nil || task == nil || task.Situation != "drop" ||
		domain.IsNodeTaskStateTerminal(task.State, task.Situation) {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil || node == nil {
		e.logFn("bin_picked_up: order=%s — couldn't resolve process node id=%v (err=%v); drop task %d not advanced",
			order.UUID, *order.ProcessNodeID, err, task.ID)
		return
	}
	if !pickupLocationIs(location, node.CoreNodeName) {
		return
	}
	if err := e.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskLineCleared); err != nil {
		e.logFn("bin_picked_up: advance drop task %d to line_cleared: %v", task.ID, err)
	}
	e.pokeCutover(node.ProcessID)
}

// leaveSeatsAtLift is the pickup's seat work: the carrier Core lifted leaves
// every seat at the place of the lift that holds it (leaveSeatAtLift). The seat
// is found by place and carrier, as the landing binds one, whichever order
// lifted it, so a carrier set down at a stop on its way is let go at the stop.
// A seat holding another carrier is never written, so a supply leg's pickup at
// the supermarket leaves the line's seat alone; the same carrier recorded
// elsewhere is ended by the lift at that place (Core's BinService.Lift). Cost:
// one read for the seats holding the carrier, then per seat the runtime read,
// flush and leave.
// PIN: TestBinPickedUp_LeavesTheSeatWhereTheCarrierWasLifted, TestRegression_ASwapsStopAtTheBackPositionLeavesItEmpty, TestRegression_TwoRobotSupplyLegSupermarketPickupDoesNotFreezeCache
func (e *Engine) leaveSeatsAtLift(order *domain.Order, bp protocol.BinPickedUp) {
	if e.deltaSink() == nil {
		// Nothing wired to flush or leave through (test contexts).
		return
	}
	if strings.TrimSpace(bp.Location) == "" {
		e.logFn("bin_picked_up: order=%s bin=%d — empty Location from Core; no seat left (fails closed: "+
			"Springfield-class regression path)", order.UUID, bp.BinID)
		return
	}
	seats, err := e.db.ProcessNodesHoldingBin(bp.BinID)
	if err != nil {
		e.logFn("bin_picked_up: order=%s — seats holding bin %d unreadable, none left: %v", order.UUID, bp.BinID, err)
		return
	}
	for i := range seats {
		if pickupLocationIs(bp.Location, seats[i].CoreNodeName) {
			e.leaveSeatAtLift(&seats[i], order, bp)
		}
	}
}

// leaveSeatAtLift lets one seat's carrier go at the lift, gated on bin identity
// under countMu: the seat is re-read under the lock, and one that let the
// carrier go since is left alone (an evac is usually the staged order, and a
// changeover abort nils the active-order ref before its pickup lands). Under
// countMu from the read to the leave (then the flush lock): takeTicksAfterLift
// takes out the windows counted after the lift, the flush ships what the
// carrier was charged, and carrierLeftAtPickup moves pointer, count and
// identity together in one statement. ActiveOrderID is left alone: it is the
// cell-busy pointer, freed at terminal or departure (orderWorksTheCell).
// PIN: TestRegression_AbortedEvacPickupClearsActiveBinByIdentity
func (e *Engine) leaveSeatAtLift(node *processes.Node, order *domain.Order, bp protocol.BinPickedUp) {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil || rt.ActiveBinID == nil || *rt.ActiveBinID != bp.BinID {
		return
	}
	hold, holdPart := e.takeTicksAfterLift(node, rt, bp)
	if err := e.deltaSink().OnBinPickedUp(&node.ID); err != nil {
		e.logFn("bin_picked_up: flush failed: %v", err)
	}
	if err := e.carrierLeftAtPickup(node.ID, node.CoreNodeName, bp.Epoch, hold, holdPart); err != nil {
		e.logFn("bin_picked_up: bin %d leaving %s: %v", bp.BinID, node.CoreNodeName, err)
		return
	}
	e.logFn("bin_picked_up: bin %d left %s — flushed and cleared (order=%s status=%s)",
		bp.BinID, node.CoreNodeName, order.UUID, order.Status)
}

// takeTicksAfterLift is the Edge half of the late-lift rule. Core ended the
// carrier's generation at the lift (T = bp.PickedUpAt) and refuses every window
// of it that started at or after T as after_lift; the same windows come out of
// the Edge's books here, before the pickup's flush (uop.Mutator.TakeAfterLift),
// summing m, in the carrier's own unit (pieces on a consume seat). They go back
// as a tick with no carrier goes: on a consume seat to the pile, then the
// ledger (logNoCart); on a produce seat to the hold, which rides the leave's
// statement. Only for a lift Core bumped (bp.Epoch above the seat's
// generation). Caller holds countMu. It returns the hold to add and its part.
// PIN: TestScenario_H_R4_ALateLiftsTicksAreLoggedTheNextBinLandsFresh, TestTakeTicksAfterLift_AProduceHoldCarriesTheClaimsPart
func (e *Engine) takeTicksAfterLift(node *processes.Node, rt *processes.RuntimeState, bp protocol.BinPickedUp) (int, string) {
	if bp.Epoch <= rt.ActiveBinEpoch || bp.PickedUpAt.IsZero() {
		return 0, ""
	}
	sum, err := e.deltaSink().TakeAfterLift(bp.BinID, rt.ActiveBinEpoch, bp.PickedUpAt)
	if err != nil {
		log.Printf("bin_picked_up: windows after the lift of bin %d: %v", bp.BinID, err)
	}
	if sum == 0 {
		return 0, ""
	}
	var claim *processes.NodeClaim
	if rt.ActiveClaimID != nil {
		claim, _ = e.db.GetStyleNodeClaim(*rt.ActiveClaimID)
	}
	part := string(rt.LinesidePayloadCode)
	if !rt.PartRecorded() && claim != nil {
		part = claim.PayloadCode
	}
	held := -sum // a draw: the ticks consumed after the lift
	if claim != nil && claim.Role == protocol.ClaimRoleProduce {
		// A fill: the parts made after the lift, of the part the press makes
		// (producedPayload). The carrier's resident payload is "" for the
		// whole fill, and a "" hold replays onto any part.
		held, part = sum, producedPayload(claim)
	} else if held > 0 {
		drains, rest := e.drainLinesideFirst(node.ID, claim, held)
		if len(drains) > 0 {
			_ = e.deltaSink().Consumed(uop.TickEvent{NodeID: node.ID, CoreNodeName: node.CoreNodeName, Drains: drains})
		}
		if rest > 0 && claim != nil {
			catid := e.confirmedCATID(node.ProcessID)
			if _, err := e.logNoCart(node.ProcessID, catid, node, claim.PayloadCode, rest, processes.SeatAsReadOf(rt), "after the lift"); err != nil {
				log.Printf("bin_picked_up: %d counted after the lift of bin %d not logged: %v", rest, bp.BinID, err)
			}
		} else if rest > 0 {
			log.Printf("bin_picked_up: %d counted after the lift of bin %d not logged: the seat names no claim", rest, bp.BinID)
		}
		return 0, ""
	}
	if held <= 0 {
		return 0, ""
	}
	if rt.PendingUOPDelta != 0 && !holdIsOf(rt.PendingUOPPayload, part) {
		// D12: the seat holds another part's ticks, which keep their hold.
		log.Printf("bin_picked_up: %d of part %s counted after the lift of bin %d not held -- the seat holds %d of part %s (D12)",
			held, part, bp.BinID, rt.PendingUOPDelta, rt.PendingUOPPayload)
		return 0, ""
	}
	if rt.HoldStopped {
		// D3: a stopped seat sets nothing aside; they join the no-cart stretch.
		e.noteNoBinStroke(node.ID, part, held)
		return 0, ""
	}
	if capN := holdCap(claim); capN > 0 && int(rt.PendingUOPDelta)+held > capN {
		// D2: past one pack, the pile is thrown away whole and the seat stops,
		// in the throw-away's own transaction before the leave; the ticks join
		// the no-cart stretch.
		seat := processes.SeatAsReadOf(rt)
		if committed, _ := e.throwAwayPile(node, int(rt.PendingUOPDelta), rt.PendingUOPPayload, part, held, nil, func(ex processes.DBTX) (bool, error) {
			return processes.SetSeatHold(ex, node.ID, 0, "", seat)
		}); !committed {
			log.Printf("bin_picked_up: %d of part %s counted after the lift of bin %d not held -- the throw-away "+
				"past one pack did not land", held, part, bp.BinID)
		}
		return 0, ""
	}
	log.Printf("bin_picked_up: bin %d lifted at %s (generation %d -> %d): %d counted after the lift held for the next carrier of %s",
		bp.BinID, bp.PickedUpAt.Format("15:04:05.000"), rt.ActiveBinEpoch, bp.Epoch, held, part)
	return held, part
}
