package dispatch

import "shingo/protocol"

// Emitter is the interface adapters must satisfy to bridge dispatch events to the engine.
type Emitter interface {
	EmitOrderReceived(orderID int64, edgeUUID, stationID string, orderType protocol.OrderType, payloadCode, deliveryNode string)
	EmitOrderDispatched(orderID int64, vendorOrderID, sourceNode, destNode string)
	// recovers is the order's recovers_order_id (nil for every order that is not
	// a Core-minted return), passed through onto the event payload for the three
	// terminal emits below.
	EmitOrderFailed(orderID int64, edgeUUID, stationID, errorCode, detail string, recovers *int64)
	EmitOrderSkipped(orderID int64, edgeUUID, stationID, errorCode, detail string)
	// code and byPerson are who cancelled and why (CancelCause, read by
	// cancelledByPerson), carried to the station on order.cancelled.
	EmitOrderCancelled(orderID int64, edgeUUID, stationID, reason, previousStatus string, code protocol.TermCode, byPerson bool, recovers *int64)
	EmitOrderCompleted(orderID int64, edgeUUID, stationID string, recovers *int64)
	// EmitOrderResumed announces Reshuffling → Pending — a compound finished and
	// its complex parent is live again. Its subscriber runs the parent's one
	// acquire; the station hears each write it makes from the write.
	EmitOrderResumed(orderID int64, edgeUUID, stationID string)
	EmitOrderFaulted(orderID int64, edgeUUID, stationID, reason string)
	EmitOrderFaultedRecovered(orderID int64, edgeUUID, stationID, robotID string)
	// EmitBinHeld: an order's birth set or cleared a bin's quality-hold marker
	// (a station's order into containment or out of it), or its end put one back
	// (store.Ended.HeldAgain), so the containment snapshot is pushed, as the hold
	// door's write pushes it.
	// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
	EmitBinHeld(binID int64)

	// ProjectOrder pushes a whole order row down to the station that owns it, so
	// an order Core authored appears on that Edge's board. Unlike the Emit
	// methods above, which publish to Core's in-process event bus, this one goes
	// on the wire — hence the different verb. It is best-effort by design: the
	// outbox drops a message permanently once it is past its retries, and the
	// order status reconcile is what repairs a projection that never lands.
	ProjectOrder(stationID string, projection protocol.OrderProjection)
}
