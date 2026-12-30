// handler_bin_picked_up.go: the Edge handler for SubjectBinPickedUp, which Core
// sends when a robot has physically lifted a bin (its fleet poller's per-block
// FINISHED, wiring_block_completed.go on Core). After SEND PARTIAL BACK the
// cell keeps cycling and every tick still charges the released bin until the
// robot lifts it; at the pickup the Edge clears ActiveBinID, and later ticks
// are held (produce) or logged as no cart (consume) until the next carrier
// binds. A produce RELEASE cleared it already and kept the cart closed
// (RuntimeState.ClosedBinID), which the lift ends. A tick counted before the
// pickup reaches the Edge is charged to the cart the seat still holds, and its
// draw row names that cart.

package engine

import (
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// HandleBinPickedUp processes a Core BinPickedUp notification. Best-effort:
// failures log and continue rather than rejecting the envelope.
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
// cart's generation (Epoch, which a lift does not change), which
// processes.Leave.PickupEpoch reads, and its
// stamp (PlacedSeq), which ends the stay. Core tells every station
// claiming the seat a cart left: one that does not hold the order does the
// seat's work alone, and with no stamp (an older Core tells the order's station
// alone) nothing, as before. For an order held here the seat's work comes last,
// as it always has: the departure stamp reads the seat (cellPlacementOutstanding).
// PIN: TestBinPickedUp_AClaimantWithoutTheOrderLeavesItsSeatByPlace
func (e *Engine) HandleBinPickedUpMessage(bp protocol.BinPickedUp) {
	orderUUID, location := bp.OrderUUID, bp.Location
	order, err := e.db.GetOrderByUUID(orderUUID)
	if err != nil || order == nil {
		// Not an order of this station's (another station's, a terminal one
		// purged here, or none): the seat's work alone, on a stamped pickup.
		e.logFn("bin_picked_up: order uuid=%s not found", orderUUID)
		if bp.PlacedSeq != 0 {
			e.leaveSeatsAtLift(nil, bp)
		}
		return
	}
	// A lift anywhere is a held placer's wake (G7), before every filter below.
	e.onPickupForIntents(order)
	e.nameLiftedBin(order, bp)

	// The order's own work, which reads the order and the claim. The
	// departure stamp is not seat work: single_robot departs at
	// OutboundStaging and a press's cell pickups can be front or back, so it
	// writes one column on the order row and touches no runtime slot.
	e.stampDepartureIfLeftCell(order, location)
	// And the auto_push unloader's re-pull, for the same reason it sits here: it
	// reads the order and the window's claim and touches no runtime slot.
	e.rePullOnEmptyOutPickup(order, location)
	// And the keep-staged keeper, when the lift was at a kept spot: the refill
	// behind the spare is asked for now, not at the swap's end.
	e.keepSpotOnPickup(location)
	e.followOnOnPickup(order, location)
	// And a changeover evac's drop task, when the evac lifted at its own node.
	e.advanceEvacDropOnPickup(order, location)

	// === The seat's work: the carrier leaves the seat it was lifted from ===
	e.leaveSeatsAtLift(order, bp)
}

// nameLiftedBin writes the bin a move lifted at its source on the move's row,
// when the row names none: a trip Core made says which bin it carries only at
// its delivery, and until then a tile takes it for the next bin's trip too
// (domain Loader.TripOwed). A move that names its bin costs no statement here.
// PIN: TestTile_TheLastBinsTripIsNotTheNextOnes
func (e *Engine) nameLiftedBin(order *domain.Order, bp protocol.BinPickedUp) {
	if order.OrderType != protocol.OrderTypeMove || order.BinID != nil || bp.BinID == 0 || !pickupLocationIs(bp.Location, order.SourceNode) {
		return
	}
	if err := e.db.UpdateOrderBinID(order.ID, &bp.BinID); err != nil {
		e.logFn("bin_picked_up: order=%s — bin %d not written on it: %v", order.UUID, bp.BinID, err)
	}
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
// every seat at the place of the lift that holds it, found by place and
// carrier whichever order lifted it (order nil: not held here), and the lift's
// stamp is told to every seat at the place, in one transaction under countMu
// (inWord). A seat holding another carrier keeps it (a supply leg's pickup at
// the supermarket). Each seat is read under the lock (liftAt); the flush ships
// the pile levels before the transaction begins, as the accumulator's lock
// ranks below it.
// Cost: one read for the seats holding the carrier, a runtime read per seat,
// the flush, then one transaction: the leaves or closed ends and the stamp.
// PIN: TestBinPickedUp_LeavesTheSeatWhereTheCarrierWasLifted, TestRegression_ASwapsStopAtTheBackPositionLeavesItEmpty, TestRegression_TwoRobotSupplyLegSupermarketPickupDoesNotFreezeCache
// PIN: TestToldStamp_APickupAndARetireOfAnotherCartMoveIt, TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing
func (e *Engine) leaveSeatsAtLift(order *domain.Order, bp protocol.BinPickedUp) {
	if e.deltaSink() == nil {
		// Nothing wired to flush or leave through (test contexts).
		return
	}
	place := strings.TrimSpace(bp.Location)
	if place == "" {
		e.logFn("bin_picked_up: order=%s bin=%d — empty Location from Core; no seat left (fails closed: "+
			"Springfield-class regression path)", bp.OrderUUID, bp.BinID)
		return
	}
	seats, err := e.db.ProcessNodesHoldingBin(bp.BinID)
	if err != nil {
		e.logFn("bin_picked_up: order=%s — seats holding bin %d unreadable, none left: %v", bp.OrderUUID, bp.BinID, err)
		seats = nil
	}
	var at []*processes.Node
	for i := range seats {
		if pickupLocationIs(bp.Location, seats[i].CoreNodeName) {
			at = append(at, &seats[i])
		}
	}
	if len(at) == 0 && bp.PlacedSeq <= 0 {
		return
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	lifts := make([]seatLift, 0, len(at))
	for _, node := range at {
		rt, err := e.db.GetProcessNodeRuntime(node.ID)
		if err != nil {
			continue
		}
		lift := e.liftAt(node, rt, bp)
		if lift.open {
			if err := e.deltaSink().OnBinPickedUp(&node.ID); err != nil {
				e.logFn("bin_picked_up: flush failed: %v", err)
			}
		}
		lifts = append(lifts, lift)
	}
	err = e.inWord(stationlog.WordPickup, func() error {
		for i := range lifts {
			if err := e.leaveSeatAtLift(&lifts[i], bp); err != nil {
				return err
			}
		}
		e.tellSeats(place, bp.PlacedSeq, stationlog.WordPickup, bp.BinID)
		return nil
	})
	if err != nil {
		e.logFn("bin_picked_up: bin %d leaving %s: %v", bp.BinID, place, err)
		return
	}
	for _, lift := range lifts {
		switch {
		case !lift.left:
		case order == nil:
			e.logFn("bin_picked_up: bin %d left %s — flushed and cleared (order=%s, not held here)",
				bp.BinID, lift.node.CoreNodeName, bp.OrderUUID)
		default:
			e.logFn("bin_picked_up: bin %d left %s — flushed and cleared (order=%s status=%s)",
				bp.BinID, lift.node.CoreNodeName, order.UUID, order.Status)
		}
	}
}

// seatLift is one seat's part of a pickup, as liftAt read it under the lock:
// the seat, its runtime row, whether it holds the lifted cart closed or open,
// and whether the leave landed (leaveSeatAtLift).
type seatLift struct {
	node   *processes.Node
	rt     *processes.RuntimeState
	closed bool
	open   bool
	left   bool
}

// liftAt reads what the lift does at one seat, under countMu before the
// pickup's flush: a seat holding the cart closed ends it; one holding it open
// lets it go. A seat that let the carrier go since (a changeover abort nils the
// active-order ref before its pickup lands) does nothing.
func (e *Engine) liftAt(node *processes.Node, rt *processes.RuntimeState, bp protocol.BinPickedUp) seatLift {
	lift := seatLift{node: node, rt: rt, closed: holdsClosed(rt, bp.BinID)}
	if lift.closed || rt == nil || rt.ActiveBinID == nil || *rt.ActiveBinID != bp.BinID {
		return lift
	}
	lift.open = true
	return lift
}

// leaveSeatAtLift is one seat's write in the pickup's transaction, gated on
// bin identity: a seat holding the cart closed ends that (closedCartLeft); one
// holding it open lets it go (leaveSeat), remembering the cart at the
// generation the pickup names (bp.Epoch), unless the seat was bound at a newer
// placement stamp than the lift's (bp.PlacedSeq: the cart landed again; 0, an
// older Core's, leaves by the cart alone). ActiveOrderID stays: the cell-busy
// pointer, freed at terminal or departure (orderWorksTheCell). Caller holds
// countMu, in the pickup's word.
// PIN: TestRegression_AbortedEvacPickupClearsActiveBinByIdentity, TestBinPickedUp_ALatePickupDoesNotClearAReturnedCart
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
func (e *Engine) leaveSeatAtLift(lift *seatLift, bp protocol.BinPickedUp) error {
	node := lift.node
	if lift.closed {
		e.closedCartLeft(node.ID, node.CoreNodeName, "pickup's end of a closed cart", stationlog.WordPickup, lift.rt, bp.BinID, bp.PlacedSeq)
		return nil
	}
	if !lift.open {
		return nil
	}
	left, err := e.leaveSeat(node.ID, node.CoreNodeName, "pickup's leave", processes.Leave{
		BinID: &bp.BinID, EndedSeq: bp.PlacedSeq, PickupEpoch: bp.Epoch, By: stationlog.WordPickup})
	lift.left = left
	return err
}
