package engine

import (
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
	if node, rt := e.uopAdjustmentSeat(adj); rt != nil && e.deltaSink() != nil {
		e.takeCount(node, rt, adj)
	}
}

// takeCount writes adj to the seat, read as rt, while it holds adj.BinID, or, a
// person's, while it holds no cart: the bin is staged there and was never bound, so
// it is bound with the count and its ticks resume (processes.OntoEmpty). A person's
// count is the record: it drops the seat's pile and lifts its stop (byRecount), and
// one that is a load or a clear records the part. A read that shows neither stands in
// for one under the lock at a bind, whose late correction costs no statement more.
// PIN: TestUOPAdjustment_CoresCountBindsNothing, TestUOPAdjustment_AStagedBindDisplacesNoCart
// PIN: TestRecount_APersonsCountBindsOverAPile, TestEmptySlotGuard_CostsNoStatement
func (e *Engine) takeCount(node *processes.Node, rt *processes.RuntimeState, adj protocol.UOPAdjustment) {
	person, empty := !protocol.IsLifecycleActor(adj.Actor), rt.ActiveBinID == nil
	c := coreCount{node: node, writer: "Core's count", CoreCount: processes.CoreCount{Seat: processes.CarrierOf(rt),
		Claim: rt.ActiveClaimID, Bin: adj.BinID, Epoch: adj.Epoch, Count: adj.NewRemaining,
		At: stationlog.Ref{Era: adj.LogEra, ID: adj.LogID}, By: adj.Actor}}
	if person {
		c.ends = byRecount
	}
	switch atRow := c.At != (stationlog.Ref{}); {
	case empty && !person:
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
	case empty:
		c.Onto, c.writer, c.ends = processes.OntoEmpty, "", holdEnd{by: holdDropByRecount}
		if rt.PendingUOPDelta == 0 && !rt.HoldStopped {
			c.seat = rt
		}
	case *rt.ActiveBinID != adj.BinID:
		// A different bin is bound here: the correction is for a bin bound
		// somewhere else. Keep rejecting: never evict or overwrite the bin
		// physically present at this node.
		log.Printf("uop_adjustment: bin %d not active at node %s (active_bin_id=%v) — bound elsewhere, ignoring",
			adj.BinID, adj.CoreNodeName, rt.ActiveBinID)
		return
	case atRow && adj.Epoch != 0 && adj.Epoch < rt.ActiveBinEpoch:
		// A LOAD over a partial announces the zero of the load it ends too, and
		// its answer may have brought the seat to the one after.
		log.Printf("uop_adjustment: bin %d at node %s: a count of load %d, and the seat holds load %d; keeping the count",
			adj.BinID, adj.CoreNodeName, adj.Epoch, rt.ActiveBinEpoch)
		return
	case !atRow && !person && adj.AsOfNet == nil && rt.ActiveBinEpoch == adj.Epoch:
		// A person's act is applied once. A LOAD or CLEAR here is taken from Core's
		// reply or a current Core's announcement of it (naming its row, or fenced),
		// whichever comes first. An older Core's unfenced one naming the generation
		// this slot holds for this carrier is news already taken; a person's never is.
		// PIN: TestPinF7_LocalClearThenTickThenUnfencedEchoKeepsTheTick, TestScenario_CountDecl_CoresEchoOfTheStationsLoadKeepsItsTicks
		log.Printf("uop_adjustment: bin %d at node %s epoch %d is a lifecycle announcement of the generation "+
			"this slot already holds — the act was applied from its reply; keeping the count", adj.BinID, adj.CoreNodeName, adj.Epoch)
		return
	}

	// The count goes with its epoch: the message says the bin holds N and has
	// started a new life, and a stale stamp makes Core discard every delta after.
	// PIN: TestUOPAdjustment_CountCorrectionTakesTheEpochToo, TestUOPAdjustment_OlderCoreKeepsItsEpoch
	landed, remaining, err := e.countAtRow(c)
	switch {
	case !landed && err == nil && empty:
		log.Printf("uop_adjustment: bin %d at epoch %d not bound at node %s — the seat read empty has bound a cart "+
			"since, or the bin left it at this epoch or a newer one (a late correction or a copy); nothing written", adj.BinID, adj.Epoch, adj.CoreNodeName)
		return
	case !landed:
		return // countAtRow said why
	case empty:
		// A count binds a carrier whose payload its envelope does not carry, so the
		// bind's doorway records the part the position's active claim names, assumed
		// (recordBoundCarrier). A person's load or clear names it.
		log.Printf("uop_adjustment: bound staged bin %d to node %s via count correction (remaining=%d epoch=%d)",
			adj.BinID, adj.CoreNodeName, remaining, adj.Epoch)
		carrier, src := domain.UnknownCarrier(), domain.CarrierFromDelivery
		if adj.PayloadKnown {
			carrier, src = domain.KnownCarrier(domain.LinesidePayloadCode(adj.PayloadCode)), domain.CarrierFromOperator
		}
		e.recordBoundCarrier(node, carrier, src)
	default:
		e.recordDeclaredPart(node, adj)
	}
	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{ProcessNodeID: node.ID,
		CoreNodeName: adj.CoreNodeName, BinID: adj.BinID, NewRemaining: remaining, Actor: adj.Actor}})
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
	var err error
	underCount(e, func() {
		err = e.inWord(stationlog.WordRetire, func() error {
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
	})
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
