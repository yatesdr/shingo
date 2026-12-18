// wiring.go: Core's event handler wiring. wireEventHandlers is the engine's
// own reactions to its bus, registered from Start. Three sets subscribe, in
// this order: the engine's, here (wireCancelReturnNotices first, then this
// file's, wireLaneGateHandlers before the two window pulls at the end);
// main's, on messaging's behalf (SubscribeBinsFeed, called after Start); and
// www's SetupEngineListeners (www/sse.go), when the router is built. The bus
// runs subscribers in the order they subscribed, so that order is behaviour:
// TestSubscriberCensus holds every subscription and its order, and
// TestBusOrder_ADeliveryAndACancel (cmd/shingocore) the order they run in.
// The handlers live in the wiring_*.go files and cancel_return.go.

package engine

import (
	"fmt"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol"
	"shingo/protocol/eventbus"
	"shingo/protocol/lockcheck"
	"shingocore/dispatch"
	"shingocore/internal/lockorder"
	"shingocore/notify"
	"shingocore/store/cms"
)

func lookupRobotID(e *Engine, orderID int64) string {
	if orderID == 0 {
		return ""
	}
	order, err := e.db.GetOrder(orderID)
	if err != nil || order == nil {
		return ""
	}
	return order.RobotID
}

// ── Outbound messaging ──────────────────────────────────────────────

// stationUnaware reports whether an order's station has no row for it, for
// the notice paths that do not hold the order: such an order's notices are
// not sent. One read, asked only when a notice is about to go to a named
// station; a read failure answers false and the notice is sent.
func (e *Engine) stationUnaware(orderID int64) bool {
	unaware, err := e.db.OrderStationUnaware(orderID)
	if err != nil {
		e.logFn("engine: read station_unaware for order %d: %v (sending the notice)", orderID, err)
		return false
	}
	return unaware
}

// sendToEdge builds a protocol envelope and enqueues it for dispatch to an edge station.
func (e *Engine) sendToEdge(msgType string, stationID string, payload any) error {
	coreAddr := protocol.Address{Role: protocol.RoleCore, Station: e.cfg.Messaging.StationID}
	edgeAddr := protocol.Address{Role: protocol.RoleEdge, Station: stationID}
	env, err := protocol.NewEnvelope(msgType, coreAddr, edgeAddr, payload)
	if err != nil {
		return fmt.Errorf("build %s: %w", msgType, err)
	}
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode %s: %w", msgType, err)
	}
	if err := e.db.EnqueueOutbox(e.cfg.Messaging.DispatchTopic, data, msgType, stationID); err != nil {
		e.logFn("engine: outbox enqueue %s to %s failed: %v", msgType, stationID, err)
		return fmt.Errorf("enqueue %s: %w", msgType, err)
	}
	return nil
}

// ── Event subscriptions ───────────────────────────────────────────

func (e *Engine) wireEventHandlers() {
	e.wireCancelReturnNotices()
	// ── Dispatch tracking ───────────────────────────────────────────
	// When an order is dispatched, track it in the tracker
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderDispatchedEvent]) {
		ev := evt.Payload
		if e.tracker == nil {
			return
		}
		// On redirect, the order may already have an old vendor order ID tracked.
		// Look up the order and untrack the old ID if it differs from the new one.
		if order, err := e.db.GetOrder(ev.OrderID); err == nil && order.VendorOrderID != "" && order.VendorOrderID != ev.VendorOrderID {
			e.tracker.Untrack(order.VendorOrderID)
			e.logFn("engine: untracked old vendor order %s for order %d (redirect)", order.VendorOrderID, ev.OrderID)
		}
		e.tracker.Track(ev.VendorOrderID)
		e.logFn("engine: tracking vendor order %s for order %d", ev.VendorOrderID, ev.OrderID)
	}, EventOrderDispatched)

	// ── Vendor status changes ───────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderStatusChangedEvent]) {
		ev := evt.Payload
		e.dbg("vendor status change: order=%d vendor=%s %s->%s robot=%s", ev.OrderID, ev.VendorOrderID, ev.OldStatus, ev.NewStatus, ev.RobotID)
		e.handleVendorStatusChange(ev)
	}, EventOrderStatusChanged)

	// Record mission telemetry on every vendor status change
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderStatusChangedEvent]) {
		e.recordMissionEvent(evt.Payload)
	}, EventOrderStatusChanged)

	// ── Vendor robot changes (no state change) ──────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderRobotChangedEvent]) {
		e.handleVendorRobotChange(evt.Payload)
	}, EventOrderRobotChanged)

	// ── Order failure ───────────────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		ev := evt.Payload
		e.logFn("engine: order %d failed: %s - %s", ev.OrderID, ev.ErrorCode, ev.Detail)
		e.db.AppendAudit("order", ev.OrderID, "failed", "", ev.Detail, "system")

		// Tell the Edge, whose HandleOrderError is idempotent. A Core-minted
		// order with no Edge behind it (the on-deck recovery and cancel-return
		// orders) carries an EdgeUUID but no StationID and is skipped, and so is
		// an order its station has no row for (StationUnaware, off the read
		// below, which serves both).
		order, orderErr := e.db.GetOrder(ev.OrderID)
		if ev.StationID != "" && ev.EdgeUUID != "" && !(orderErr == nil && order.StationUnaware) {
			if err := e.sendToEdge(protocol.TypeOrderError, ev.StationID,
				&protocol.OrderError{
					OrderUUID: ev.EdgeUUID,
					ErrorCode: ev.ErrorCode,
					Detail:    ev.Detail,
				}); err != nil {
				e.logFn("engine: fail notification to edge: %v", err)
			} else {
				e.dbg("fail notification sent to edge: station=%s uuid=%s", ev.StationID, ev.EdgeUUID)
			}
		}

		if orderErr == nil {
			// If child of a compound order, handle parent failure. Otherwise a
			// top-level order failing may be a two-robot swap leg — unwind its
			// sibling so a half-swap can't strand/collide the line (a line's
			// post-dispatch window; HandleSwapPeerTerminal self-gates on the
			// durable sibling link, so it is a no-op for non-swap orders).
			if order.ParentOrderID != nil && e.dispatcher != nil {
				// A leg that left nothing to cancel is re-driven here: a cancel's own
				// event re-drives the parent when there is one, so none means nothing
				// else will. On the engine's tracked group, off the emitter's
				// goroutine, so Stop waits for it; a stopped engine starts none, and
				// AdvanceStuckReshuffleParents (boot, reconciliation) makes up for it.
				// PIN: TestEngineStop_WaitsForTheAdvanceAfterALastLegFails
				parentID := *order.ParentOrderID
				if e.dispatcher.HandleChildOrderFailure(parentID, ev.OrderID) {
					e.loops.spawn(func() {
						if err := e.dispatcher.AdvanceCompoundOrder(parentID); err != nil {
							e.logFn("engine: advance compound %d after its last leg %d failed: %v",
								parentID, ev.OrderID, err)
						}
					})
				}
			} else if e.dispatcher != nil {
				e.dispatcher.HandleSwapPeerTerminal(ev.OrderID, dispatch.SwapTerminalFailed)
			}
		}

		// Where did the bin go. The claim was released without touching
		// node_id, so a bin the robot had picked up is now at _TRANSIT with
		// nobody holding it. See stranded_transit.go. A bin it set down short
		// of its last drop goes home (set_down_return.go).
		e.inferStrandedTransitBin(ev.OrderID)
		e.returnSetDownBins(ev.OrderID)
	}, EventOrderFailed)

	// ── Order skipped ────────────────────────────────────────────────────
	// Mirrors the failure handler above but for the "work was never needed"
	// terminal. No return order, no anomaly audit — the operator-facing
	// surface treats this as a clean no-op. Edge advances the linked
	// changeover node task via HandleOrderSkipped.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderSkippedEvent]) {
		ev := evt.Payload
		e.logFn("engine: order %d skipped: %s - %s", ev.OrderID, ev.ErrorCode, ev.Detail)
		e.db.AppendAudit("order", ev.OrderID, "skipped", "", ev.Detail, "system")

		if ev.StationID != "" && ev.EdgeUUID != "" && !e.stationUnaware(ev.OrderID) {
			if err := e.sendToEdge(protocol.TypeOrderSkipped, ev.StationID,
				&protocol.OrderSkipped{
					OrderUUID: ev.EdgeUUID,
					ErrorCode: ev.ErrorCode,
					Detail:    ev.Detail,
				}); err != nil {
				e.logFn("engine: skip notification to edge: %v", err)
			} else {
				e.dbg("skip notification sent to edge: station=%s uuid=%s", ev.StationID, ev.EdgeUUID)
			}
		}

		// A skipped two-robot swap SUPPLY is a lost replacement — unwind the evac
		// so it cannot strand the line. A skipped EVAC is moot (the resident was
		// already gone) and the handler treats it as a clean no-op.
		if e.dispatcher != nil {
			e.dispatcher.HandleSwapPeerTerminal(ev.OrderID, dispatch.SwapTerminalSkipped)
		}

		// A skipped order rarely has a bin on a deck, but the terminal
		// chokepoint treats every terminal alike and so does this.
		e.inferStrandedTransitBin(ev.OrderID)
	}, EventOrderSkipped)

	// ── Order completion ────────────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		ev := evt.Payload
		e.logFn("engine: order %d completed", ev.OrderID)
		e.db.AppendAudit("order", ev.OrderID, "completed", "", "", "system")

		// The station hears the ending from the write: a confirm Core makes on its
		// own (the stuck-delivered sweep, a child's auto-confirm, a force-confirm,
		// a parent's completion) queues its order.update in the status write's
		// transaction (store queueTellTx), so this handler sends no notice.
		// PIN: TestStatusTellPin_DeliveredIsNotToldConfirmed
		order, orderErr := e.db.GetOrder(ev.OrderID)
		if orderErr != nil {
			e.logFn("engine: get order %d for completion: %v", ev.OrderID, orderErr)
			return
		}
		e.handleOrderCompletedFor(ev, order)
	}, EventOrderCompleted)

	// ── Order cancellation ─────────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCancelledEvent]) {
		ev := evt.Payload
		e.logFn("engine: order %d cancelled: %s", ev.OrderID, ev.Reason)
		e.db.AppendAudit("order", ev.OrderID, "cancelled", "", ev.Reason, "system")

		// Tell the Edge of every cancel, a station's own included, with the
		// status Core held (PreviousStatus); HandleOrderCancelled is idempotent.
		// A station's cancel that does not ask is also answered by the
		// dispatcher's own order.cancelled (ReplySender.SendCancelled); one that
		// asks is not (dispatch.HandleOrderCancel).
		// PIN: TestStatusTellPin_AStationsCancel
		if ev.StationID != "" && ev.EdgeUUID != "" && !e.stationUnaware(ev.OrderID) {
			if err := e.sendToEdge(protocol.TypeOrderCancelled, ev.StationID,
				&protocol.OrderCancelled{
					OrderUUID:      ev.EdgeUUID,
					Reason:         ev.Reason,
					PreviousStatus: ev.PreviousStatus,
					Code:           ev.Code,
					ByPerson:       ev.ByPerson,
				}); err != nil {
				e.logFn("engine: cancel notification to edge: %v", err)
			} else {
				e.dbg("cancel notification sent to edge: station=%s uuid=%s", ev.StationID, ev.EdgeUUID)
			}
		}

		// No return is attempted here: a cancel can be emitted under the
		// fulfillment scanner's lock and a return's door takes a lock that ranks
		// outside it. A bin on the deck goes back through the carried-bin watch
		// (cancel_return.go), one set down short from the after-queue
		// (returnSetDownBins); the failure handler does both too.

		// If a two-robot swap leg was cancelled (operator terminate, fleet fault,
		// or this handler cancelling the sibling), unwind its peer so a half-swap
		// can't strand/collide the line. Self-gates on the durable sibling link;
		// the peer's own re-entrant call terminates on the IsTerminal guard.
		if e.dispatcher != nil {
			kind := dispatch.SwapTerminalCancelled
			// An operator-accepted half-swap must NOT cancel the committed
			// partner — the marker rides the cancel reason end to end. Only an
			// Edge from before Accept Half-Swap was removed sends it.
			if ev.Reason == protocol.CancelReasonAcceptHalfSwap {
				kind = dispatch.SwapTerminalAbandoned
			}
			e.dispatcher.HandleSwapPeerTerminal(ev.OrderID, kind)
		}

		// A chapter-end cancel (dispatch.IsChapterEndCancel: a dissolved dig, a
		// failed leg) re-drives its compound so the terminal arm can return the
		// parent to the acquiring set. Other teardowns end the compound; a
		// re-drive on every child cancel raced an operator cancel to `failed`
		// (TestCompound_CancelParentWhileChildInFlight).
		if e.dispatcher != nil && dispatch.IsChapterEndCancel(ev.Reason) {
			if order, err := e.db.GetOrder(ev.OrderID); err == nil && order.ParentOrderID != nil {
				parentID := *order.ParentOrderID
				e.loops.spawn(func() {
					if err := e.dispatcher.AdvanceCompoundOrder(parentID); err != nil {
						e.logFn("engine: advance dissolved compound %d after leg %d cancelled: %v",
							parentID, ev.OrderID, err)
					}
				})
			}
		}
		// The commonest way a bin is stranded: a robot is carrying it and the
		// order is cancelled out from under it.
		e.inferStrandedTransitBin(ev.OrderID)
		e.returnSetDownBins(ev.OrderID)
	}, EventOrderCancelled)

	// ── Audit-only subscriptions ────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderReceivedEvent]) {
		ev := evt.Payload
		e.logFn("engine: order %d received from %s: %s %s -> %s", ev.OrderID, ev.StationID, ev.OrderType, ev.PayloadCode, ev.DeliveryNode)
		e.db.AppendAudit("order", ev.OrderID, "received", "", fmt.Sprintf("%s %s from %s", ev.OrderType, ev.PayloadCode, ev.StationID), "system")
	}, EventOrderReceived)

	// Bin contents changes: audit
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
		ev := evt.Payload
		e.db.AppendAudit("bin", ev.BinID, string(ev.Action), "", fmt.Sprintf("payload=%s node=%d", ev.PayloadCode, ev.NodeID), "system")
	}, EventBinUpdated)

	// Node updates: audit
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, NodeUpdatedEvent]) {
		ev := evt.Payload
		e.db.AppendAudit("node", ev.NodeID, ev.Action, "", ev.NodeName, "system")
	}, EventNodeUpdated)

	// ── CMS transaction logging ────────────────────────────────────
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
		ev := evt.Payload
		// Either real end books, and CMS is the one subscriber that reads it
		// so: an intermediate dropoff carries FromNodeID _TRANSIT (or 0, the
		// unknown-source degradation) and a real ToNodeID, and material arriving
		// in a tagged storeroom is what an inventory ledger wants to hear.
		// BuildMovementTransactions writes no row for a zero end.
		// PIN: TestCMSEndToEnd_AnIntermediateDropoffBooksItsArrival
		if ev.Action == BinActionMoved && (ev.FromNodeID != 0 || ev.ToNodeID != 0) {
			e.RecordMovementTransactions(ev)
		}
	}, EventBinUpdated)

	// CMS posting queue: recorded rows become a pending posting for the
	// middleware. The poster is nil unless cms.base_url is configured. This
	// runs on the emitting goroutine and only writes: the send happens on the
	// poster's own loop, woken by the doorbell this rings.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, CMSTransactionEvent]) {
		if e.cmsPoster == nil {
			return
		}
		// The filter is cms.Postable, beside the source-type vocabulary, so a
		// new type forces the decision there in the same edit: a type it refuses
		// writes cms_transactions rows that never reach CMS. Movements and
		// clears pass.
		// PIN: TestCMSPostingSubscriber_QueuesMovementsAndFiltersCorrections
		postable := make([]*cms.Transaction, 0, len(evt.Payload.Transactions))
		for _, t := range evt.Payload.Transactions {
			if t != nil && cms.Postable(t.SourceType) {
				postable = append(postable, t)
			}
		}
		if len(postable) == 0 {
			return
		}
		if err := e.cmsPoster.Enqueue(postable); err != nil {
			// The rows ARE recorded — they just have no posting. Not counted as
			// a build failure, because unlike that case this loss is visible:
			// the transactions sit with posting_id NULL, which the health
			// surface counts as unposted and names as a failing subscriber.
			e.logFn("engine: queue %d cms transactions for posting: %v — "+
				"they are recorded but unqueued", len(postable), err)
		}
	}, EventCMSTransaction)

	// Fulfillment scanner triggers, for the high-volume signals. Each only wakes
	// the scanner's one worker (fulfillment.Scanner.Trigger: a one-slot wake
	// that takes no lock), so a burst during a pass makes one more pass and the
	// emitter does not block; emitters emit after their write commits.
	// PIN: TestScanWorker_NTriggersDuringAPassMakeOneMorePass
	triggerFulfillment := func(Event) {
		if e.fulfillment != nil {
			e.fulfillment.Trigger()
		}
	}
	e.Events.SubscribeTypes(triggerFulfillment, EventBinUpdated)
	e.Events.SubscribeTypes(triggerFulfillment, EventOrderCompleted)
	e.Events.SubscribeTypes(triggerFulfillment, EventOrderCancelled)
	e.Events.SubscribeTypes(triggerFulfillment, EventOrderFailed)
	// A skip frees its order's reservations and lane occupancy in the status
	// write's transaction (store/orders.go, reservations.ReleaseByOrder), as a
	// cancel does, so an order parked on that occupancy is re-driven on the
	// event. The lane-gate evaluator subscribes to the same four terminals
	// (wiring_lane_gate.go).
	e.Events.SubscribeTypes(triggerFulfillment, EventOrderSkipped)
	// EventBinEnteredTransit is the slot-vacancy signal: a pickup that moves a
	// bin to _TRANSIT frees its source slot, which can unblock a queued order
	// that drops there, without waiting for the lifting order to complete.
	e.Events.SubscribeTypes(triggerFulfillment, EventBinEnteredTransit)
	// NOTE: a seventh trigger — EventBlockCompleted — is deliberately registered
	// further down, immediately after the handleBlockCompleted subscription,
	// because it must observe the mouth row that handler releases. See there.

	// Per-block completion: a pickup moves its cart to _TRANSIT, a dropoff
	// mid-order or into a lane lands its cart (handleBlockCompleted), routed by
	// what the order's record says each block was sent to do.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BlockCompletedEvent]) {
		e.handleBlockCompleted(evt.Payload)
	}, EventBlockCompleted)

	// A store the tiered-entry gate parked waits on a deeper store's dropoff:
	// handleStoreBlockCompleted deletes that order's inbound mouth row and the
	// gate stops counting it (dispatch's stillComingToLane), so this trigger
	// re-scans then. It must stay after the handleBlockCompleted subscription:
	// the bus runs subscribers in registration order (protocol/eventbus).
	// PIN: TestSubscriberCensus
	e.Events.SubscribeTypes(triggerFulfillment, EventBlockCompleted)

	// Lane mouth gate: release the order's hold on the lane its bin just left,
	// at the lift, when the bin leaves its slot: the robot carrying it is still
	// in the lane (HandleTransitForLaneGate says why; a no-op when no rows are
	// held). PIN: TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinEnteredTransitEvent]) {
		if e.dispatcher == nil {
			return
		}
		e.dispatcher.HandleTransitForLaneGate(evt.Payload.OrderID, evt.Payload.FromNodeID)
	}, EventBinEnteredTransit)

	// Resume: the parent left reshuffling for pending, so it gets its one
	// acquire at once (the periodic pass is up to a minute away). The station
	// hears each step from its write (store queueTellTx): pending, then queued
	// or dispatched. The acquire takes the scan lock and a resume can be
	// emitted under it, so it runs after the emitter (after.go).
	// PIN: TestDoorPin_AResumeInsideTheScanLockDoesNotFreezeCore
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderResumedEvent]) {
		if e.fulfillment == nil {
			return
		}
		ev := evt.Payload
		e.after.later(func() { e.resumeAcquire(ev) })
	}, EventOrderResumed)

	// UOP-threshold replenishment: the monitor orders a refill when a
	// monitored (loader, payload) drops below its threshold. Pile levels
	// arrive through OnBucketApplied from messaging; bin updates through this
	// subscription, so consume ticks and loader bin moves both re-evaluate.
	if e.thresholdMonitor != nil {
		// Both checks can fire a loader's refill, whose acquire takes the scan
		// lock, and a bin update or a complex door's OrderReceived can be
		// emitted under it, so each runs after the emitter (after.go).
		// PIN: TestDoorPin_ABinUpdateInsideTheScanLockDoesNotFreezeCore
		eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
			ev := evt.Payload
			e.after.later(func() { e.thresholdMonitor.handleBinUpdated(ev) })
		}, EventBinUpdated)

		// A manual swap request (a complex order) for a payload the ledger reads
		// as fully stocked is a contradiction: log it, chip it, and re-read. The
		// stocked-ledger gate and a per-payload throttle keep it quiet.
		eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderReceivedEvent]) {
			if evt.Payload.OrderType == protocol.OrderTypeComplex {
				payload := evt.Payload.PayloadCode
				e.after.later(func() { e.thresholdMonitor.NoteSwapRequestContradiction(payload) })
			}
		}, EventOrderReceived)
	}

	// Sourceability: a bin move changes the available pool and a new order
	// changes reservations; both funnel through the payload-to-styles index
	// into one debounced recompute. Order events with no payload are covered
	// by the coincident bin events and the periodic full recompute.
	if e.sourceabilityMonitor != nil {
		eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinUpdatedEvent]) {
			e.sourceabilityMonitor.onPayloadChanged(evt.Payload.PayloadCode)
		}, EventBinUpdated)
		eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderReceivedEvent]) {
			e.sourceabilityMonitor.onPayloadChanged(evt.Payload.PayloadCode)
		}, EventOrderReceived)
	}
	// Grace-expiry: poller detected a faulted order whose grace period expired
	// without fleet recovery. Best-effort cancel at RDS, then local fail.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, GraceExpiredEvent]) {
		e.handleGraceExpired(evt.Payload)
	}, EventGraceExpired)

	// Email alerts. Subscribers are always registered, so enabling them at
	// runtime needs no restart; each checks Enabled() when it runs. A fault
	// alert waits faultBufferDuration and a recovery inside it cancels it;
	// fail and grace-expiry alerts go at once. The cleared email replies to
	// the fault's Message-ID, so clients thread them.

	type faultSentInfo struct {
		messageID string
		sentAt    time.Time
		robotID   string
		edgeUUID  string
		stationID string
	}

	var faultTimersMu lockcheck.Mutex[lockorder.FaultTimers]
	faultTimers := make(map[int64]*time.Timer)

	var faultSentMu lockcheck.Mutex[lockorder.FaultSent]
	faultSent := make(map[int64]faultSentInfo)

	// An order must stay faulted this long before its alert is sent.
	const faultBufferDuration = 3 * time.Minute

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFaultedEvent]) {
		if !e.notifier.Enabled() {
			return
		}
		ev := evt.Payload
		robotID := lookupRobotID(e, ev.OrderID)

		faultTimersMu.Lock()
		if existing, ok := faultTimers[ev.OrderID]; ok {
			existing.Stop()
		}
		faultTimers[ev.OrderID] = time.AfterFunc(faultBufferDuration, func() {
			faultTimersMu.Lock()
			delete(faultTimers, ev.OrderID)
			faultTimersMu.Unlock()

			msgID := notify.GenerateMessageID(fmt.Sprintf("fault-%d", ev.OrderID))
			_ = e.notifier.SendWithHeaders(
				notify.FaultSubject(robotID),
				notify.FaultAlert(ev.OrderID, ev.EdgeUUID, ev.StationID, ev.Reason, robotID),
				notify.WithMessageID(msgID),
			)

			faultSentMu.Lock()
			faultSent[ev.OrderID] = faultSentInfo{
				messageID: msgID,
				sentAt:    time.Now(),
				robotID:   robotID,
				edgeUUID:  ev.EdgeUUID,
				stationID: ev.StationID,
			}
			faultSentMu.Unlock()
		})
		faultTimersMu.Unlock()
	}, EventOrderFaulted)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFaultedRecoveredEvent]) {
		if !e.notifier.Enabled() {
			return
		}
		ev := evt.Payload
		robotID := ev.RobotID
		if robotID == "" {
			robotID = lookupRobotID(e, ev.OrderID)
		}

		faultTimersMu.Lock()
		if existing, ok := faultTimers[ev.OrderID]; ok {
			existing.Stop()
			delete(faultTimers, ev.OrderID)
		}
		faultTimersMu.Unlock()

		var opts []notify.SendOption
		var timeFaulted string
		var subject string
		threaded := false

		faultSentMu.Lock()
		if info, ok := faultSent[ev.OrderID]; ok {
			d := time.Since(info.sentAt).Round(time.Second)
			timeFaulted = fmt.Sprintf("%d m %d s", int(d.Minutes()), int(d.Seconds())%60)
			opts = []notify.SendOption{
				notify.WithInReplyTo(info.messageID),
				notify.WithReferences(info.messageID),
				notify.WithMessageID(notify.GenerateMessageID(fmt.Sprintf("cleared-%d", ev.OrderID))),
			}
			// The subject is the FAULT's, replied-to: subject-grouping clients
			// fold "Re: X" under "X" even where the header chain alone would
			// not. The stored robotID is the one the fault email's subject
			// was built from, so the reply subject matches it exactly.
			subject = notify.ReplySubject(notify.FaultSubject(info.robotID))
			threaded = true
			delete(faultSent, ev.OrderID)
			if ev.EdgeUUID == "" {
				ev.EdgeUUID = info.edgeUUID
			}
			if ev.StationID == "" {
				ev.StationID = info.stationID
			}
		}
		faultSentMu.Unlock()

		// No fault email was sent for this order (it recovered inside the
		// buffer, or began before the notifier was enabled), so there is
		// nothing to clear. Known limit: faultSent is in memory, so a restart
		// between the fault email and the recovery also suppresses the clear
		// (TestCoreRestart_AFaultInsideItsAlertBufferIsStillMailed, a red pin).
		if !threaded {
			return
		}

		body := notify.FaultClearedAlert(ev.OrderID, ev.EdgeUUID, ev.StationID, robotID, timeFaulted)
		go func() { _ = e.notifier.SendWithHeaders(subject, body, opts...) }()
	}, EventOrderFaultedRecovered)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		if !e.notifier.Enabled() {
			return
		}
		ev := evt.Payload
		robotID := lookupRobotID(e, ev.OrderID)
		subject, body := notify.FailSubject(robotID), notify.FailAlert(ev.OrderID, ev.EdgeUUID, ev.StationID, ev.ErrorCode, ev.Detail, robotID)
		go func() { _ = e.notifier.Send(subject, body) }()
	}, EventOrderFailed)

	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, GraceExpiredEvent]) {
		if !e.notifier.Enabled() {
			return
		}
		ev := evt.Payload
		robotID := lookupRobotID(e, ev.OrderID)
		body := notify.GraceExpiredAlert(ev.OrderID, ev.VendorOrderID, robotID)
		go func() { _ = e.notifier.Send(notify.GraceExpiredSubject(), body) }()
	}, EventGraceExpired)

	// Lane-gate release evaluator: after every handler that releases a mouth
	// row (handleBlockCompleted on a dropoff, the bin-transit handler on a
	// pickup), because the bus runs subscribers in registration order and the
	// evaluator must see those releases (wiring_lane_gate.go). What follows it
	// releases nothing.
	e.wireLaneGateHandlers()

	// ── Core's window pulls: stage 2's and the drain ────────────────────
	// After the completion handler above has applied the arrival, so a pull
	// reads the cart where it landed. Both handlers only read and spawn; each
	// event reads the loaders once and runs both pulls (readWindowPulls), and
	// the pulls themselves run on window_pulls.go's tracked goroutines.
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, BinEnteredTransitEvent]) {
		e.onWindowLeft(evt.Payload.FromNodeID)
	}, EventBinEnteredTransit)
	eventbus.SubscribeTyped(e.Events, func(evt eventbus.TypedEvent[EventType, OrderCompletedEvent]) {
		e.onWindowPullOrderCompleted(evt.Payload)
	}, EventOrderCompleted)
}

// resumeAcquire is a resumed compound parent's one acquire. Its station hears
// where the acquire landed from the write that put it there: a coordinated
// dispatch, a plain dispatch's ack and waybill, or the park's `queued`.
func (e *Engine) resumeAcquire(ev OrderResumedEvent) {
	e.fulfillment.AcquireOne(ev.OrderID)
}
