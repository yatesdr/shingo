// carrier_left.go — the one verb for "the carrier left this slot".

package engine

import (
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// carrierLeft is the verb for a carrier leaving a slot: the pointer and the
// count go in one statement (uop.ClearActiveBin), then the identity, recorded
// as a departure through the lineside doorway (recordLinesideCarrier); a reader
// between the two sees an empty slot with the old identity for one statement.
// Every clear of active_bin_id is a verb of this file, so none leaves the last
// occupant's identity for the next to inherit; the verb sits beside the
// doorway, not on uop.Mutator, because uop cannot import engine. The departure
// is recorded when a carrier was bound (wasBound) or the clear failed (the
// carrier left); a seat already empty records none, which would re-arm
// betweenBins. A nil sink writes nothing.
// PIN: TestArch_CarrierLeavesThroughOneVerb, TestCarrierLeft_AnEmptySeatRecordsNoDeparture
func (e *Engine) carrierLeft(nodeID int64, nodeName string) error {
	sink := e.deltaSink()
	if sink == nil {
		return nil
	}
	wasBound, err := sink.ClearActiveBin(nodeID)
	if wasBound || err != nil {
		e.recordLinesideCarrier(nodeID, nodeName, domain.UnknownCarrier(), domain.CarrierDeparted)
	}
	return err
}

// carrierLeftLocked is carrierLeft under countMu (Engine.countMu, which
// serialises every path that moves a seat's count), for a caller that does not
// hold it and clears whatever is bound: the changeover cancel's reseat, which
// Core answered with no carrier at the node (applyReseat).
// PIN: TestSeatWriters_TakeTheCountLock
func (e *Engine) carrierLeftLocked(nodeID int64, nodeName string) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.carrierLeft(nodeID, nodeName)
}

// carrierLeftIfBound is carrierLeft for one named carrier, under countMu: the
// pointer and the count go only while binID is still the one bound, checked in
// the clear's own statement (uop.ClearActiveBinIfBound) at no extra statement,
// and the departure is recorded then or when the clear fails. Its callers saw
// binID bound on a read before the lock (the admin Move's Released
// announcement, Order B's completion); a carrier that landed in between keeps
// its pointer and count. endedSeq is the placement stamp of the move that ended
// the stay (the Released's PlacedSeq; 0 from Order B or an older Core): a seat
// bound at a newer stamp is the carrier landed again, and keeps it. It reports
// whether it cleared.
// PIN: TestCarrierLeftIfBound_ALandingInTheWindowStands, TestEmptySlotGuard_CostsNoStatement
func (e *Engine) carrierLeftIfBound(nodeID int64, nodeName string, binID, endedSeq int64) (bool, error) {
	sink := e.deltaSink()
	if sink == nil {
		return false, nil
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	cleared, err := sink.ClearActiveBinIfBound(nodeID, binID, endedSeq)
	if cleared || err != nil {
		e.recordLinesideCarrier(nodeID, nodeName, domain.UnknownCarrier(), domain.CarrierDeparted)
	}
	return cleared, err
}

// setSeatCountLocked writes a count Core made for the carrier bound at a seat,
// with its new generation stamp (uop.SetClaimCountAndEpoch), under countMu:
// a CLEAR's zero, a home clear's zero, the market pull-back's auto-clear and
// an unfenced Record Count. Every caller is past the network call that made
// the count and holds no lock. nil sink: nothing is written.
// PIN: TestSeatWriters_TakeTheCountLock
func (e *Engine) setSeatCountLocked(nodeID int64, claimID *int64, count int, binID, deltaEpoch int64) error {
	sink := e.deltaSink()
	if sink == nil {
		return nil
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return sink.SetClaimCountAndEpoch(nodeID, claimID, count, binID, deltaEpoch)
}

// carrierGone reads what carrierLeft writes: no bin bound to the seat, and the
// last carrier recorded as departed. A seat that is merely unbound (a carrier
// placed by a path that sent no landing) is not gone; it cannot say. Two
// readers: nodeStateOf's seat (swap_leg_role.go: NodeState.Seat, which the
// done rule reads for the part on the line) and betweenBins (produce_hold.go),
// whose hold with nothing coming rests on it. Whether a bin is on a node is
// not this: that is binOnNode, from Core's record.
func carrierGone(rt *processes.RuntimeState) bool {
	return rt != nil && rt.ActiveBinID == nil && rt.LinesideSource == string(domain.CarrierDeparted)
}

// carrierLeftAtPickup is carrierLeft at the robot's pickup: the same two
// halves, with the pointer/count statement (uop's LeaveAtPickup) also stamping
// the lift's generation as the departed carrier's (last_bin_epoch =
// max(active, pickupEpoch)) and adding hold ticks of holdPart to the seat's
// hold: the ticks counted after the lift that had been charged to the carrier.
// It costs the same statements as carrierLeft. The departure is recorded
// whether or not the statement failed.
func (e *Engine) carrierLeftAtPickup(nodeID int64, nodeName string, pickupEpoch int64, hold int, holdPart string) error {
	sink := e.deltaSink()
	if sink == nil {
		return nil
	}
	err := sink.LeaveAtPickup(nodeID, pickupEpoch, hold, holdPart)
	e.recordLinesideCarrier(nodeID, nodeName, domain.UnknownCarrier(), domain.CarrierDeparted)
	return err
}

// carrierClearedInPlace records a Core clear-for-reuse of the carrier bound at
// a slot that the carrier does NOT leave: the count and the new generation
// stamp land (uop.SetClaimCountAndEpoch), and the carrier is known-empty, said
// by the operator whose clear it was — the shape operator_bin_ops.go's CLEAR
// records. Used by the market-pullback auto-clear and a dedicated loader's
// home clear (ClearLoaderHome). Not a departure: the pointer stays, and the
// identity is an answer, not an absence. The count is written under countMu
// (setSeatCountLocked); neither caller holds it.
func (e *Engine) carrierClearedInPlace(nodeID int64, nodeName string, claimID *int64, binID, deltaEpoch int64) error {
	if e.deltaSink() == nil {
		return nil
	}
	err := e.setSeatCountLocked(nodeID, claimID, 0, binID, deltaEpoch)
	e.recordLinesideCarrier(nodeID, nodeName, domain.KnownCarrier(""), domain.CarrierFromOperator)
	return err
}
