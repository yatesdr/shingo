package orders

import "shingo/protocol"

// EventEmitter is the interface the orders package uses to emit events.
type EventEmitter interface {
	EmitOrderCreated(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64)
	EmitOrderStatusChanged(orderID int64, orderUUID string, orderType protocol.OrderType, oldStatus, newStatus, eta string, payloadID, processNodeID *int64)
	// EmitOrderCompleted says the order ended. cancelBy is who asked when the end is
	// Core's word on a cancel this station asked (domain.CancelIntent.By), read
	// by the completion's keep-staged kick; "" for any other end.
	EmitOrderCompleted(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64, cancelBy string)
	// EmitOrderDelivered carries deliveryNode beside processNodeID because an
	// Edge order row may have no process node: a manual move order is made
	// against a Core node name. The engine's delivered check prefers
	// processNodeID and resolves the node by the name otherwise
	// (handleFallbackDelivered); pass order.DeliveryNode. restsAt is the row's
	// DeliveredDest: nil says no order.delivered is behind the event (a
	// version-0 reconcile snapshot).
	// PIN: TestDeliveredNotBound_TheCheckCoversEveryOrigin
	EmitOrderDelivered(orderID int64, orderUUID string, orderType protocol.OrderType, processNodeID, binID *int64, restsAt *string, deliveryNode string)
	// EmitOrderDeliveredFallback is the order.delivered of a Core-admin order
	// with no Edge order row (HandleDeliveredNotice did not find the UUID). The
	// engine resolves the process node from deliveryNode for the check. The
	// carrier's identity comes with its landing.
	EmitOrderDeliveredFallback(binID int64, deliveryNode string)
	// EmitOrderFailed says the order failed: code is the code Core failed it
	// with (protocol.OrderUpdate.ErrorCode, from Core's versioned tell), "" when
	// Core sent none or the failure is not Core's tell; reason is the history
	// row's sentence.
	EmitOrderFailed(orderID int64, orderUUID string, orderType protocol.OrderType, code, reason string)
	// EmitOrderCancelledByCore says Core cancelled an order that was still live
	// here, with Core's reason (Manager.HandleDispatchReply, coreEnded). Not
	// emitted for a cancel this station sent: an order with no versioned word is
	// terminal here before Core's echo lands, and Core's word on a row carrying
	// the cancel it asked is the station's cancel ended (coreEnded).
	EmitOrderCancelledByCore(orderID int64, orderUUID string, orderType protocol.OrderType, reason string)
	EmitOrderFaulted(orderID int64, orderUUID, reason string)
	// EmitOrderTouched says an order's fields were written and no scoped event
	// announced them (Manager.AnnounceOrder): the boards that draw the order
	// or its process node refetch.
	EmitOrderTouched(orderID int64, orderUUID string, processNodeID *int64)
}
