// carrier_left.go — the one verb for "the carrier left this slot".

package engine

import (
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// carrierLeft is THE verb for a carrier leaving a slot: the pointer and the
// count go (one statement, uop.ClearActiveBin), and the identity goes with
// them through the lineside doorway, recorded as a departure. Every path that
// nulls active_bin_id comes through here — the bin pickup, the admin-Move
// release announcement, the cancel reconcile's confirmed-empty arm, Order B's
// completion, and the produce finalize/ingest resets — so none of them can
// clear the pointer and leave the previous occupant's identity standing for
// the next one to inherit (TestArch_CarrierLeavesThroughOneVerb).
//
// ── WHY IT LIVES HERE AND NOT ON uop.Mutator ─────────────────────────────
//
// The doorway (recordLinesideCarrier) is an engine method, and it has to be
// the one used: it is the single writer of the identity and names who said
// it. uop cannot call it — engine imports uop, so the call would be a cycle —
// and handing the Mutator an engine callback would hide the doorway behind
// wiring. So the Mutator keeps the pointer/count half, and the verb that
// composes both halves sits beside the doorway.
//
// ── TWO STATEMENTS, IN THIS ORDER ────────────────────────────────────────
//
// The pointer and count first, then the identity. A reader landing between
// the two sees an empty slot still carrying the departed carrier's identity
// for one statement — the same window the pickup always had before the
// identity briefly rode the store's pointer statement. The identity is
// cleared even when the pointer write failed: the carrier physically left,
// and a held-over identity is a confident wrong answer about the next one.
//
// ── A DEPARTURE ONLY WHEN A CARRIER LEFT ─────────────────────────────────
//
// The departure is recorded only when a carrier was bound before the clear:
// the clear's own statement says so (uop.ClearActiveBin's wasBound). A clear
// of a seat already empty (a changeover cancel's reseat finding no carrier,
// applyReseat) recorded one too, and that re-armed "between bins"
// (betweenBins) on a departure that never happened. The pointer and count are
// cleared either way, as before. A clear that fails records the departure as
// before: the carrier physically left. Pinned by
// TestCarrierLeft_AnEmptySeatRecordsNoDeparture.
//
// nil sink (tests and off-modes): nothing is written, pointer or identity,
// matching the nil-guard every caller of the sink had before.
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

// carrierLeftLocked is carrierLeft under countMu, for a caller that does not
// hold it and clears whatever is bound: the changeover cancel's reseat, which
// Core answered with no carrier at the node. countMu serialises every path
// that moves a seat's count (Engine.countMu); the three callers of carrierLeft
// that ran beside it are census E.1's, re-read at 55aa18a5. Pinned by
// TestSeatWriters_TakeTheCountLock.
func (e *Engine) carrierLeftLocked(nodeID int64, nodeName string) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.carrierLeft(nodeID, nodeName)
}

// carrierLeftIfBound is carrierLeft for one named carrier, under countMu: the
// pointer and the count go only while binID is still the one bound, in the
// clear's own statement (uop.ClearActiveBinIfBound), and the departure is
// recorded only then. For a caller that saw binID bound on its own read before
// the lock: the admin Move's Released announcement and Order B's completion. A
// carrier that landed between that read and the lock keeps its pointer and its
// count (owner, 2026-11-19: the check and the clear are one statement), at no
// statement of its own (TestEmptySlotGuard_CostsNoStatement). Reports whether
// it cleared. Pinned by TestCarrierLeftIfBound_ALandingInTheWindowStands.
//
// endedSeq is the placement stamp of the move that ended the carrier's stay
// (the Released's PlacedSeq), 0 when the caller has none (Order B, an older
// Core): a seat bound at a newer stamp is the carrier landed again, and keeps
// it, in the same statement.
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
// the count and holds no lock. nil sink: nothing is written. Pinned by
// TestSeatWriters_TakeTheCountLock.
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

// carrierLeftAtPickup is carrierLeft at the robot's pickup (Lane H, DECISIONS
// D11): the same two halves, with the pointer/count statement also stamping
// the lift's generation as the departed carrier's (last_bin_epoch =
// max(active, pickupEpoch), DESIGN-H §11(e)) and adding hold ticks of
// holdPart to the seat's hold — the ticks counted after the lift that had been
// charged to the carrier (R4). Same statement count as carrierLeft (+0).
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
