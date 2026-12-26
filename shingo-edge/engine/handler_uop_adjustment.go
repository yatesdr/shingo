package engine

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// HandleUOPAdjustment writes a count Core set for a carrier (a bins page or line
// count, a load, a clear, a lifecycle announcement) to the seat, and
// EventUOPAdjusted refreshes the screen. One naming a row of this station's
// log (adj.LogEra, adj.LogID) is applied at it (countAtRow); any other is
// written as Core stated it, an older Core's stream fence (adj.AsOfNet) read
// only to tell its announcement from a current Core's (below).
// adj.Released clears the seat's cart and count, or ends its closed cart,
// unless bound at a newer placement stamp (releasedWord). A person's count at
// an empty node binds the carrier (its pile dropped); one naming a bin another
// occupies is rejected. A bound key binds nothing: a landing does.
// PIN: TestFloorWire_AV019CoresBoundIsACountHere, TestHandleUOPAdjustment_StagedUnboundBinBindsOnCorrection, TestHandleUOPAdjustment_CorrectionForBinBoundElsewhereRejected
// PIN: TestToldStamp_APickupAndARetireOfAnotherCartMoveIt
func (e *Engine) HandleUOPAdjustment(adj protocol.UOPAdjustment) {
	if adj.Released {
		e.releasedWord(adj)
		return
	}
	node, rt := e.uopAdjustmentSeat(adj)
	if rt == nil {
		return
	}

	if rt.ActiveBinID == nil && protocol.IsLifecycleActor(adj.Actor) {
		// An empty slot is not an invitation: a lifecycle announcement (a
		// release, a dispatch claim, a press finishing) does not bind here,
		// because by the time it lands a robot has often lifted the carrier it
		// names, and every part made after would be charged to it. The arriving
		// carrier brings its own identity on delivery.
		// PIN: TestProduceFinalizeAnnouncement_DoesNotBindADepartedCarrierBeforeTheFirstTick, TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson
		log.Printf("uop_adjustment: bin %d at node %s is a Core lifecycle announcement (actor=%q) "+
			"and the slot is empty — not binding a carrier that has left",
			adj.BinID, adj.CoreNodeName, adj.Actor)
		return
	}

	if rt.ActiveBinID == nil {
		// A person's count at a node with no bin bound: the carrier is staged
		// here and was never bound, so bind it with the count and epoch and
		// its ticks resume (bindStagedByCount, which says why a refusal is
		// one). It drops a held pile: the person's number is the record.
		// PIN: TestRecount_APersonsCountBindsOverAPile
		if e.deltaSink() == nil {
			return
		}
		bound, err := e.bindStagedByCount(node, rt, adj)
		if err != nil {
			log.Printf("uop_adjustment: bind staged bin %d to node %s via count correction: %v", adj.BinID, adj.CoreNodeName, err)
			return
		}
		if !bound {
			return
		}
		log.Printf("uop_adjustment: bound staged bin %d to node %s via count correction (remaining=%d epoch=%d)",
			adj.BinID, adj.CoreNodeName, adj.NewRemaining, adj.Epoch)
		// The identity hand-off: a count binds a carrier whose
		// payload its envelope does not carry, so the bind's doorway records the
		// part the position's active claim names, assumed (recordBoundCarrier),
		// over whatever the slot said before. A person's load or clear names it
		// (UOPAdjustment.PayloadKnown).
		carrier, src := domain.UnknownCarrier(), domain.CarrierFromDelivery
		if adj.PayloadKnown {
			carrier, src = domain.KnownCarrier(domain.LinesidePayloadCode(adj.PayloadCode)), domain.CarrierFromOperator
		}
		e.recordBoundCarrier(node, carrier, src)
		e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
			ProcessNodeID: node.ID,
			CoreNodeName:  adj.CoreNodeName,
			BinID:         adj.BinID,
			NewRemaining:  adj.NewRemaining,
			Actor:         adj.Actor,
		}})
		return
	}

	if *rt.ActiveBinID != adj.BinID {
		// A different bin is bound here: the correction is for a bin bound
		// somewhere else. Keep rejecting: never evict or overwrite the bin
		// physically present at this node.
		log.Printf("uop_adjustment: bin %d not active at node %s (active_bin_id=%v) — bound elsewhere, ignoring",
			adj.BinID, adj.CoreNodeName, rt.ActiveBinID)
		return
	}

	// A count Core declared at a row of this station's log (a line count's
	// row, else the row Core had applied) is applied there, rebased by what
	// the seat's rows after it moved the cart by, or not at all where one of
	// them is a later count of the cart (countAtRow). One rule for every count,
	// a reset's included: never the absolute write below.
	// PIN: TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt
	// PIN: TestScenario_CountDecl_ALateResetIsRebasedToCores (integration)
	if adj.LogEra != 0 || adj.LogID != 0 {
		if e.deltaSink() == nil {
			return
		}
		at := stationlog.Ref{Era: adj.LogEra, ID: adj.LogID}
		applied, remaining, _ := e.countAtRow(node, adj.BinID, adj.NewRemaining, adj.Actor, at,
			func(ex processes.DBTX, n int) (bool, error) {
				return e.deltaSink().CountFromCore(ex, node.ID, rt.ActiveClaimID, adj.BinID, adj.Epoch, n, adj.Actor, at)
			})
		if applied {
			e.recordDeclaredPart(node, adj)
			e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{ProcessNodeID: node.ID,
				CoreNodeName: adj.CoreNodeName, BinID: adj.BinID, NewRemaining: remaining, Actor: adj.Actor}})
		}
		return
	}

	// A person's act is applied once. A LOAD or CLEAR here writes Core's reply
	// first; a current Core's announcement of it names its row (above) or is
	// fenced, and taken as stated. An older Core's unfenced one naming the
	// generation this slot holds for this carrier is news already taken, so
	// it is ignored; a person's count never is.
	// PIN: TestPinF7_LocalClearThenTickThenUnfencedEchoKeepsTheTick, TestScenario_CountDecl_CoresEchoOfTheStationsLoadKeepsItsTicks
	if protocol.IsLifecycleActor(adj.Actor) && adj.AsOfNet == nil && rt.ActiveBinEpoch == adj.Epoch {
		log.Printf("uop_adjustment: bin %d at node %s epoch %d is a lifecycle announcement of the generation "+
			"this slot already holds — the act was applied from its reply; keeping the count", adj.BinID, adj.CoreNodeName, adj.Epoch)
		return
	}

	// Take the epoch with the count: the message says the bin holds N and has
	// started a new life, and a stale stamp makes Core discard every delta
	// after. The guard above established this bin is the one bound. The store
	// moves the stamp forward only (epochAssign), so an older Core's 0, or a
	// message out of order, leaves the newer stamp and still lands the count.
	// PIN: TestUOPAdjustment_CountCorrectionTakesTheEpochToo, TestUOPAdjustment_OlderCoreKeepsItsEpoch
	if e.deltaSink() == nil {
		return
	}
	landed, err := e.writeCoreCount(node, rt, adj)
	if err != nil {
		log.Printf("uop_adjustment: write remaining_uop=%d epoch=%d for node %s: %v", adj.NewRemaining, adj.Epoch, adj.CoreNodeName, err)
		return
	}
	if !landed {
		return
	}
	e.recordDeclaredPart(node, adj)

	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
		ProcessNodeID: node.ID,
		CoreNodeName:  adj.CoreNodeName,
		BinID:         adj.BinID,
		NewRemaining:  adj.NewRemaining,
		Actor:         adj.Actor,
	}})
}

// uopAdjustmentSeat is the seat an adjustment names (by its node name) and the
// seat's runtime row; rt is nil, logged, when this Edge has no such seat or
// row. Two reads.
func (e *Engine) uopAdjustmentSeat(adj protocol.UOPAdjustment) (node *processes.Node, rt *processes.RuntimeState) {
	node, err := e.db.GetProcessNodeByCoreNodeName(adj.CoreNodeName)
	if err != nil || node == nil {
		log.Printf("uop_adjustment: process node %q not found: %v", adj.CoreNodeName, err)
		return nil, nil
	}
	rt, err = e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		log.Printf("uop_adjustment: runtime for node %s (id=%d) not found: %v", adj.CoreNodeName, node.ID, err)
		return node, nil
	}
	return node, rt
}

// bindStagedByCount is the count's staged bind (U2): the cart at the person's
// number, the seat's pile dropped by edge:recount and the stop lifted, in the
// bind's transaction (bindEndingHold), under the count lock. The seat as the
// handler read it stands in for a read under the lock only when it shows
// nothing to end. The bind lands only on a seat still
// empty, and not for the bin that left at the count's stamp or a newer one
// (processes.BindEmptySlotUnlessDeparted). A refusal is logged with no read,
// so it names both causes: the late correction's budget has no statement for
// a read (TestEmptySlotGuard_CostsNoStatement). Reports whether it bound.
// PIN: TestUOPAdjustment_AStagedBindDisplacesNoCart, TestEmptySlotBind_RefusesADepartedCarriersOldStamp
func (e *Engine) bindStagedByCount(node *processes.Node, rt *processes.RuntimeState, adj protocol.UOPAdjustment) (bool, error) {
	seat := rt
	if rt.PendingUOPDelta != 0 || rt.HoldStopped {
		seat = nil
	}
	e.countMu.Lock()
	bound, err := e.bindEndingHold(node, seat, &adj.BinID, holdDropByRecount, holdDropByRecount, false, func(ex processes.DBTX) (bool, error) {
		return e.deltaSink().BindStagedUnlessDeparted(ex, node.ID, rt.ActiveClaimID, adj.BinID, adj.Epoch, adj.NewRemaining, adj.Actor)
	})
	e.countMu.Unlock()
	if err == nil && !bound {
		log.Printf("uop_adjustment: bin %d at epoch %d not bound at node %s — the seat read empty has bound a cart "+
			"since, or the bin left it at this epoch or a newer one (a late correction or a copy); nothing written", adj.BinID, adj.Epoch, adj.CoreNodeName)
	}
	return bound, err
}

// releasedWord is Core's Released for adj.BinID at its node (a hand move, a
// retire, a stale record another cart's landing evicted), one transaction
// under countMu (inWord): the seat's closed cart ends (closedCartLeft), or its
// open cart leaves with its count and its departure recorded (leaveSeat),
// unless the seat was bound at a newer placement stamp (adj.PlacedSeq; 0, from
// an older Core, clears as before), and the move's stamp is told to every seat
// at the node, a seat holding another cart included (tellSeats). A seat
// holding another bin, or none, keeps it: never evict the bin physically
// present. A seat with nothing to end and no stamp to tell costs no lock.
// PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain, TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves
// PIN: TestToldStamp_APickupAndARetireOfAnotherCartMoveIt, TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing
func (e *Engine) releasedWord(adj protocol.UOPAdjustment) {
	node, rt := e.uopAdjustmentSeat(adj)
	open := rt != nil && rt.ActiveBinID != nil && *rt.ActiveBinID == adj.BinID
	closed := holdsClosed(rt, adj.BinID)
	if rt != nil && !open && !closed {
		log.Printf("uop_adjustment: bin %d not active at node %s (active_bin_id=%v) — bound elsewhere, ignoring",
			adj.BinID, adj.CoreNodeName, rt.ActiveBinID)
	}
	if !open && !closed && adj.PlacedSeq <= 0 {
		return
	}
	left := false
	e.countMu.Lock()
	err := e.inWord(stationlog.WordRetire, func() error {
		switch {
		case closed:
			e.closedCartLeft(node.ID, adj.CoreNodeName, "Released's end of a closed cart", stationlog.WordRetire, rt, adj.BinID, adj.PlacedSeq)
		case open:
			var err error
			if left, err = e.leaveSeat(node.ID, adj.CoreNodeName, "a named cart's leave",
				processes.Leave{BinID: &adj.BinID, EndedSeq: adj.PlacedSeq, By: stationlog.WordRetire}); err != nil {
				return err
			}
		}
		e.tellSeats(adj.CoreNodeName, adj.PlacedSeq, stationlog.WordRetire, adj.BinID)
		return nil
	})
	e.countMu.Unlock()
	if err != nil {
		log.Printf("uop_adjustment: release active bin %d from node %s: %v", adj.BinID, adj.CoreNodeName, err)
		return
	}
	if !left {
		return // a closed cart's end, or leaveSeat logged which cart the seat holds
	}
	log.Printf("uop_adjustment: released bin %d from node %s (moved in Core), tile blanked", adj.BinID, adj.CoreNodeName)
	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
		ProcessNodeID: node.ID,
		CoreNodeName:  adj.CoreNodeName,
		BinID:         adj.BinID,
		NewRemaining:  0,
		Actor:         adj.Actor,
	}})
}

// writeCoreCount writes Core's count and stamp for adj.BinID, the carrier
// Core named, only while it is bound here; it binds nothing (CountFromCore).
// A PERSON'S COUNT WINS (D5): a person's count clears the seat's hold in the
// count's own write (writeCountClearingHold); Core's lifecycle announcements
// never touch it. Under the count lock. landed is false when the seat no
// longer holds the carrier: nothing is written, and the refusal is logged.
// PIN: TestUOPAdjustment_CoresCountBindsNothing
func (e *Engine) writeCoreCount(node *processes.Node, rt *processes.RuntimeState, adj protocol.UOPAdjustment) (bool, error) {
	e.countMu.Lock()
	landed, err := e.writeCountClearingHold(node, !protocol.IsLifecycleActor(adj.Actor), func(ex processes.DBTX) (bool, error) {
		return e.deltaSink().CountFromCore(ex, node.ID, rt.ActiveClaimID, adj.BinID, adj.Epoch, adj.NewRemaining, adj.Actor,
			stationlog.Ref{})
	})
	e.countMu.Unlock()
	if err == nil && !landed {
		e.logRefusedCartWrite("Core's count", node.ID, adj.CoreNodeName, fmt.Sprintf("bin %d", adj.BinID), "")
	}
	return landed, err
}

// recordDeclaredPart records what a person's load or clear says the carrier
// bound here now holds (UOPAdjustment.PayloadKnown), once its count has landed
// at the seat, at its declaration's row or as stated (a person's reset too
// when the slot already holds the generation it starts: an epoch refresh
// overtook the declaration). The line's counts carry that part from here, or
// Core refuses every count of a restamped carrier as a payload mismatch for
// the rest of its stay. A count names nothing. Cost: one statement, on a
// declaration that names a part.
// PIN: TestScenario_CountDecl_ALatePersonsLoadRecordsItsPart (integration).
func (e *Engine) recordDeclaredPart(node *processes.Node, adj protocol.UOPAdjustment) {
	if !adj.PayloadKnown {
		return
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(adj.PayloadCode)), domain.CarrierFromOperator)
}
