package dispatch

import (
	"shingo/protocol"
	"shingocore/store/orders"
)

// order_projection.go — turning a Core order row into the shape the Edge stores.
//
// One conversion, used by both delivery paths: the push Core sends when it
// authors an order, and the reconcile reply that carries the same rows back for
// anything the Edge is missing. Two conversions would be two answers to "what is
// this order", and the reconcile exists precisely to correct disagreements.

// ProjectionFor renders an order as the row the Edge should hold.
// process_node_id is absent by design: it is an Edge-local foreign key, which
// the Edge resolves from DeliveryNode. The two forbidigo exemptions below are
// projection, not routing: the rule forbids branching on order.OrderType, and
// this copies the field onto the wire for the Edge's board, deciding nothing.
func ProjectionFor(o *orders.Order) protocol.OrderProjection {
	if o == nil {
		return protocol.OrderProjection{}
	}
	return protocol.OrderProjection{
		OrderUUID:    o.EdgeUUID,
		OrderType:    o.OrderType, //nolint:forbidigo // projected onto the wire, not branched on — see the doc comment
		Status:       string(o.Status),
		Quantity:     int64(o.Quantity),
		SourceNode:   o.SourceNode,
		DeliveryNode: o.DeliveryNode,
		PayloadCode:  o.PayloadCode,
		PayloadDesc:  o.PayloadDesc,
		// The Edge keeps this as its own column rather than deriving it from the
		// type. Sent explicitly for the same reason: the two have drifted before.
		RetrieveEmpty: o.OrderType == OrderTypeRetrieveEmpty, //nolint:forbidigo // derives a wire field, not a route
		OriginID:      o.OriginID,
		OriginClass:   o.OriginClass,
		QueueReason:   o.QueueReason,
		QueueCode:     o.QueueCode,
		Version:       o.Version,
	}
}
