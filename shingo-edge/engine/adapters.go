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

// NewPLCEmitter is what e's PLC manager tells the engine through (Start). A
// test of another package counts its strokes through it, as the poll does.
func NewPLCEmitter(e *Engine) plc.EventEmitter { return &plcEmitter{bus: e.Events, eng: e} }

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

// CountRead counts a counter's read in one transaction (Engine.countRead). An
// emitter with no engine counts nothing.
func (e *plcEmitter) CountRead(r plc.CountedRead) bool {
	if e.eng == nil {
		return false
	}
	return e.eng.countRead(r)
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
		if err := e.eng.noteCountStop(plcName, tagName); err != nil {
			e.eng.logFn("%v", err)
		}
	}
	e.bus.Emit(Event{Type: EventCounterReadError, Payload: CounterReadErrorEvent{
		ReportingPointID: rpID, PLCName: plcName, TagName: tagName, Error: errMsg,
	}})
}

// EmitCounterSeeded ends the engine's account of plcName/tagName's stop: a seed
// ends the stop as a counted read does (endCountStop, onCount).
func (e *plcEmitter) EmitCounterSeeded(plcName, tagName string) {
	if e.eng != nil {
		e.eng.endCountStop(plcName, tagName)
		e.eng.stationHealth.onCount(plcName, tagName, "")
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

func (e *orderEmitter) EmitOrderDelivered(orderID int64, orderUUID string, orderType protocol.OrderType, processNodeID, binID *int64, restsAt *string, deliveryNode string) {
	ev := OrderDeliveredEvent{
		OrderID: orderID, OrderUUID: orderUUID, OrderType: orderType, ProcessNodeID: processNodeID, BinID: binID, DeliveryNode: deliveryNode,
	}
	if restsAt != nil {
		ev.BinDestNode, ev.FromNotice = *restsAt, true
	}
	e.bus.Emit(Event{Type: EventOrderDelivered, Payload: ev})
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
