// handler_bin_landed.go — the landing. Core announces that a carrier came to
// rest at a node on transit.bin_landed, an outbox row in the transaction that
// moved it (shingo-core service.BinService.announceLanding), addressed to the
// station whose processes claim the node, or to the order's. It is the Edge's
// one door for binding a carrier Core placed: order.delivered closes the order
// and binds nothing, and an adjustment is not a landing.
// PIN: TestH5_ADeliveredFromALandingCoreBindsNothing, TestPinH5_LandingThenDeliveredKeepsTheTicks

package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// HandleBinLanded binds the carrier a landing names at the node it names, when
// that node is one of this Edge's process nodes; a shared window resolves as
// processes.GetNodeByCoreNodeNameForOrder rules. The bind's refusals are its
// WHERE (processes.BindLanding): a landing not newer than the seat's last
// placement binds nothing, and the bin already bound at an equal or newer
// generation keeps its count. The seat records the cart's part: the part the
// landing's order delivered there (orderedPart), else Core's for the bin, which
// stands over the order's as the bin's record, else the active claim's,
// assumed (recordBoundCarrier). The seat's hold replays onto a cart an order of
// this Edge's placed there (strangerBy); a bind of any other carrier drops it.
// PIN: TestLanding_BindsAtTheProcessWhoseOrderItIs, TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier, TestPinH4_RedeliveredLandingKeepsTheTicks, TestLanding_RecordsWhatTheDoorwayKnows, TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered
func (e *Engine) HandleBinLanded(l protocol.BinLanded) {
	node, err := e.db.GetProcessNodeByCoreNodeNameForOrder(l.CoreNodeName, l.OrderUUID)
	if err != nil || node == nil {
		// Not a seat of this station's: a landing is addressed to the station
		// whose processes claim the node, or the order's station, which may
		// not bind there (a staging node, a market). Nothing to bind.
		e.debugFn("bin_landed: %s is not a process node here — nothing to bind (bin %d)", l.CoreNodeName, l.BinID)
		return
	}
	seq := l.PlacedSeq
	order := e.landingOrder(l.OrderUUID)
	carrier, src := domain.UnknownCarrier(), domain.CarrierFromLanding
	switch part := orderedPart(order, l); {
	case part != "" && (!l.PayloadKnown || l.PayloadCode == part):
		carrier, src = domain.KnownCarrier(domain.LinesidePayloadCode(part)), domain.CarrierFromDelivery
	case l.PayloadKnown:
		carrier = domain.KnownCarrier(domain.LinesidePayloadCode(l.PayloadCode))
	}
	e.landCarrier(node, processes.LandingBind{
		BinID: l.BinID, Epoch: l.Epoch, Count: l.Count, PlacedSeq: &seq,
	}, carrier, src, "landing "+l.OrderUUID, e.strangerBy(order, l.CoreNodeName))
}

// landingOrder is the order a landing names, when this Edge holds it; nil for
// none, an order this Edge does not have, or one it cannot read.
func (e *Engine) landingOrder(orderUUID string) *orders.Order {
	if orderUUID == "" {
		return nil
	}
	o, err := e.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return nil
	}
	return o
}

// orderedPart is the part the landing's order delivered to the node it
// landed at; "" when the landing names no order, the order is not this
// Edge's, it delivers elsewhere (the evacuation leg of a swap) or it brought
// an empty.
func orderedPart(o *orders.Order, l protocol.BinLanded) string {
	if o == nil || o.RetrieveEmpty || o.DeliveryNode != l.CoreNodeName {
		return ""
	}
	return o.PayloadCode
}

// strangerBy answers whose cart a bind at coreNode by order o is: "" when it
// is ours (an order this Edge holds, authored or projected, which places a bin
// at the node: orderPlacesBinAtAny, which fails closed to ours on steps it
// cannot read), else the actor a dropped hold's row names (holdDropByLanding).
// It is not orderedPart's question: a swap's supply leg brings an empty, for
// which orderedPart answers "" and strangerBy answers ours.
func (e *Engine) strangerBy(o *orders.Order, coreNode string) string {
	if o != nil && e.orderPlacesBinAtAny(o, []string{coreNode}) {
		return ""
	}
	return holdDropByLanding
}

// The actors a hold_dropped row names for a bind that ends a hold.
const (
	holdDropByLanding    = "edge:landing"
	holdDropByManualLoad = "edge:manual-load"
)

// bindEndingHold runs a bind at the seat with what it ends, in the bind's own
// transaction (writeSeatWithDrops; none when it ends nothing). Caller holds
// countMu. bind is the bind statement on ex for binID (nil: none) and reports
// whether it landed; one that does not land writes nothing, and a re-landing
// of the bin already bound ends nothing:
//
//   - a bind of another carrier than the one bound, by a stranger (by names
//     the actor; "" for a cart an order of this Edge's delivered), drops the
//     seat's standing hold (processes.DropSeatHold) with one hold_dropped
//     (no_carrier) row naming by;
//   - any bind of another carrier ends the no-cart stretch, its rows naming
//     stretchBy, in the same transaction;
//   - with liftStop, a stopped seat's stop is lifted in the same transaction
//     (a hand load, whatever cart it names, and a person's staged bind). A
//     landing passes false: its statement lifts the stop for another cart and
//     keeps it for a re-landing of the cart bound.
//
// seat is the caller's read just before the lock, or nil to read it here
// under the lock; a caller passes its read when it shows no pile and no stop,
// so a pile's quantity is the seat's.
// PIN: TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered
func (e *Engine) bindEndingHold(node *processes.Node, seat *processes.RuntimeState, binID *int64, by, stretchBy string,
	liftStop bool, bind func(processes.DBTX) (bool, error)) (bool, error) {
	rt := seat
	if rt == nil {
		var err error
		if rt, err = e.db.GetProcessNodeRuntime(node.ID); err != nil {
			rt = nil
		}
	}
	another := rt == nil || rt.ActiveBinID == nil || binID == nil || *rt.ActiveBinID != *binID
	var rows, noBin []protocol.HoldDropped
	var pile int64
	if another && by != "" && rt != nil && rt.PendingUOPDelta != 0 {
		pile = rt.PendingUOPDelta
		rows = append(rows, protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: pile,
			Reason: protocol.HoldDropNoCarrier, CalledBy: by})
	}
	if another {
		noBin = e.noBinRows(node.ID)
		for i := range noBin {
			noBin[i].CalledBy = stretchBy
		}
	}
	lift := liftStop && rt != nil && rt.HoldStopped
	ok, err := e.writeEndingHold(node, append(rows, noBin...), lift, func(ex processes.DBTX) (bool, error) {
		if ok, err := bind(ex); err != nil || !ok || pile == 0 {
			return ok, err
		}
		return processes.DropSeatHold(ex, node.ID, pile)
	})
	if err == nil && ok {
		e.endNoBinEpisode(node.ID, noBin)
		if pile != 0 {
			e.endUnheldEpisode(node.ID)
		}
	}
	return ok, err
}

// landCarrier is the landing verb's engine half: the bind (uop.Mutator.Land,
// whose refusals are its WHERE), then, when it landed, the relight of a dark
// sequential pair (lightDarkSequentialPair, on a seat the bind left dark), the
// identity through the lineside doorway (src, or assumed where the bind could
// not say: recordBoundCarrier) and the placement's settle. The settle is
// load-bearing: a bind is the record that a bin is on the cell, which a leg
// that has left the cell's nodes waits on, and whichever of the pickup and the
// placement lands second completes the departure (leg_departure.go). by is
// strangerBy's answer for the cart (bindEndingHold). Its caller is
// HandleBinLanded, with a placement stamp. Reports whether it landed.
func (e *Engine) landCarrier(node *processes.Node, l processes.LandingBind, carrier domain.LinesideCarrier,
	src domain.CarrierSource, why, by string) bool {
	sink := e.deltaSink()
	if sink == nil {
		return false
	}
	// A never-active seat may have no runtime row yet.
	if _, err := e.db.EnsureProcessNodeRuntime(node.ID); err != nil {
		log.Printf("bin_landed: bind bin %d — ensure runtime for node %s: %v", l.BinID, node.CoreNodeName, err)
		return false
	}
	// Under countMu, as every write of a seat's count: a tick that read the
	// seat before the bind is refused by its own WHERE and re-applied to the
	// carrier that landed (applyHoldAndReplay).
	e.countMu.Lock()
	var activePull bool
	landed, err := e.bindEndingHold(node, nil, &l.BinID, by, holdDropByLanding, false, func(ex processes.DBTX) (bool, error) {
		landed, ap, err := sink.Land(ex, node.ID, l)
		activePull = ap
		return landed, err
	})
	if landed && !activePull {
		e.lightDarkSequentialPair(node)
	}
	e.countMu.Unlock()
	if err != nil {
		log.Printf("bin_landed: bind bin %d at %s (%s): %v", l.BinID, node.CoreNodeName, why, err)
		return false
	}
	if !landed {
		log.Printf("bin_landed: bin %d at %s epoch %d (%s) refused by the seat — a landing not newer than the "+
			"one it holds, a carrier that has left, or an unstamped bind onto a different carrier; nothing written",
			l.BinID, node.CoreNodeName, l.Epoch, why)
		return false
	}
	e.recordBoundCarrier(node, carrier, src)
	// Debug, not info: the landing itself is the record, so the Pi's log
	// carries no line per carrier per seat. Refusals stay at info.
	e.debugFn("bin_landed: bound bin %d at %s (count=%d epoch=%d, %s)", l.BinID, node.CoreNodeName, l.Count, l.Epoch, why)
	e.settleCellPlacement(node.ID)
	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
		ProcessNodeID: node.ID,
		CoreNodeName:  node.CoreNodeName,
		BinID:         l.BinID,
		NewRemaining:  l.Count,
		Actor:         protocol.ActorCoreLifecycle,
	}})
	return true
}

// lightDarkSequentialPair puts the line on the position a carrier just landed
// on when it is one of a sequential pair with both positions dark, the state a
// tooling evacuate leaves (clearActivePullForEvacuate) and no release can,
// since the flip moves the line only from a side that is pulling. The landed
// side takes the line through the pair's one writer (writePullSide); its
// partner stays dark until a release flips the line to it. A pair with either
// side lit is left as it is, and a press-index pair, whose bit is not read
// (isInactivePairedNode), is not lit. It costs nothing on a seat the bind left
// lit; on a dark one, the claim, the partner and its runtime row, and the
// write when both are dark. Caller holds countMu, as the tick reading the bit.
// PIN: TestSequential_ADarkPairLightsTheSideTheNextCarrierLandsOn, TestSequential_ALandingOnALitPairChangesNothing
func (e *Engine) lightDarkSequentialPair(node *processes.Node) {
	claim := e.claimAtNode(node)
	if claim.ABPartner() == "" {
		return
	}
	partner, err := e.pairedNodeOf(node)
	if err != nil {
		log.Printf("bin_landed: node %s landed dark on a sequential pair, and its partner cannot be read: %v",
			node.CoreNodeName, err)
		return
	}
	prt, err := e.db.GetProcessNodeRuntime(partner.ID)
	if err != nil || prt == nil || prt.ActivePull {
		return
	}
	if err := e.writePullSide(node.ID, partner.ID); err != nil {
		return
	}
	log.Printf("bin_landed: sequential pair %s/%s was dark on both sides; the line is on %s, where a carrier landed",
		node.CoreNodeName, partner.CoreNodeName, node.CoreNodeName)
}
