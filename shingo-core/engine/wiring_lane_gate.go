// wiring_lane_gate.go: the lane-gate release trigger set. A robot dwelling at
// a lane's wait point waits on one thing, the lane becoming safe to enter;
// every event below is a way that can happen, and each asks the dispatcher to
// re-evaluate the affected lane's group once (EvaluateGroupReleases, which
// derives everything from live state). Nothing here decides anything, so a
// duplicate event is harmless, a dropped one costs latency until the next
// firing, and the set can be generous without its subscribers agreeing on
// ordering. Two events on two goroutines can still ask for one order's tail at
// once; the append lets one through per order and wait (dispatch's
// errAppendInFlight turns the other away).

package engine

import (
	"shingo/protocol/eventbus"
	"shingocore/dispatch"
)

// wireLaneGateHandlers registers the release evaluator on every event that can
// change a lane's occupancy. Called from wireEventHandlers.
//
// The set is EventBlockCompleted plus the events the fulfillment scanner already
// treats as occupancy signals — the same reasoning applies to both consumers: a
// parked order and a dwelling robot are waiting on the same lane facts.
func (e *Engine) wireLaneGateHandlers() {
	if e.dispatcher == nil {
		return
	}
	// gateKeys is one event's gate work: every group it touched evaluated once
	// (waiters are keyed by group, so entrants and dwellers alike), and the held
	// compound legs of every lane it touched re-driven. The dispatcher owns the
	// keys (GroupIDForLane, GateKeysForNode, GateKeysForOrder). A miss costs
	// latency until the lane liveness floor.
	gateKeys := func(lanes, nodeKeys []dispatch.GateKey) {
		done, redriven := map[int64]bool{}, map[int64]bool{}
		pass := func(groupID int64) {
			if groupID != 0 && !done[groupID] {
				done[groupID] = true
				e.dispatcher.EvaluateGroupReleases(groupID)
			}
		}
		// A compound leg held at this lane waits on the same fact, and the
		// evaluator cannot see it (it is not gate-staged and has no vendor
		// order). A separate call because it acts on another population:
		// the evaluator appends a tail to a waybill the fleet holds, this
		// dispatches a leg for the first time (RedriveHeldCompoundLegs).
		redrive := func(laneID int64) {
			if laneID != 0 && !redriven[laneID] {
				redriven[laneID] = true
				e.dispatcher.RedriveHeldCompoundLegs(laneID)
			}
		}
		for _, k := range lanes {
			if k.Lane == 0 {
				continue
			}
			pass(k.Group)
			redrive(k.Lane)
		}
		for _, k := range nodeKeys {
			pass(k.Group)
			redrive(k.Lane)
		}
	}
	// gate keys an event's lanes (GroupIDForLane) and nodes (GateKeysForNode) one
	// at a time, then runs the keys. The keys are the tree's shape, which no pass
	// moves, so reading them before the first pass answers what reading each
	// between passes did.
	gate := func(lanes []int64, nodeIDs ...int64) {
		laneKeys := make([]dispatch.GateKey, 0, len(lanes))
		for _, laneID := range lanes {
			if laneID != 0 {
				laneKeys = append(laneKeys, dispatch.GateKey{Lane: laneID, Group: e.dispatcher.GroupIDForLane(laneID)})
			}
		}
		nodeKeys := make([]dispatch.GateKey, 0, len(nodeIDs))
		for _, nodeID := range nodeIDs {
			laneID, groupID := e.dispatcher.GateKeysForNode(nodeID)
			nodeKeys = append(nodeKeys, dispatch.GateKey{Lane: laneID, Group: groupID})
		}
		gateKeys(laneKeys, nodeKeys)
	}

	// Placement, the primary release signal: a store's dropoff block reaching
	// FINISHED deletes its inbound mouth row (handleStoreBlockCompleted →
	// ReleaseInboundLaneForOrder), when it stops blocking a shallower entrant.
	// It must come after the handleBlockCompleted subscription, as the bus runs
	// subscribers in registration order (wireEventHandlers calls this last).
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BlockCompletedEvent]) {
		gate([]int64{e.dispatcher.LaneIDForNodeName(evt.Payload.Location)})
	}, EventBlockCompleted)

	// Pickout: a bin left a lane slot, so an outbound holder released its mouth
	// row and the slot is free. It is also the dweller's primary signal: a bin
	// leaving any slot in the group is a shuffle slot becoming available.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinEnteredTransitEvent]) {
		gate(nil, evt.Payload.FromNodeID)
	}, EventBinEnteredTransit)

	// BIN MOVED — the catch-all occupancy change (operator moves, corrections,
	// arrivals recorded outside a block completion). Evaluates the lane on either
	// side of the move, since a bin leaving one lane and landing in another changes
	// both.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
		ev := evt.Payload
		// The landing side as a LANE only: a bin arriving on a flat node frees nothing.
		gate([]int64{e.dispatcher.LaneIDsForGateEvent(ev.ToNodeID)}, ev.FromNodeID)
	}, EventBinUpdated)

	// Terminal: TerminalizeOrder releases a lane worker's reservations in the
	// status write's transaction, so by these events the lane is freer than the
	// dweller last saw. A terminal order also gives back its destination:
	// CheckDropoffCapacity counts in-flight orders by delivery_node, so a dead
	// leg frees its shuffle slot with nothing moving, and nothing else here fires.
	terminal := func(orderID int64) {
		gateKeys(e.dispatcher.GateKeysForOrder(orderID))
	}
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		terminal(evt.Payload.OrderID)
	}, EventOrderCompleted)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCancelledEvent]) {
		terminal(evt.Payload.OrderID)
	}, EventOrderCancelled)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		terminal(evt.Payload.OrderID)
	}, EventOrderFailed)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderSkippedEvent]) {
		terminal(evt.Payload.OrderID)
	}, EventOrderSkipped)

	// Vacate holds (PopVacateHeld, dispatch/vacate_hold.go): the lift is the
	// event, narrowed to holds naming the lifted bin and to the lifter when its
	// plan holds after its lift; terminal events re-ask every hold. Each reads
	// the lift's own column, so a replayed pickup releases nothing; a second
	// re-ask is refused at the append (dispatch's errAppendInFlight, the claim).
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinEnteredTransitEvent]) {
		e.dispatcher.RedriveVacateOnLift(evt.Payload.BinID, evt.Payload.OrderID)
	}, EventBinEnteredTransit)
	// A home clear's re-run rides the same events and the same one read: an
	// order ending is how a pull that held the clear's empty lets it go. The
	// re-run takes the scanner's lock, so it runs on the after-queue, never on
	// this goroutine, and only for the partial moves the read found still held.
	vacateTerminal := func() {
		if _, stranded := e.dispatcher.RedriveVacate(0); len(stranded) > 0 {
			e.after.later(func() { e.dispatcher.RerunClearsFor(stranded) })
		}
	}
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		vacateTerminal()
	}, EventOrderCompleted)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCancelledEvent]) {
		vacateTerminal()
	}, EventOrderCancelled)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		vacateTerminal()
	}, EventOrderFailed)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderSkippedEvent]) {
		vacateTerminal()
	}, EventOrderSkipped)
}
