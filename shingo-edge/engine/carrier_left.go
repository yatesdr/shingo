// carrier_left.go — the one verb for "the cart left this seat" (leaveSeat).

package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// leaveSeat is the verb for a cart leaving a seat: pointer and count in one
// statement (uop.LeaveSeat), only while the seat holds the cart the act read
// (l.BinID, including none), and, when a cart left, the departure through the
// lineside doorway (recordLinesideCarrierIn), in one transaction: the word's
// that called it (inWord), else its own. A seat read empty records none,
// which would re-arm betweenBins. A seat holding another cart takes neither,
// and the refusal is logged by writer after the commit. Every production
// clear of active_bin_id is this verb's or closeSeatIn's but a LOAD naming no
// bin (processes.SetRuntimeForLoad); it sits beside the doorway because uop
// cannot import engine. A nil sink writes nothing. Caller holds countMu.
// PIN: TestArch_CarrierLeavesThroughOneVerb, TestCarrierLeft_AnEmptySeatRecordsNoDeparture
func (e *Engine) leaveSeat(nodeID int64, nodeName, writer string, l processes.Leave) (bool, error) {
	sink := e.deltaSink()
	if sink == nil {
		return false, nil
	}
	var landed, wasBound bool
	err := e.inWord(writer, func() error {
		var err error
		landed, wasBound, err = sink.LeaveSeat(e.countDB(), nodeID, l)
		if err != nil || !wasBound {
			return err
		}
		return e.recordLinesideCarrierIn(e.countDB(), nodeID, domain.UnknownCarrier(), domain.CarrierDeparted)
	})
	switch {
	case err != nil:
		return false, err
	case !landed:
		e.afterCount(func() { e.logRefusedCartWrite(writer, nodeID, nodeName, leavePlanned(l), "") })
	case wasBound:
		e.debugFn("lineside carrier: node=%d (%s) cleared, source=%s", nodeID, nodeName, domain.CarrierDeparted)
	}
	return landed, nil
}

// closeSeatIn is the produce RELEASE's leave, on the transaction that ships
// the cart's count (ex): the pointer and the count go, and the seat keeps the
// cart it read (binID) as its closed cart (processes.Leave.Close), so every
// reader of the pointer reads the seat empty from here while the cart still
// stands there. Its row is the RELEASE's (row, with Close). The departure is
// recorded through the lineside doorway in the same transaction when a cart
// left. refused is a seat that no longer holds the cart read: nothing is
// written, and the caller logs it once the transaction commits
// (logRefusedCartWrite). A nil sink writes nothing. Caller holds countMu.
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves, TestCarrierLeft_TheProduceReleaseLeavesOnlyTheCartItRead
// PIN: TestProduceRelease_TheReleaseRowReachesCoreWhenTheReleaseRings
func (e *Engine) closeSeatIn(ex processes.DBTX, nodeID int64, binID *int64, row stationlog.Release) (refused bool, err error) {
	sink := e.deltaSink()
	if sink == nil {
		return false, nil
	}
	landed, wasBound, err := sink.LeaveSeat(ex, nodeID, processes.Leave{BinID: binID, Close: true, By: byRelease, Release: row})
	if err != nil || !landed {
		return err == nil, err
	}
	if wasBound {
		return false, e.recordLinesideCarrierIn(ex, nodeID, domain.UnknownCarrier(), domain.CarrierDeparted)
	}
	return false, nil
}

// closedCartLeft ends the seat's closed cart when it leaves: rt read the seat
// holding binID closed and no cart open (RuntimeState.ClosedBinID), and the
// lift of binID or Core's Released naming it has come. One statement and its
// row on the word's transaction (a failure fails the word), guarded by the
// stay (processes.EndClosedCart): a cart bound since, or a stay placed after
// endedSeq, keeps the seat, and writer logs the refusal after the commit. The
// RELEASE that closed the cart shipped its count, cleared the pointer and
// recorded the departure. It reports whether rt held binID closed, the whole
// of the caller's seat work. by is the word, for the leave row. Caller holds
// countMu.
// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
func (e *Engine) closedCartLeft(nodeID int64, nodeName, writer, by string, rt *processes.RuntimeState, binID, endedSeq int64) bool {
	if !holdsClosed(rt, binID) {
		return false
	}
	switch ended, err := processes.EndClosedCart(e.countDB(), nodeID, binID, endedSeq, by); {
	case err != nil:
		e.logFn("closed cart: bin %d leaving %s: %v", binID, nodeName, err)
		e.countFailed(err)
	case !ended:
		e.afterCount(func() {
			e.logRefusedCartWrite(writer, nodeID, nodeName, fmt.Sprintf("closed bin %d", binID), "")
		})
	}
	return true
}

// holdsClosed reports whether rt read the seat holding binID closed and no
// cart open (RuntimeState.ClosedBinID).
func holdsClosed(rt *processes.RuntimeState, binID int64) bool {
	return rt != nil && rt.ActiveBinID == nil && rt.ClosedBinID != nil && *rt.ClosedBinID == binID
}

// leavePlanned names the cart a leave was for, for the refused-write line.
func leavePlanned(l processes.Leave) string {
	if l.BinID == nil {
		return "no cart"
	}
	if l.Saw != nil {
		return fmt.Sprintf("bin %d as its ask saw the seat", *l.BinID)
	}
	if l.EndedSeq != 0 {
		return fmt.Sprintf("bin %d placed at or before %d", *l.BinID, l.EndedSeq)
	}
	return fmt.Sprintf("bin %d", *l.BinID)
}

// carrierLeft is leaveSeat for the cart the seat holds now, read here. No
// production caller: test fixtures' lifts. A departure Core answers is
// carrierLeftAsSeen's, for the cart the ask saw. Caller holds countMu, so the
// read and the leave see one seat. A node with no seat row has no cart to
// leave.
func (e *Engine) carrierLeft(nodeID int64, nodeName string) error {
	if e.deltaSink() == nil {
		return nil
	}
	rt, err := e.db.GetProcessNodeRuntime(nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the seat a cart leaves: %w", err)
	}
	_, err = e.leaveSeat(nodeID, nodeName, "a cart's leave", processes.Leave{BinID: rt.ActiveBinID})
	return err
}

// carrierLeftAsSeen is leaveSeat for the open cart a seat's ask saw (saw,
// seatSawOf), under countMu: Core answered a reseat or a seat repair with no
// cart at the node (applyReseat, applySeatRepair; word, stationlog.WordReseat
// or WordRepair, names the transaction and its rows). It leaves only while the
// seat still holds exactly what the ask saw (processes.Leave.Saw), so a cart
// that landed since, the same one included, keeps its seat. An ask that saw no
// open cart leaves the seat as it is: a closed cart's departure is its lift's
// (closedCartLeft). seq is the answer's placement stamp (0: none), told to
// every seat at the node in the leave's transaction, whether the seat still
// held what the ask saw or not.
// PIN: TestSeatWriters_TakeTheCountLock, TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw
// PIN: TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing
func (e *Engine) carrierLeftAsSeen(nodeID int64, nodeName string, saw protocol.SeatSaw, seq int64, word string) error {
	if saw.BinID == 0 && seq <= 0 {
		return nil
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.inWord(word, func() error {
		if saw.BinID != 0 {
			bin := saw.BinID
			if _, err := e.leaveSeat(nodeID, nodeName, "an answer of no cart", processes.Leave{BinID: &bin, Saw: &saw, By: word}); err != nil {
				return err
			}
		}
		e.tellSeats(nodeName, seq, word, 0)
		return nil
	})
}

// seatSawOf is what the seat rt read holds, as a seat's ask names it
// (protocol.SeatSaw): the open cart, the closed cart a produce RELEASE kept
// (RuntimeState.ClosedBinID) and the placement stamp. A seat with no runtime
// row (nil) holds nothing.
func seatSawOf(rt *processes.RuntimeState) protocol.SeatSaw {
	var saw protocol.SeatSaw
	if rt == nil {
		return saw
	}
	if rt.ActiveBinID != nil {
		saw.BinID = *rt.ActiveBinID
	}
	if rt.ClosedBinID != nil {
		saw.ClosedBinID = *rt.ClosedBinID
	}
	if rt.PlacedSeq != nil {
		seq := *rt.PlacedSeq
		saw.PlacedSeq = &seq
	}
	return saw
}

// sawText names what a seat held (seatSawOf), for the seat repair's log line.
func sawText(saw protocol.SeatSaw) string {
	switch {
	case saw.BinID != 0:
		return fmt.Sprintf("bin %d", saw.BinID)
	case saw.ClosedBinID != 0:
		return fmt.Sprintf("closed bin %d", saw.ClosedBinID)
	}
	return "no cart"
}

// seatHolds reports whether a seat holding saw holds the cart Core's bins copy
// names at its node (core, 0 for none), by bin identity alone, never the
// generation: its open cart is core; or, with no open cart, its closed cart is
// core, or Core names none there (the closed cart's departure, which its lift
// ends: closedCartLeft); or it holds nothing and Core names none. A seat that
// does not hold Core's cart is the seat repair's difference. The board does
// not read it: it shows the seat as it is.
// PIN: TestSeatRepair_TheCompare
func seatHolds(saw protocol.SeatSaw, core int64) bool {
	switch {
	case saw.BinID != 0:
		return saw.BinID == core
	case saw.ClosedBinID != 0:
		return core == 0 || core == saw.ClosedBinID
	default:
		return core == 0
	}
}

// carrierLeftIfBound is leaveSeat for one named cart, under countMu. Its
// production caller, Order B's completion (applyOrderBSimple), saw binID bound
// on a read before the lock; a cart that landed in between keeps its pointer
// and count. endedSeq is the placement stamp of the move that ended the stay
// (0 from Order B): a seat bound at a newer stamp is the cart landed again, and
// keeps it. The leave row names edge:order-b. It reports whether it cleared.
// PIN: TestCarrierLeftIfBound_ALandingInTheWindowStands, TestEmptySlotGuard_CostsNoStatement
func (e *Engine) carrierLeftIfBound(nodeID int64, nodeName string, binID, endedSeq int64) (bool, error) {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.leaveSeat(nodeID, nodeName, "a named cart's leave", processes.Leave{BinID: &binID, EndedSeq: endedSeq, By: byOrderB})
}

// setSeatCountLocked writes a count Core made for binID, the carrier Core
// named, with its new generation stamp (uop.SetClaimCountAndEpoch), under
// countMu, while that carrier is bound or the seat holds no cart as the act
// read it (read): a CLEAR's zero, a home clear's zero, the market pull-back's
// auto-clear and an unfenced Record Count. Every caller is past the network
// call that made the count and holds no lock. by names the door (or the
// person) for the count row. landed is false when the seat holds another cart;
// a nil sink writes nothing and refuses nothing (true).
// PIN: TestSeatWriters_TakeTheCountLock, TestClearBin_TheZeroLandsOnlyOnTheClearedCarrier
func (e *Engine) setSeatCountLocked(read processes.Carrier, claimID *int64, count int, binID, deltaEpoch int64, by string) (landed bool, err error) {
	sink := e.deltaSink()
	if sink == nil {
		return true, nil
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return sink.SetClaimCountAndEpoch(read, claimID, count, binID, deltaEpoch, by)
}

// The Edge doors a seat row names (stationlog.Change.By) beside the hold
// actors (holdDropBy*): a cart word's rows name the word (stationlog.Word*),
// and Core's counts the adjustment's actor.
const (
	byClear       = "edge:clear"
	byHomeClear   = "edge:home-clear"
	byMarketClear = "edge:market-clear"
	byOrderB      = "edge:order-b"
	byRelease     = "edge:release"
)

// carrierGone reads what carrierLeft writes: no bin bound to the seat, and the
// last carrier recorded as departed. A seat that is merely unbound (a carrier
// placed by a path that sent no landing) is not gone; it cannot say. Three
// readers: nodeStateOf's seat (swap_leg_role.go: NodeState.Seat, which the
// done rule reads for the part on the line), betweenBins (produce_hold.go),
// whose hold with nothing coming rests on it, and carryFlipBucket's past arm,
// which drops an unbound partner's departure mark on it. Whether a bin is on a node is
// not this: that is binOnNode, from Core's record.
func carrierGone(rt *processes.RuntimeState) bool {
	return rt != nil && rt.ActiveBinID == nil && rt.LinesideSource == string(domain.CarrierDeparted)
}

// carrierClearedInPlace records a Core clear-for-reuse of the carrier bound at
// a slot that the carrier does NOT leave: the count and the new generation
// stamp land (uop.SetClaimCountAndEpoch), and the carrier is known-empty, said
// by the operator whose clear it was — the shape operator_bin_ops.go's CLEAR
// records. Used by the market-pullback auto-clear and a dedicated loader's
// home clear (ClearLoaderHome). Not a departure: the pointer stays, and the
// identity is an answer, not an absence. The count is written under countMu
// (setSeatCountLocked); neither caller holds it, and by names its door. read
// is the seat as the act read it; a seat holding another cart than binID takes
// neither the zero nor the identity, and says so.
func (e *Engine) carrierClearedInPlace(read processes.Carrier, nodeName string, claimID *int64, binID, deltaEpoch int64, by string) error {
	if e.deltaSink() == nil {
		return nil
	}
	landed, err := e.setSeatCountLocked(read, claimID, 0, binID, deltaEpoch, by)
	if err == nil && !landed {
		e.logRefusedCartWrite("clear in place", read.NodeID(), nodeName, fmt.Sprintf("bin %d", binID), "")
		return nil
	}
	e.recordLinesideCarrier(read.NodeID(), nodeName, domain.KnownCarrier(""), domain.CarrierFromOperator)
	return err
}
