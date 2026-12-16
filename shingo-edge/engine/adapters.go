package engine

import (
	"shingo/protocol"
	"shingoedge/plc"
)

// plcEmitter adapts the engine's EventBus to the plc.EventEmitter interface.
// eng answers AttributeTick; nil attributes every tick to its point's style.
type plcEmitter struct {
	bus *EventBus
	eng *Engine
}

func (e *plcEmitter) EmitCounterRead(rpID int64, plcName, tagName string, value int64) {
	e.bus.Emit(Event{Type: EventCounterRead, Payload: CounterReadEvent{
		ReportingPointID: rpID, PLCName: plcName, TagName: tagName, Value: value,
	}})
}

func (e *plcEmitter) AttributeTick(processID, pointStyleID int64) plc.TickIdentity {
	if e.eng == nil {
		return plc.TickIdentity{StyleID: pointStyleID, Kind: plc.TickToday}
	}
	return e.eng.attributeTick(processID, pointStyleID)
}

// CountRead counts a counted read in one transaction (Engine.countRead). An
// emitter with no engine counts nothing.
func (e *plcEmitter) CountRead(r plc.CountedRead) bool {
	if e.eng == nil {
		return false
	}
	return e.eng.countRead(r)
}

// EmitCounterDelta puts a tick on the bus uncounted, for the engine's
// subscriber to count in a count of its own (countTickEvent): the poll counts
// through CountRead; tests drive a tick here.
func (e *plcEmitter) EmitCounterDelta(rpID, processID, delta, newCount int64, anomaly string, id plc.TickIdentity) {
	e.bus.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
		ReportingPointID: rpID, ProcessID: processID, StyleID: id.StyleID, Delta: delta, NewCount: newCount, Anomaly: anomaly,
		CATID: id.CATID, Kind: id.Kind,
	}})
	if e.eng != nil {
		e.eng.noteCountedTick(processID, id)
	}
}

// EmitLineCounterDelta puts a station counter's strokes on the bus
// uncounted, for the engine's subscriber to count in a count of its own
// (handleLineCounterDelta): the poll counts through CountLineRead; tests
// drive a station's strokes here.
func (e *plcEmitter) EmitLineCounterDelta(counterID, processID, delta int64, anomaly string, id plc.TickIdentity) {
	e.bus.Emit(Event{Type: EventLineCounterDelta, Payload: LineCounterDeltaEvent{
		CounterID: counterID, ProcessID: processID, StyleID: id.StyleID, CATID: id.CATID, Kind: id.Kind,
		Delta: delta, Anomaly: anomaly,
	}})
}

// CountLineRead counts a station counter's read in one transaction
// (Engine.countLineRead). An emitter with no engine counts nothing.
func (e *plcEmitter) CountLineRead(r plc.CountedLineRead) bool {
	if e.eng == nil {
		return false
	}
	return e.eng.countLineRead(r)
}

func (e *plcEmitter) EmitPLCConnected(plcName string) {
	e.bus.Emit(Event{Type: EventPLCConnected, Payload: PLCEvent{PLCName: plcName}})
}

func (e *plcEmitter) EmitPLCDisconnected(plcName string, err error) {
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	e.bus.Emit(Event{Type: EventPLCDisconnected, Payload: PLCEvent{PLCName: plcName, Error: errStr}})
}

func (e *plcEmitter) EmitPLCHealthAlert(plcName string, errMsg string) {
	e.bus.Emit(Event{Type: EventPLCHealthAlert, Payload: PLCHealthAlertEvent{PLCName: plcName, Error: errMsg}})
}

func (e *plcEmitter) EmitPLCHealthRecover(plcName string) {
	e.bus.Emit(Event{Type: EventPLCHealthRecover, Payload: PLCHealthRecoverEvent{PLCName: plcName}})
}

func (e *plcEmitter) EmitCounterReadError(rpID int64, plcName, tagName, errMsg string) {
	if e.eng != nil {
		e.eng.noteCountStop(plcName, tagName)
	}
	e.bus.Emit(Event{Type: EventCounterReadError, Payload: CounterReadErrorEvent{
		ReportingPointID: rpID, PLCName: plcName, TagName: tagName, Error: errMsg,
	}})
}

// EmitCounterSeeded ends the engine's told stamps for plcName/tagName's stop:
// a seed ends the stop as a counted read does (endCountStop).
func (e *plcEmitter) EmitCounterSeeded(plcName, tagName string) {
	if e.eng != nil {
		e.eng.endCountStop(plcName, tagName)
	}
}

func (e *plcEmitter) EmitWarLinkConnected() {
	e.bus.Emit(Event{Type: EventWarLinkConnected, Payload: WarLinkEvent{Connected: true}})
}

func (e *plcEmitter) EmitWarLinkDisconnected(err error) {
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	e.bus.Emit(Event{Type: EventWarLinkDisconnected, Payload: WarLinkEvent{Connected: false, Error: errStr}})
}

// orderEmitter adapts the engine's EventBus to the orders.EventEmitter interface.
type orderEmitter struct {
	bus *EventBus
}

func (e *orderEmitter) EmitOrderCreated(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64) {
	e.bus.Emit(Event{Type: EventOrderCreated, Payload: OrderCreatedEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, ProcessNodeID: processNodeID,
	}})
}

func (e *orderEmitter) EmitOrderStatusChanged(orderID int64, orderUUID string, orderType protocol.OrderType, oldStatus, newStatus, eta string, payloadID, processNodeID *int64) {
	e.bus.Emit(Event{Type: EventOrderStatusChanged, Payload: OrderStatusChangedEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, OldStatus: oldStatus, NewStatus: newStatus, ETA: eta, ProcessNodeID: processNodeID,
	}})
}

func (e *orderEmitter) EmitOrderCompleted(orderID int64, orderUUID string, orderType protocol.OrderType, payloadID, processNodeID *int64, cancelBy string) {
	e.bus.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, ProcessNodeID: processNodeID, CancelBy: cancelBy,
	}})
}

func (e *orderEmitter) EmitOrderDelivered(orderID int64, orderUUID string, orderType protocol.OrderType, processNodeID, binID *int64, binDestNode, deliveryNode string, fromNotice bool) {
	e.bus.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, ProcessNodeID: processNodeID, BinID: binID, BinDestNode: binDestNode, DeliveryNode: deliveryNode,
		FromNotice: fromNotice,
	}})
}

func (e *orderEmitter) EmitOrderDeliveredFallback(binID int64, deliveryNode string) {
	e.bus.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		BinID: &binID, DeliveryNode: deliveryNode,
		FromNotice: true, // only the notice's handler emits it
	}})
}

func (e *orderEmitter) EmitOrderFailed(orderID int64, orderUUID string, orderType protocol.OrderType, code, reason string) {
	e.bus.Emit(Event{Type: EventOrderFailed, Payload: OrderFailedEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, Code: code, Reason: reason,
	}})
}

// EmitOrderTouched: the order handler's last write landed (orders.Manager
// AnnounceOrder); the nudge names the order, so only its boards rebuild.
func (e *orderEmitter) EmitOrderTouched(orderID int64, orderUUID string, processNodeID *int64) {
	e.bus.Emit(Event{Type: EventBoardNudge, Payload: BoardNudgeEvent{
		OrderID: orderID, OrderUUID: orderUUID, ProcessNodeID: processNodeID,
	}})
}

// EmitCurtainChanged: a curtain tag a station view reads changed its reading
// in the PLC cache (plc.Manager WatchCurtainTag).
func (e *plcEmitter) EmitCurtainChanged() { e.bus.Emit(Event{Type: EventBoardNudge}) }

// nudgeBoards says a station view's input changed with no scoped event.
func (e *Engine) nudgeBoards() { e.Events.Emit(Event{Type: EventBoardNudge}) }

func (e *orderEmitter) EmitOrderCancelledByCore(orderID int64, orderUUID string, orderType protocol.OrderType, reason string) {
	e.bus.Emit(Event{Type: EventOrderCancelledByCore, Payload: OrderCancelledByCoreEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, Reason: reason,
	}})
}

func (e *orderEmitter) EmitOrderFaulted(orderID int64, orderUUID, reason string) {
	e.bus.Emit(Event{Type: EventOrderFaulted, Payload: OrderFaultedEvent{
		OrderID: orderID, OrderUUID: orderUUID, Reason: reason,
	}})
}
