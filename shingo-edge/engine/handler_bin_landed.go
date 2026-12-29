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
	"shingoedge/store/stationlog"
)

// HandleBinLanded binds the carrier a landing names at the node it names, when
// that node is one of this Edge's process nodes; a shared window resolves as
// processes.GetNodeByCoreNodeNameForOrder rules. The bind's refusals are its
// WHERE (processes.BindLanding). The seat records the cart's part: the part the
// landing's order delivered there (orderedPart), else Core's for the bin, which
// stands over the order's as the bin's record, else the active claim's,
// assumed (recordBoundCarrier). The seat's hold replays onto a cart an order of
// this Edge's placed there, as the landing names it (strangerBy); a bind of
// any other carrier drops it. A seat repair's landing (l.Repair) is
// landRepair's.
// PIN: TestLanding_BindsAtTheProcessWhoseOrderItIs, TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier, TestPinH4_RedeliveredLandingKeepsTheTicks, TestLanding_RecordsWhatTheDoorwayKnows, TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered
func (e *Engine) HandleBinLanded(l protocol.BinLanded) {
	if l.Repair != nil {
		e.landRepair(l)
		return
	}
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
	by := stationlog.WordLanding
	if l.OrderUUID != "" {
		by += " " + l.OrderUUID
	}
	e.landCarrier(node, processes.LandingBind{
		BinID: l.BinID, Epoch: l.Epoch, Count: l.Count, PlacedSeq: &seq, By: by,
	}, carrier, src, by, e.strangerBy(order, l.CoreNodeName))
}

// landRepair binds a seat repair's landing (BinLanded.Repair, no order, and
// the stamp of the placement that put the cart there, 0 for none) at the seat
// whose held seat repair saw what it echoes (heldSeatRepair), only while that
// seat still holds what it saw, onto a stamp not above the landing's, and
// writes that stamp when it carries one (processes.LandingBind.Repair): a
// move Core stamped after the placement still outranks it. The part is Core's,
// unknown when Core does not know it. The cart is ours when an order of ours
// delivered it (repairsDelivery), keeping the seat's pile, else a stranger's
// (strangerBy), whose bind over another carrier drops it (bindEndingHold). A
// repair for an ask this Edge does not hold binds nothing.
// PIN: TestRepairLanding_NeverOutranksAMove, TestRepairLanding_BindsOnlyOverWhatTheAskSaw
// PIN: TestRepairLanding_ASeatEmptiedByALoadNamingNoCartIsReboundToTheSameCart
// PIN: TestRepairLanding_TheCartOurOrderDeliveredKeepsThePile
// PIN: TestRepairLanding_AnAskNamingNoOrderCarriesOnlyTheSeatsLatestDelivery
func (e *Engine) landRepair(l protocol.BinLanded) {
	seat := e.heldSeatRepair(l.CoreNodeName, *l.Repair)
	if seat == nil {
		log.Printf("bin_landed: a seat repair of bin %d at %s for an ask this Edge does not hold; nothing written",
			l.BinID, l.CoreNodeName)
		return
	}
	node, err := e.db.GetProcessNode(seat.nodeID)
	if err != nil || node == nil {
		log.Printf("bin_landed: a seat repair of bin %d at %s: read its seat: %v", l.BinID, l.CoreNodeName, err)
		return
	}
	carrier := domain.UnknownCarrier()
	if l.PayloadKnown {
		carrier = domain.KnownCarrier(domain.LinesidePayloadCode(l.PayloadCode))
	}
	saw := *l.Repair
	bind := processes.LandingBind{BinID: l.BinID, Epoch: l.Epoch, Count: l.Count, Repair: &saw, By: stationlog.WordRepair}
	if l.PlacedSeq != 0 {
		seq := l.PlacedSeq
		bind.PlacedSeq = &seq
	}
	e.landCarrier(node, bind, carrier, domain.CarrierFromLanding, "seat repair",
		e.strangerBy(e.repairsDelivery(seat, l.BinID), l.CoreNodeName))
}

// repairsDelivery is the order whose delivery a seat repair's landing of
// binID completes, nil for none. An ask that names an order (seatAsk.order,
// the delivered door's): that order, when the cart Core lands is the one it
// delivered and this Edge holds it. An ask that names none (the compare,
// reconcile and correction doors): the seat's latest delivery, when it brought
// binID and nothing has acted at the node since (latestDeliveryOf).
func (e *Engine) repairsDelivery(seat *seatAsk, binID int64) *orders.Order {
	if seat.order != "" {
		if seat.core != binID {
			return nil
		}
		return e.landingOrder(seat.order)
	}
	return e.latestDeliveryOf(seat.nodeID, seat.node, binID)
}

// latestDeliveryOf is the order of seat nodeID's that last delivered binID to
// coreNode (store LastDeliveryOfBin, placing at coreNode), when no order of the
// seat's acted at coreNode after it: none delivered there (its first row into
// delivered or confirmed is later) and none that takes a bin from there first
// moved (in_transit, staged, delivered or confirmed) later. nil otherwise, so a
// cart delivered here once and gone since is never ours, and nil when a read
// fails: the cart is then a stranger's, as before. Two statements, and one
// order read for the delivery and each order that moved since.
// PIN: TestRepairLanding_AnAskNamingNoOrderCarriesOnlyTheSeatsLatestDelivery
func (e *Engine) latestDeliveryOf(nodeID int64, coreNode string, binID int64) *orders.Order {
	orderID, at, found, err := e.db.LastDeliveryOfBin(nodeID, binID)
	if err != nil || !found {
		if err != nil {
			log.Printf("bin_landed: a seat repair of bin %d at %s: %v; the cart is a stranger's", binID, coreNode, err)
		}
		return nil
	}
	o, err := e.db.GetOrder(orderID)
	if err != nil || o == nil || !e.orderPlacesBinAtAny(o, []string{coreNode}) {
		return nil
	}
	since, err := e.db.OrdersMovedSince(nodeID, at, orderID)
	if err != nil {
		log.Printf("bin_landed: a seat repair of bin %d at %s: %v; the cart is a stranger's", binID, coreNode, err)
		return nil
	}
	for _, m := range since {
		later, err := e.db.GetOrder(m.OrderID)
		if err != nil || later == nil {
			return nil
		}
		if (m.Done > at && e.orderPlacesBinAtAny(later, []string{coreNode})) ||
			(m.Moved > at && e.orderTakesBinFrom(later, coreNode)) {
			return nil
		}
	}
	return o
}

// orderTakesBinFrom reports whether order o picks a bin up at coreNode: a
// complex order by a pickup step there (true when its steps cannot be read: it
// cannot be shown not to), a move by its source node, any other type never.
func (e *Engine) orderTakesBinFrom(o *orders.Order, coreNode string) bool {
	switch o.OrderType {
	case protocol.OrderTypeComplex:
		steps, err := e.storedStepsOf(o.ID)
		if err != nil {
			return true
		}
		for _, s := range steps {
			if s.Action == protocol.ActionPickup && s.Node == coreNode {
				return true
			}
		}
		return false
	case protocol.OrderTypeMove:
		return o.SourceNode == coreNode
	}
	return false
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

// strangerBy answers whose cart a bind at coreNode by order o (the landing's
// own, or the delivery a seat repair completes: repairsDelivery) is: "" when
// it is ours (an order this Edge holds, authored or
// projected, which places a bin at the node: orderPlacesBinAtAny, which fails
// closed to ours on steps it cannot read), else the actor a dropped hold's row
// names (holdDropByLanding). It is not orderedPart's question: a swap's supply
// leg brings an empty, for which orderedPart answers "" and strangerBy ours.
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
//   - with liftStop, a stopped seat's stop is lifted in the same transaction,
//     its row naming liftBy (a hand load, whatever cart it names, and a
//     person's staged bind). A landing passes false: its statement lifts the
//     stop for another cart and keeps it for a re-landing of the cart bound.
//
// seat is the caller's read under the lock (landCarrier's), or one just
// before it that shows no pile and no stop, so a pile's quantity is the
// seat's; nil reads it here under the lock.
// PIN: TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered
func (e *Engine) bindEndingHold(node *processes.Node, seat *processes.RuntimeState, binID *int64, by, liftBy string,
	liftStop bool, bind func(processes.DBTX) (bool, error)) (bool, error) {
	rt := seat
	if rt == nil {
		var err error
		if rt, err = processes.GetRuntime(e.countDB(), node.ID); err != nil {
			rt = nil
		}
	}
	another := rt == nil || rt.ActiveBinID == nil || binID == nil || *rt.ActiveBinID != *binID
	var rows []protocol.HoldDropped
	var pile int64
	if another && by != "" && rt != nil && rt.PendingUOPDelta != 0 {
		pile = rt.PendingUOPDelta
		rows = append(rows, protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: pile,
			Reason: protocol.HoldDropNoCarrier, CalledBy: by})
	}
	lift := liftStop && rt != nil && rt.HoldStopped
	ok, err := e.writeEndingHold(node, rows, lift, liftBy, func(ex processes.DBTX) (bool, error) {
		if ok, err := bind(ex); err != nil || !ok || pile == 0 {
			return ok, err
		}
		return processes.DropSeatHold(ex, node.ID, pile, stationlog.KindHoldDropped, by)
	})
	if err == nil && ok && pile != 0 {
		e.endUnheldEpisode(node.ID)
	}
	return ok, err
}

// landCarrier is the landing verb's engine half, one transaction (inWord): the
// stamp told (tellSeats), the bind (uop.Mutator.Land, whose refusals are its
// WHERE) and, when it landed, the identity (recordBoundCarrierIn); then the
// relight of a dark sequential pair and the placement's settle (whichever of
// the pickup and the placement lands second completes a leg's departure:
// leg_departure.go). by is strangerBy's answer for the cart (bindEndingHold).
// Its callers: HandleBinLanded and landRepair, the second with what its ask
// saw; the word is a landing or a repair (stationlog.WordLanding, WordRepair).
// Reports whether it landed.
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
	// One read of the seat under the lock, before the word's transaction, for
	// the told stamp and the bind's ending (bindEndingHold).
	rt, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil {
		rt = nil
	}
	// The told stamp before this word tells its own: the keep-or-take for the
	// cart the seat holds reads it (processes.LandingBind.Told). Every writer
	// of it holds countMu (tellSeats), so the read is the word's start.
	if rt != nil {
		l.Told = rt.ToldSeq
	}
	word := stationlog.WordLanding
	if l.Repair != nil {
		word = stationlog.WordRepair
	}
	var landed, activePull bool
	err = e.inWord(word, func() error {
		// The landing's stamp is told to every seat at the node, whether the
		// bind lands or not, so a stroke that reads the cart it binds reads
		// the stamp too; the identity rides the bind.
		if l.PlacedSeq != nil {
			e.tellSeats(node.CoreNodeName, *l.PlacedSeq, word, l.BinID)
		}
		var err error
		landed, err = e.bindEndingHold(node, rt, &l.BinID, by, holdDropByLanding, false, func(ex processes.DBTX) (bool, error) {
			landed, ap, err := sink.Land(ex, node.ID, l)
			activePull = ap
			return landed, err
		})
		if err != nil || !landed {
			return err
		}
		return e.recordBoundCarrierIn(node.ID, rt, carrier, src)
	})
	if err == nil && landed && !activePull {
		e.lightDarkSequentialPair(node)
	}
	e.countMu.Unlock()
	if err != nil {
		log.Printf("bin_landed: bind bin %d at %s (%s): %v", l.BinID, node.CoreNodeName, why, err)
		return false
	}
	if !landed {
		log.Printf("bin_landed: bin %d at %s epoch %d (%s) refused by the seat — a landing not newer than the "+
			"one it holds, a carrier that has left, an unstamped bind onto a different carrier, or a repair of a "+
			"seat that no longer holds what its ask saw; nothing written",
			l.BinID, node.CoreNodeName, l.Epoch, why)
		return false
	}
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
