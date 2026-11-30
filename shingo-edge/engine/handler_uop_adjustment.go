package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// HandleUOPAdjustment processes a count Core has set for a carrier (a count from
// the bins page or the line, a load, a clear, a lifecycle announcement): it is
// written to the runtime cache and EventUOPAdjusted refreshes the operator
// screen. A count Core fenced for this station, on the carrier bound here at the
// same generation, is rebased by the windows flushed since Core counted
// (fencedCount); any other is written as is. adj.Released (an admin Move) clears
// the node's active_bin_id and blanks its count, unless the seat was bound at a
// newer placement stamp (adj.PlacedSeq). A person's count at a node with no bin
// bound binds the carrier (its pile dropped); one naming a bin another occupies
// is rejected. A bound key binds nothing: a landing binds a carrier Core placed.
// PIN: TestFloorWire_AV019CoresBoundIsACountHere, TestHandleUOPAdjustment_StagedUnboundBinBindsOnCorrection, TestHandleUOPAdjustment_CorrectionForBinBoundElsewhereRejected
func (e *Engine) HandleUOPAdjustment(adj protocol.UOPAdjustment) {
	node, err := e.db.GetProcessNodeByCoreNodeName(adj.CoreNodeName)
	if err != nil || node == nil {
		log.Printf("uop_adjustment: process node %q not found: %v", adj.CoreNodeName, err)
		return
	}

	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || rt == nil {
		log.Printf("uop_adjustment: runtime for node %s (id=%d) not found: %v", adj.CoreNodeName, node.ID, err)
		return
	}

	if rt.ActiveBinID == nil && !adj.Released && protocol.IsLifecycleActor(adj.Actor) {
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

	if rt.ActiveBinID == nil && !adj.Released {
		// A person's count at a node with no bin bound: the carrier is staged
		// here and was never bound, so bind it with the count and epoch and
		// its ticks resume. The bind is refused in its own WHERE for the bin
		// that left this slot at an older stamp, and it drops a held pile
		// (bindEndingHold): the person's number is the record.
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
			log.Printf("uop_adjustment: bin %d at epoch %d left node %s at a newer epoch — a late correction, "+
				"not rebinding a carrier that has left", adj.BinID, adj.Epoch, adj.CoreNodeName)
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

	if rt.ActiveBinID == nil || *rt.ActiveBinID != adj.BinID {
		// A different bin is bound here (or nothing is, on a Released path) — the
		// correction is for a bin bound somewhere else. Keep rejecting: never evict
		// or overwrite the bin physically present at this node.
		log.Printf("uop_adjustment: bin %d not active at node %s (active_bin_id=%v) — bound elsewhere, ignoring",
			adj.BinID, adj.CoreNodeName, rt.ActiveBinID)
		return
	}

	if adj.Released {
		// Core moved this bin off the node (admin Move): the carrier left, so
		// carrierLeftIfBound clears the pointer, zeroes the count and records
		// the departure, under countMu and only while this bin is bound. A seat
		// bound at a newer placement stamp (PlacedSeq) is left as it stands; 0,
		// from an older Core, clears as before.
		// PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain
		left, err := e.carrierLeftIfBound(node.ID, adj.CoreNodeName, adj.BinID, adj.PlacedSeq)
		if err != nil {
			log.Printf("uop_adjustment: release active bin %d from node %s: %v", adj.BinID, adj.CoreNodeName, err)
			return
		}
		if !left {
			log.Printf("uop_adjustment: bin %d was no longer bound at node %s when its release was applied — the seat is left as it stands",
				adj.BinID, adj.CoreNodeName)
			return
		}
		log.Printf("uop_adjustment: released bin %d from node %s (moved in Core), tile blanked", adj.BinID, adj.CoreNodeName)
		e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
			ProcessNodeID: node.ID,
			CoreNodeName:  adj.CoreNodeName,
			BinID:         adj.BinID,
			NewRemaining:  0,
			Actor:         adj.Actor,
		}})
		return
	}

	// The record-count fence. Handled means the count was rebased, or refused
	// as older than the one the slot holds; either way the absolute write
	// below must not run.
	if handled, applied, remaining := e.fencedCount(node.ID, rt, adj); handled {
		if applied {
			e.recordDeclaredPart(node, adj)
			e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
				ProcessNodeID: node.ID,
				CoreNodeName:  adj.CoreNodeName,
				BinID:         adj.BinID,
				NewRemaining:  remaining,
				Actor:         adj.Actor,
			}})
		}
		return
	}

	// A person's act is applied once. A LOAD or CLEAR here writes Core's reply
	// first; Core's later lifecycle announcement of the same act is fenced (and
	// rebased above) by a current Core. An older Core's unfenced announcement
	// naming the generation this slot already holds for this carrier is news
	// already taken, so it is ignored; a person's count never is.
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
	if err := e.writeCoreCount(node, rt, adj); err != nil {
		log.Printf("uop_adjustment: write remaining_uop=%d epoch=%d for node %s: %v", adj.NewRemaining, adj.Epoch, adj.CoreNodeName, err)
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

// bindStagedByCount is the count's staged bind (U2): the cart at the person's
// number, the seat's pile dropped by edge:recount, the stretch ended and the
// stop lifted, in the bind's transaction (bindEndingHold), under the count
// lock. The seat as the handler read it stands in for a read under the lock
// only when it shows nothing to end. Reports whether the cart bound.
func (e *Engine) bindStagedByCount(node *processes.Node, rt *processes.RuntimeState, adj protocol.UOPAdjustment) (bool, error) {
	seat := rt
	if rt.PendingUOPDelta != 0 || rt.HoldStopped {
		seat = nil
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.bindEndingHold(node, seat, &adj.BinID, holdDropByRecount, holdDropByRecount, false, func(ex processes.DBTX) (bool, error) {
		return e.deltaSink().BindStagedUnlessDeparted(ex, node.ID, rt.ActiveClaimID, adj.BinID, adj.Epoch, adj.NewRemaining)
	})
}

// writeCoreCount writes Core's count and stamp for the carrier bound here
// (BindFromCore). A PERSON'S COUNT WINS (D5): a person's count clears the
// seat's hold in the count's own write (writeCountClearingHold); Core's
// lifecycle announcements never touch it. Under the count lock, as every seat
// write.
func (e *Engine) writeCoreCount(node *processes.Node, rt *processes.RuntimeState, adj protocol.UOPAdjustment) error {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	_, err := e.writeCountClearingHold(node, !protocol.IsLifecycleActor(adj.Actor), func(ex processes.DBTX) (bool, error) {
		return true, e.deltaSink().BindFromCore(ex, node.ID, rt.ActiveClaimID, rt.ActiveBinID, adj.Epoch, adj.NewRemaining)
	})
	return err
}

// recordDeclaredPart records what a person's load or clear says the carrier
// bound here now holds (UOPAdjustment.PayloadKnown), once its count has landed
// at the seat, through either arm that lands one: the as-is write, or the
// fence, which takes a person's reset when the slot already holds the
// generation it starts (an epoch refresh overtook the declaration). The
// line's counts carry that part from here, or Core refuses every count of a
// restamped carrier as a payload mismatch for the rest of its stay. A
// count names nothing. Cost: one statement, on a declaration that names a part.
// PIN: TestScenario_CountDecl_ALatePersonsLoadRecordsItsPart (integration).
func (e *Engine) recordDeclaredPart(node *processes.Node, adj protocol.UOPAdjustment) {
	if !adj.PayloadKnown {
		return
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName,
		domain.KnownCarrier(domain.LinesidePayloadCode(adj.PayloadCode)), domain.CarrierFromOperator)
}
