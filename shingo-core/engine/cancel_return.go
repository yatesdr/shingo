// cancel_return.go: a bin left riding a robot after its order was cancelled
// or failed goes home (dispatch.Dispatcher.BinHome). Branch B
// (stranded_transit.go) puts the bin on the robot's carrier node and the
// carried-bin watch keeps reading the jack; this is the automatic exit, and
// it is narrow:
//
//   - Only a cancelled or failed order's bin (returnEligible), never a cargo
//     mismatch's, whose robot holds Core knows not what, nor a return's own.
//     A failed order's robot was stopped at the failure; the return waits
//     for it to read idle, as every return does.
//   - Only to the bin's home by the one chooser (dispatch.Dispatcher.BinHome):
//     back where it was set aside from or fetched from, else its own
//     process's places by what it holds, else nowhere: the bin stays on the
//     deck.
//   - Once per episode, (bin, carrier order): a hold is final for it, and the
//     Recover button is the retry.
//   - Through the button's door (orderCarriedBinDown): only the policy and
//     the audit verb differ.
//
// The trigger is the watch (placeCarriedBinIfSettled, on the robot poll and
// the reconciliation loop), not the cancel: a cancel can be emitted under the
// scanner's lock, and the door's onDeckMu ranks outside it (internal/lockorder).
// PIN: TestCancelReturn_ACancelUnderTheScannerLockDoesNotDeadlock

package engine

import (
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/eventbus"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

const (
	// cancelReturnActor is who the audit rows name. NOT service.InferredActor:
	// that one means "Core deduced where the bin is" and the carrier guard
	// trusts it (bin_service.go). A return is Core COMMANDING a move.
	cancelReturnActor = "system:cancel-return"
	// The two recovery_actions verbs. carried_bin_recovery_ordered stays the
	// button's; these say the cancel-return policy chose, or declined.
	actionReturnOrdered = "carried_bin_return_ordered"
	actionReturnHeld    = "carried_bin_return_held"
)

// maybeReturnCarriedBin is the trigger: called from the watch's loaded arm, only
// for a jack that reads certain-and-carrying. Every early return before the
// test-and-set costs nothing to retry.
//
// The guards run cheapest first. Connected, Busy and the robot gate read the
// cache, and every field they read is in the poll's status hash, so a robot
// that is busy or faulted at the cancel is asked again, free, on the status
// change that clears it. The order read comes after them.
func (e *Engine) maybeReturnCarriedBin(bin *bins.Bin, robotID string, robot fleet.RobotStatus, soleOnNode bool) {
	// BUSY STANDS DOWN, and here it is the right test. A terminate that did not
	// take leaves the vendor order running and Busy true (CancelOrder logs a
	// refused vendor cancel and proceeds); a return pinned behind it would be
	// queued on a robot that is still doing the cancelled job.
	if !robot.Connected || robot.Busy {
		return
	}
	if robotCanTakeARecoveryOrder(robotID, robot, true) != nil {
		return
	}
	ords, err := e.db.ListOrdersByBin(bin.ID, 10)
	if err != nil {
		e.dbg("engine: cancel return: bin %d — orders unreadable (%v); asking again next status change", bin.ID, err)
		return
	}
	live, carrier := onDeckSplit(ords)
	if live != nil || carrier == nil {
		return
	}
	if e.returnTried(bin.ID, carrier.ID) {
		return
	}
	var hist *orders.History
	if carrier.Status == protocol.StatusCancelled || carrier.Status == protocol.StatusFailed {
		if hist, err = e.db.LatestOrderHistoryForStatus(carrier.ID, carrier.Status); err != nil {
			e.dbg("engine: cancel return: bin %d — terminal row of order %d unreadable (%v)", bin.ID, carrier.ID, err)
			return
		}
	}
	if ok, why := returnEligible(carrier, hist, e.strandedSweepWindow(), clock.Now().UTC()); !ok {
		first := e.markReturnTried(bin.ID, carrier.ID)
		e.dbg("engine: cancel return: bin %d not returned — %s", bin.ID, why)
		// A failure whose robot read busy until the window ran out is held, not
		// dropped: Core stopped that robot, and the bin is still on its deck.
		if first && carrier.Status == protocol.StatusFailed && recoveryRefused(carrier, hist) == "" {
			e.recordReturnHeld(bin, robotID, carrier, why)
			e.notifyBinReturn(carrier, bin, protocol.BinReturnHeld, "", heldOnDeck(robotID, why))
		}
		return
	}
	// THE RESTART GUARD COUNTS TERMINAL ROWS. The map dies with the process; the
	// order table does not. A return already attempted for this carrier — live,
	// finished, or failed — is the episode's one attempt.
	for _, o := range ords {
		if o.SourceIntent == dispatch.SourceIntentOnDeck && o.RecoversOrderID != nil && *o.RecoversOrderID == carrier.ID {
			e.markReturnTried(bin.ID, carrier.ID)
			return
		}
	}
	if !e.markReturnTried(bin.ID, carrier.ID) {
		return // the other host got here first
	}
	// ONLY THE SOLE BIN ON ITS CARRIER NODE. The watch's decline arms leave a
	// bin on the node after a drop nobody watched, and the robot's next lift
	// shares the node; one loaded deck is not a fact about two bins, and
	// ordering both down is two phantoms. Held, once, with the reason — the
	// person who sorts out which bin is real presses Recover.
	if !soleOnNode {
		reason := "another bin is recorded on " + bin.NodeName + "; one loaded deck says nothing about which of them is on it"
		e.recordReturnHeld(bin, robotID, carrier, reason)
		e.notifyBinReturn(carrier, bin, protocol.BinReturnHeld, "", reason)
		return
	}
	e.tryReturnCarriedBin(bin, robotID, robot, carrier)
}

// returnEligible: is this carrier's bin one the cancel-return policy returns.
// A cancelled or a failed order's bin is (recoveryRefused says which are not).
//
//	person / station terminate     operator_cancelled             → returned
//	fleet stop                     uncoded, "fleet order stopped"  → returned
//	the Edge's idle send-back      abandoned, "abandoned: line idle" → returned
//	reshuffle dissolve             uncoded, "reshuffle dissolved"  → returned
//	reshuffle leg failed           uncoded, "reshuffle dissolved"  → returned
//	swap-peer cascade              peer_terminal                   → returned
//	a failure                      its code                        → returned
//	a delivery the ledger refuses  cargo_ledger_mismatch           → a person's
//	a return that itself ended     (recovers_order_id set)         → a person's
//
// No reason classifier beyond those two: whether a bin left on a deck is safe
// to order down is a question about the robot, which the trigger's physical
// gates answer alike for every producer (a jack certain and loaded, a robot not
// Busy, one the fleet will dispatch). A cargo mismatch says Core cannot tell
// what the robot holds, and a return gets one try. The episode must be fresh:
// its terminal row inside the _TRANSIT sweep's window (terminalWithin).
// PIN: TestReturnEligible_TheProducers
func returnEligible(carrier *orders.Order, hist *orders.History, window time.Duration, now time.Time) (bool, string) {
	if carrier == nil {
		return false, "no order on record carried it"
	}
	if why := recoveryRefused(carrier, hist); why != "" {
		return false, why
	}
	if age := now.Sub(hist.CreatedAt); age > window {
		return false, fmt.Sprintf("order %d ended %s ago, outside the %s window", carrier.ID,
			protocol.FormatDuration(age), protocol.FormatDuration(window))
	}
	return true, ""
}

// recoveryRefused is why an ended order's bins get no recovery, "" when they
// do: the order is cancelled or failed, not by a cargo mismatch, and is no
// recovery itself. hist is its terminal row. The carried bin's return
// (returnEligible) and the set-down bin's (returnSetDownBins) ask it.
func recoveryRefused(o *orders.Order, hist *orders.History) string {
	if o.RecoversOrderID != nil {
		return fmt.Sprintf("order %d is itself the return of order %d: a return gets one try, then a person",
			o.ID, *o.RecoversOrderID)
	}
	if o.Status != protocol.StatusCancelled && o.Status != protocol.StatusFailed {
		return fmt.Sprintf("order %d is %s; only a cancelled or failed order's bin is returned", o.ID, o.Status)
	}
	if hist == nil {
		return fmt.Sprintf("order %d has no %s row in its history", o.ID, o.Status)
	}
	if o.Status == protocol.StatusFailed && hist.Code == codeCargoLedgerMismatch {
		return fmt.Sprintf("order %d failed with %s: Core cannot tell what the robot holds, so a person sorts it out",
			o.ID, codeCargoLedgerMismatch)
	}
	return ""
}

// tryReturnCarriedBin is the door with the cancel-return policy, and the hold
// row when the door says no.
func (e *Engine) tryReturnCarriedBin(bin *bins.Bin, robotID string, robot fleet.RobotStatus, carrier *orders.Order) {
	recovers := carrier.ID
	order, detail, err := e.orderCarriedBinDown(bin.ID, robotID, onDeckRequest{
		actor:    cancelReturnActor,
		action:   actionReturnOrdered,
		recovers: &recovers,
		choose:   e.chooseReturn(carrier),
	})
	if err != nil {
		// EVERY REFUSAL IS A HOLD ROW: the policy found nowhere, the door's own
		// gates said no, or the fleet refused the dispatch (the order is already
		// failed with its code). The bin stays on the deck, as it would have
		// without this file, and the row says why.
		reason := err.Error()
		if nr, ok := err.(*CarriedBinNotRecoverable); ok {
			reason = nr.Reason
		}
		e.recordReturnHeld(bin, robotID, carrier, reason)
		e.notifyBinReturn(carrier, bin, protocol.BinReturnHeld, "", heldOnDeck(robotID, reason))
		return
	}
	e.logFn("engine: cancel return: bin %d returns for ended order %d as order %d — %s",
		bin.ID, carrier.ID, order.ID, detail)
	e.notifyBinReturn(carrier, bin, protocol.BinReturnReturning, order.DeliveryNode, "")
}

// notifyBinReturn tells the ended order's station what became of its bin.
// Notice-only: the Edge records it against the ended order and shows
// it; no order status and no lineside count moves. A station-less carrier has
// nobody to tell. Best-effort: a send that fails is logged, and the bin's
// fate is still on the order page and in recovery_actions.
func (e *Engine) notifyBinReturn(cancelled *orders.Order, bin *bins.Bin, state, destination, reason string) {
	// A dig leg that only moves a blocker projects to nobody (dispatch
	// legProjects) and tells the station nothing: its cart's return is Core's
	// own. Every other order is addressed to its requester.
	// PIN: TestCancelReturnNotice_ABlockerLegTellsTheStationNothing
	if cancelled != nil && cancelled.SpeaksAsParent() && cancelled.ProjectsToStationUID == "" {
		return
	}
	cancelled = e.orderTheEdgeHolds(cancelled)
	if cancelled == nil || cancelled.Requester() == "" || cancelled.EdgeUUID == "" {
		return
	}
	if err := e.SendDataToEdge(protocol.SubjectBinReturn, cancelled.Requester(), &protocol.BinReturn{
		OrderUUID:   cancelled.EdgeUUID,
		BinLabel:    bin.Label,
		PayloadCode: bin.PayloadCode,
		State:       state,
		Destination: destination,
		Reason:      reason,
		At:          clock.Now().UTC(),
	}); err != nil {
		e.logFn("engine: cancel return: notify %s of bin %d (%s): %v", cancelled.Requester(), bin.ID, state, err)
	}
}

// orderTheEdgeHolds is the order a notice about o's bin is keyed on: the one
// answer to which order a notice names (domain.Order.SpeaksAsParent, whose SQL
// twin the landing's read and the bins feed ask). A station-unaware child, a
// dig leg, carries a UUID Core minted, and the station placed no order under
// it, so a notice keyed on it would match no row there and be shown on no
// order: it names its parent, the order the station placed. Every other order
// names itself, a home clear's leg included (its station has its row). One
// read, only for a dig leg; a read that fails keeps what it has.
// PIN: TestSpeaksAs_OneAnswerForEveryAsker
func (e *Engine) orderTheEdgeHolds(o *orders.Order) *orders.Order {
	if o == nil || !o.SpeaksAsParent() {
		return o
	}
	parent, err := e.db.GetOrder(*o.ParentOrderID)
	if err != nil || parent == nil {
		return o
	}
	return parent
}

// returnOrderEnded is the second half of the notice: a return order reaching a
// terminal status tells the ended order's station how it ended. Delivered
// is "returned"; failed or cancelled is "held", naming no place: the bin is
// on a deck, for the watch, or where it stood if the return never lifted it.
//
// EVERY OTHER ORDER COSTS NOTHING. The terminal events carry the emitting
// order's recovers_order_id (set in dispatch.transition's fire actions, where
// the order is in hand), so an order that returns no bin — every order but a
// Core-minted return — is turned away here on the payload, with no read.
func (e *Engine) returnOrderEnded(orderID int64, recovers *int64, state, reason string) {
	if recovers == nil {
		return
	}
	ret, err := e.db.GetOrder(orderID)
	if err != nil || ret == nil {
		return
	}
	cart, err := ret.OnlyBin()
	if err != nil || cart == nil {
		return
	}
	// EventOrderCompleted fires on (*, Delivered) AND on (Delivered,
	// Confirmed). "Returned" is the bin set down, which is the first.
	if state == protocol.BinReturnReturned && ret.Status != protocol.StatusDelivered {
		return
	}
	cancelled, err := e.db.GetOrder(*recovers)
	if err != nil || cancelled == nil {
		return
	}
	bin, err := e.BinService().GetBin(*cart)
	if err != nil || bin == nil {
		return
	}
	if state == protocol.BinReturnHeld {
		reason = fmt.Sprintf("return order %d ended %s: %s", ret.ID, ret.Status, reason)
	}
	e.notifyBinReturn(cancelled, bin, state, ret.DeliveryNode, reason)
}

// wireCancelReturnNotices subscribes returnOrderEnded to the three terminal
// events a return order can reach.
func (e *Engine) wireCancelReturnNotices() {
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		e.returnOrderEnded(evt.Payload.OrderID, evt.Payload.RecoversOrderID, protocol.BinReturnReturned, "")
	}, EventOrderCompleted)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		e.returnOrderEnded(evt.Payload.OrderID, evt.Payload.RecoversOrderID, protocol.BinReturnHeld, evt.Payload.Detail)
	}, EventOrderFailed)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCancelledEvent]) {
		e.returnOrderEnded(evt.Payload.OrderID, evt.Payload.RecoversOrderID, protocol.BinReturnHeld, evt.Payload.Reason)
	}, EventOrderCancelled)
}

// heldOnDeck is a held carried bin's reason for its station: where the bin is,
// then why. The station's line names no place (the Edge's BinReturnLine), and
// the watch holds a bin only while its robot's jack reads it loaded. The hold
// of a bin recorded with another on one deck says which robot in its own words.
// PIN: TestCancelReturn_EligibilityThroughTheWatch
func heldOnDeck(robotID, why string) string { return "on robot " + robotID + "; " + why }

// recordReturnHeld writes the episode's hold: the bin stays on the deck, as it
// would have without this file, and the row says why.
func (e *Engine) recordReturnHeld(bin *bins.Bin, robotID string, carrier *orders.Order, reason string) {
	held := fmt.Sprintf("order %d %s with the bin on %s: held — %s", carrier.ID, carrier.Status, robotID, reason)
	if aerr := e.db.RecordRecoveryAction(actionReturnHeld, "bin", bin.ID, held, cancelReturnActor); aerr != nil {
		e.logFn("engine: cancel return: audit hold for bin %d: %v", bin.ID, aerr)
	}
	e.logFn("engine: cancel return: bin %d %s", bin.ID, held)
}

// chooseReturn binds the one chooser (dispatch.Dispatcher.BinHome) into the
// door's choose. The door hands choose the carrier from its own read. If that
// is no longer the carrier the watch decided on, the bin's job changed under
// the attempt and the policy declines rather than return a bin for an order it
// did not judge.
func (e *Engine) chooseReturn(judged *orders.Order) func(*bins.Bin, fleet.RobotStatus, *orders.Order) (*nodes.Node, string, error) {
	return func(bin *bins.Bin, robot fleet.RobotStatus, carrier *orders.Order) (*nodes.Node, string, error) {
		if carrier == nil || carrier.ID != judged.ID {
			return nil, "", fmt.Errorf("the bin's last order is no longer order %d", judged.ID)
		}
		return e.chooseHome(bin, robot, carrier)
	}
}

// chooseHome is the one chooser both triggers share, the watch through
// chooseReturn and the bins page's Return button directly: where a bin goes
// home (dispatch.Dispatcher.BinHome), or a refusal naming every place tried.
// carrier may be nil (a bin with no order on record).
func (e *Engine) chooseHome(bin *bins.Bin, _ fleet.RobotStatus, carrier *orders.Order) (*nodes.Node, string, error) {
	return e.dispatcher.BinHome(bin, carrier)
}

// returnTried reports whether this (bin, carrier) episode has had its attempt.
func (e *Engine) returnTried(binID, carrierID int64) bool {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	return e.returnAttempted[binID] == carrierID
}

// markReturnTried is the test-and-set: true if this call recorded the episode,
// false if another host already had. Under dropObsMu beside the drop maps, and
// RELEASED before the caller reaches the door, whose forgetDrop takes the same
// mutex.
//
// Keyed on the CARRIER, not the bin: a bin whose failed carrier stamped it can
// stay on the deck and be claimed again through a named-bin door, and that
// later cancel is a new episode with its own attempt.
func (e *Engine) markReturnTried(binID, carrierID int64) bool {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	if e.returnAttempted == nil {
		e.returnAttempted = map[int64]int64{}
	}
	if e.returnAttempted[binID] == carrierID {
		return false
	}
	e.returnAttempted[binID] = carrierID
	return true
}
