package engine

import (
	"shingo/protocol/eventbus"
	"shingoedge/store/processes"
)

// wireEventHandlers subscribes the engine's own reactions to its bus, each a
// thin closure over a handler in a sibling file, and sets the order manager's
// message callbacks (onStagedMessage, onDeliveredMessage, onCancelledMessage).
// Registration order is delivery order. In a plant build these are every
// subscription the engine package makes (a sim build adds the sim operator's
// two, StartSimOperator), not every one on the bus: www subscribes its own
// (robot_stream.go, and sse.go's SetupEngineListeners, which hears every
// event), and cmd/shingoedge none. status_event_census_test.go holds the
// subscribers of the four status-derived events; nothing holds the rest.
func (e *Engine) wireEventHandlers() {
	if e.orderMgr != nil {
		e.orderMgr.OnStagedMessage = e.onStagedMessage
		e.orderMgr.OnDeliveredMessage = e.onDeliveredMessage
		e.orderMgr.OnCancelledMessage = e.onCancelledMessage
	}
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, CounterDeltaEvent]) {
		if !evt.Payload.Counted {
			e.countTickEvent(evt.Payload)
		}
		e.stationHealth.onProductionStroke(evt.Payload.ProcessID, evt.Payload.Delta)
	}, EventCounterDelta)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, LineCounterDeltaEvent]) {
		if !evt.Payload.Counted {
			e.handleLineCounterDelta(evt.Payload)
		}
		e.stationHealth.onStationClick(evt.Payload.CounterID, evt.Payload.ProcessID, evt.Payload.Delta)
	}, EventLineCounterDelta)

	// A counter tag's reads, for the health strip's "unreadable": the first
	// subscriber of the read error.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, CounterReadEvent]) {
		e.stationHealth.onRead(evt.Payload.PLCName, evt.Payload.TagName, "")
	}, EventCounterRead)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, CounterReadErrorEvent]) {
		e.stationHealth.onRead(evt.Payload.PLCName, evt.Payload.TagName, evt.Payload.Error)
	}, EventCounterReadError)

	// An order that ended wakes its sibling's release intents, once, at the
	// edge where it ended: Completed fires there for an order whose status is
	// Core's versioned word (the applier) and for an older Core's (the
	// lifecycle's transition) alike.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		e.onTerminalForIntents(evt.Payload.OrderID)
		e.handleNodeOrderCompleted(evt.Payload)
	}, EventOrderCompleted)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderDeliveredEvent]) {
		e.handleNodeOrderDelivered(evt.Payload)
	}, EventOrderDelivered)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		e.handleNodeOrderFailed(evt.Payload)
	}, EventOrderFailed)

	// The status event carries no durable work for an order whose status is
	// Core's versioned word: its carrier return and its held pulling leg hang on
	// Core's order.cancelled and order.delivered (onCancelledMessage,
	// onDeliveredMessage). These two are the same follow-ons for an older Core's
	// order, which hears no versioned word, and each declines a versioned one.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderStatusChangedEvent]) {
		e.returnCarrierLeftWaiting(evt.Payload)
		e.createHeldPullingLeg(evt.Payload)
	}, EventOrderStatusChanged)

	// A keep-staged spot's row changing in the bins copy runs its keeper again:
	// Core's push travels apart from the order messages that kick it.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, NodeBinsUpdatedEvent]) {
		e.keepSpotsOnBinsChange(evt.Payload.Nodes)
	}, EventNodeBinsUpdated)
}

// isInactivePairedNode reports whether a node is the dark half of an A/B pair
// (NodeClaim.ABPartner), not its active-pull side. The counter walk's consume
// and produce arms and produceShares skip such a node, so a tick is not
// counted twice. A press-index seat is never one: its claim names the back
// position too, but the index swaps carriers under the one seat, which pulls
// for the pair's whole life, so ABPartner is "" and its bit is not read.
// PIN: TestPressIndex_ADarkPressSeatStillCounts
func isInactivePairedNode(claim *processes.NodeClaim, runtime *processes.RuntimeState) bool {
	return claim.ABPartner() != "" && !runtime.ActivePull
}
