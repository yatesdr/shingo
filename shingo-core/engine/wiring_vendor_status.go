// wiring_vendor_status.go — Fleet status change handling.
//
// handleVendorStatusChange maps vendor state strings to ShinGo order
// status, writes the transition to the DB, and emits the appropriate
// edge notifications (waybill on first robot assignment, status update,
// staged notification). On terminal states it dispatches to the
// delivery / failure / cancel handlers.

package engine

import (
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch"
	"shingocore/dispatch/eta"
	"shingocore/fleet"
	"shingocore/store/orders"
)

func (e *Engine) handleVendorStatusChange(ev OrderStatusChangedEvent) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		e.logFn("engine: get order %d for status change: %v", ev.OrderID, err)
		return
	}

	// Compute effective robot ID (handles Case D: preserves existing robot when event has empty robotID)
	effectiveRobotID := order.RobotID
	if ev.RobotID != "" {
		effectiveRobotID = ev.RobotID
	}

	// First robot assignment: send waybill only (no DB write here - Option C)
	if ev.RobotID != "" && order.RobotID == "" && !order.StationUnaware {
		if err := e.sendToEdge(protocol.TypeOrderWaybill, order.Requester(), &protocol.OrderWaybill{
			OrderUUID: order.EdgeUUID,
			WaybillID: order.VendorOrderID,
			RobotID:   ev.RobotID,
		}); err != nil {
			e.logFn("engine: waybill: %v", err)
		}
	}

	newStatus := protocol.Status(e.fleet.MapState(ev.NewStatus))
	if newStatus == order.Status {
		// Idempotent path: the status is unchanged, but the vendor state still
		// moved and is recorded. A complex release marks the order in_transit
		// itself, so the fleet's WAITING -> RUNNING after it maps to the status
		// the order already has, and skipping the write left vendor_state WAITING.
		// PIN: TestVendorStatus_RunningAfterReleaseRecordsVendorState
		if ev.NewStatus != order.VendorState {
			if err := e.db.UpdateOrderVendor(order.ID, order.VendorOrderID, ev.NewStatus, effectiveRobotID); err != nil {
				e.logFn("engine: update order %d vendor state: %v", order.ID, err)
			}
			return
		}
		if effectiveRobotID != order.RobotID {
			if err := e.db.UpdateOrderRobotID(order.ID, effectiveRobotID); err != nil {
				e.logFn("engine: update order %d robot: %v", order.ID, err)
			}
		}
		return
	}

	// Route through the typed lifecycle method for the mapped ShinGo status. A
	// terminal vendor state never reaches MarkInTransit/MarkStaged: the mapping
	// (rds.OrderState.CoreStatus) sends FINISHED to delivered and STOPPED to
	// cancelled. The vendor terminal checks (e.fleet.IsTerminalState) only
	// decide whether the post-mapping switch, which dispatches Cancel/Fail, runs.
	lc := e.dispatcher.Lifecycle()

	// wasFaulted is captured BEFORE any transition runs: order.Status is the
	// pre-transition status here and the recovery branch is the only thing that
	// can tell a recovery from an ordinary transit row.
	now := clock.Now().UTC()
	wasFaulted := order.Status == dispatch.StatusFaulted
	// refused is the lifecycle turning down a non-terminal transition. Core then
	// has NOT moved the order, so nothing below may tell the station it did.
	var refused error

	// What the station hears beside the status. The status write tells the
	// station in its own transaction (store queueTellTx), so a refused write
	// tells nothing; this adds what only the fleet's report holds: its state as
	// the sentence, its robot, the ETA into in_transit (the route medians
	// cache), and the fault clock into faulted.
	tell := protocol.OrderUpdate{
		Detail:  fmt.Sprintf("fleet state: %s", ev.NewStatus),
		RobotID: effectiveRobotID,
	}
	if newStatus == dispatch.StatusInTransit {
		tell.ETA = eta.Stamp(e.etaCache, order.SourceNode, order.DeliveryNode)
	}

	switch newStatus {
	case dispatch.StatusInTransit:
		if wasFaulted {
			// Recovery: most faults end here, and they write the recovery row
			// (MarkFaultedRecovered), not "fleet reported in transit". The dwell
			// comes from the faulted history row, not orders.updated_at, which
			// UpdateOrderVendor below bumps on every poll.
			ref, since := e.latestFaultReason(order.ID)
			reason := protocol.FormatFaultSentence(
				protocol.FaultPhaseRecovered, ref, since, now, false)
			if err := lc.MarkFaultedRecovered(order, effectiveRobotID, ref, reason, tell); err != nil {
				e.logFn("engine: mark recovered order %d: %v", order.ID, err)
				refused = err
			}
			break
		}
		if err := lc.MarkInTransit(order, effectiveRobotID, "fleet", tell); err != nil {
			e.logFn("engine: mark in_transit order %d: %v", order.ID, err)
			refused = err
		}
	case dispatch.StatusStaged:
		if err := lc.MarkStaged(order, "fleet", tell); err != nil {
			e.logFn("engine: mark staged order %d: %v", order.ID, err)
			refused = err
		}
	case dispatch.StatusDelivered:
		// Move the carts to their drops first, then transition: MarkDelivered's
		// fireCompleted runs handleOrderCompleted synchronously, and its
		// completion net then finds nothing left to re-apply.
		e.handleOrderDelivered(order)
		if err := lc.MarkDelivered(order, "fleet", tell); err != nil {
			e.logFn("engine: mark delivered order %d: %v", order.ID, err)
		}
		// A compound child (a reshuffle, buried-bin or restock leg: restock
		// children deliver to a real lane slot) and an order Core redirected
		// home (dispatch.RedirectedHome) have nobody to file a receipt, so each
		// is confirmed at once, not by the reconciliation sweep. Idempotent: a
		// later receipt is a no-op (CompletedAt set).
		// PIN: TestCancelCensus_WhereEachBinEnds (its redirect rows end confirmed)
		if order.ParentOrderID != nil || dispatch.RedirectedHome(order) {
			if _, err := lc.ConfirmReceipt(order, order.Requester(), "auto_confirm_internal", 0); err != nil {
				e.logFn("engine: auto-confirm order %d: %v", order.ID, err)
			}
		}
	case dispatch.StatusAcknowledged:
		// No mapping produces acknowledged today: seerrds.MapState maps RDS
		// states to dispatched, in_transit, staged, delivered, faulted and
		// cancelled, and Core's vendor ladder starts at dispatched. Kept for a
		// future adapter that reports a distinct ACK phase.
		if err := lc.Acknowledge(order, "fleet"); err != nil {
			e.logFn("engine: acknowledge order %d: %v", order.ID, err)
			refused = err
		}
	case dispatch.StatusDispatched:
		// The dispatcher writes dispatched itself after backend.CreateOrder, and
		// the fleet's CREATED / TOBEDISPATCHED after it take the same-status
		// path above. Here Core is elsewhere and the fleet has gone back to an
		// unassigned state (a re-dispatch after RUNNING): Core does not move.
		// PIN: TestVendorStatus_UnassignedAfterRunningTellsTheStationNothing
		refused = fmt.Errorf("unexpected fleet-reported Dispatched, skipping")
	case dispatch.StatusFailed, dispatch.StatusCancelled:
		// Handled by the post-mapping switch below.
	case dispatch.StatusFaulted:
		// The fleet's reason rides ev.Snapshot. It is written as "Replanning"
		// because it is at the instant of faulting: the row records what was
		// true when written, and the live sentence is computed at read time.
		faultRef := faultRefFrom(ev.Snapshot, order)
		reason := protocol.FormatFaultSentence(
			protocol.FaultPhaseLive, faultRef, now, now, false)
		// The Edge board shows the sentence to an operator: the vendor's
		// "FAILED" names a state that mostly recovers on its own within seconds,
		// a word this design does not use about a live order. The fault clock
		// rides with it.
		tell.Detail = reason
		e.attachFaultFields(&tell, faultRef, now)
		if err := lc.MarkFaulted(order, effectiveRobotID, faultRef, reason, tell); err != nil {
			e.logFn("engine: mark faulted order %d: %v", order.ID, err)
			refused = err
		}
	default:
		// An unknown mapped status signals an adapter mismatch (seerrds.MapState
		// produces only the cases above): log and refuse, rather than bypass the
		// state machine or tell the station a status Core never wrote.
		// PIN: TestVendorStatus_UnmappedStateTellsTheStationNothing
		e.logFn("engine: unknown mapped status %q for order %d (vendor=%q); skipping write — adapter MapState may be out of sync with dispatch.Status* constants", newStatus, order.ID, ev.NewStatus)
		refused = fmt.Errorf("unknown mapped status %q", newStatus)
	}
	if err := e.db.UpdateOrderVendor(order.ID, order.VendorOrderID, ev.NewStatus, effectiveRobotID); err != nil {
		e.logFn("engine: update order %d vendor state: %v", order.ID, err)
	}
	// Do not announce a status Core refused. The station acts on what it is
	// told: told "staged" for an order Core still holds as dispatched, it
	// offers a release Core rejects on every tap. The vendor state is recorded
	// above; the station hears nothing it would have to unlearn.
	if refused != nil && !e.fleet.IsTerminalState(ev.NewStatus) {
		e.logFn("engine: order %d: fleet reports %s but Core refused %s -> %s; the station is not told (%v)",
			order.ID, ev.NewStatus, order.Status, newStatus, refused)
		return
	}

	// Send dedicated staged notification when robot is dwelling
	if newStatus == dispatch.StatusStaged {
		// First the row is settled against the fleet: a segment the fleet took
		// whose row write was lost puts the robot one wait past the row, and the
		// Edge must be told the wait the robot is at.
		e.dispatcher.SettleAtWait(order.ID)
		// And a station release Core holds while it settles is asked again
		// (dispatch/settle_hold.go), so the station is told where the robot is
		// after the fleet has been read.
		if e.dispatcher.HoldsUnsettledRelease(order) {
			e.dispatcher.RedriveUnsettledReleases(order.ID)
		}
		// And so is a redirect's send Core holds (dispatch/redirect_home.go).
		if dispatch.RedirectedHome(order) {
			e.dispatcher.RedriveRedirects(order.ID)
		}
		// And put the reason on the row for a station-owned wait: with no code,
		// cause or sentence it reads as an order nobody has evaluated. Only for
		// station waits: a lane wait is Core's, and the evaluator writes its own
		// specific cause when it refuses.
		stationWait, waitKind := e.dispatcher.MarkStationWaitIfOwned(order.ID)
		// And a lane wait is re-asked the moment the robot is there: for an
		// inbound dweller a cheap extra firing, for an outbound one (a dig leg
		// standing in the lane it lifted from) the primary trigger, since the
		// blocker's destination is chosen at exactly this moment on purpose.
		e.dispatcher.EvaluateWaitLaneForStagedOrder(order.ID)
		// AND A NODE THAT TURNS THE TABLE TURNS IT THE MOMENT THE ROBOT IS THERE:
		// one send, never a wait. Nothing at a node with no angle
		// (dispatch/table_turn_hold.go).
		if e.dispatcher.MayOweATableTurn(order) {
			e.dispatcher.RedriveTableTurns(order.ID)
		}
		if !order.StationUnaware {
			if err := e.sendToEdge(protocol.TypeOrderStaged, order.Requester(), &protocol.OrderStaged{
				OrderUUID:   order.EdgeUUID,
				Detail:      "robot dwelling at staging node",
				StationWait: stationWait,
				WaitKind:    waitKind,
			}); err != nil {
				e.logFn("engine: staged notification: %v", err)
			}
		}
	}

	// Non-terminal states are fully handled above — exit early.
	if !e.fleet.IsTerminalState(ev.NewStatus) {
		return
	}

	switch newStatus {
	case dispatch.StatusDelivered:
		// handleOrderDelivered already ran before MarkDelivered above so its
		// bin-movement happens before the action map's fireCompleted fires
		// EventOrderCompleted. Nothing left to do here for the delivery case.
	case dispatch.StatusFailed:
		e.handleFleetOrderFailed(order, ev.Detail)
	case dispatch.StatusCancelled:
		e.handleFleetOrderCancelled(order, ev.Snapshot)
	}
}

// handleVendorRobotChange records a robot the fleet moved an order to without
// changing its state (rds.Poller reportRobotSwap): orders.robot_id and a
// mission_events row for the mission's timeline. The status is not touched:
// this event is not a transition. The station is told by the write (store
// UpdateOrderRobotID queues the order.update in its transaction, status
// unchanged, version bumped). A report for a vendor order the Core order no
// longer runs (a redirect raced the poll) names another job's robot and is
// dropped.
// PIN: TestVendorRobotChange_WritesTheRobotAndNothingElse
func (e *Engine) handleVendorRobotChange(ev OrderRobotChangedEvent) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		e.logFn("engine: get order %d for robot change: %v", ev.OrderID, err)
		return
	}
	if protocol.IsTerminal(order.Status) || ev.RobotID == "" || ev.RobotID == order.RobotID ||
		ev.VendorOrderID != order.VendorOrderID {
		return
	}
	if err := e.db.UpdateOrderRobotID(order.ID, ev.RobotID); err != nil {
		e.logFn("engine: update order %d robot: %v", order.ID, err)
		return
	}
	e.logFn("engine: order %d: the fleet moved it from robot %s to %s (%s)",
		order.ID, ev.FromRobotID, ev.RobotID, ev.VendorState)
	e.recordMissionEvent(OrderStatusChangedEvent{
		OrderID:       order.ID,
		VendorOrderID: ev.VendorOrderID,
		OldStatus:     ev.VendorState,
		NewStatus:     ev.VendorState,
		RobotID:       ev.RobotID,
		Detail:        fmt.Sprintf("fleet robot: %s -> %s", ev.FromRobotID, ev.RobotID),
	})
}

// faultRefFrom builds the history-row reference for a fault: where the order
// was, and what the fleet said. Node and Payload are filled explicitly, since
// historyReason's default fires only for an empty ref and a ref carrying just
// a vendor code would lose where. The newest error is taken, by the rule a
// stop's reason uses (newestDistinctErrors): RDS keeps errors[] for the
// order's whole life, so Errors[0] would hand a second fault the first's
// reason.
func faultRefFrom(snap *fleet.OrderSnapshot, ord *orders.Order) protocol.TermRef {
	ref := protocol.TermRef{Node: ord.ProcessNode, Payload: ord.PayloadCode}
	if ref.Node == "" {
		ref.Node = ord.DeliveryNode
	}
	if snap != nil {
		if errs := newestDistinctErrors(snap.Errors); len(errs) > 0 {
			ref.VendorCode = errs[0].Code
			ref.VendorDesc = errs[0].Desc
		}
	}
	return ref
}

// attachFaultFields puts the fault clock on an outbound Edge update. The
// threshold is Core's config and rides along, so the Edge flips its own
// sentence as the clock passes it without owning the rule.
//
// A zero since means the faulted row could not be read. The clock fields are
// then omitted rather than sent as the zero time, which the Edge would render
// as a fault that started in year one.
func (e *Engine) attachFaultFields(update *protocol.OrderUpdate, ref protocol.TermRef, since time.Time) {
	noticeAfter := e.cfg.RDS.FaultNoticeAfter
	update.FaultNoticeAfterS = int(noticeAfter.Seconds())
	if !ref.Empty() {
		update.FaultRef = &ref
	}
	if since.IsZero() {
		return
	}
	deadline := since.Add(e.cfg.RDS.FaultGrace)
	update.FaultSince = &since
	update.FaultDeadline = &deadline
}

// latestFaultReason reads back the order's most recent faulted row for the ref
// the fleet gave and the instant the fault started.
//
// The DB is the source rather than the poller's memory because the poller has
// dropped its deadline entry by the time grace expires (rds/poller.go), and
// because poller memory does not survive a Core restart. A read failure or a
// missing row degrades to an empty ref and a zero time: the sentence then says
// less, which is correct, rather than nothing, which would lose the transition.
func (e *Engine) latestFaultReason(orderID int64) (protocol.TermRef, time.Time) {
	h, err := e.db.LatestOrderHistoryForStatus(orderID, dispatch.StatusFaulted)
	if err != nil {
		e.logFn("engine: read faulted row for order %d: %v", orderID, err)
		return protocol.TermRef{}, time.Time{}
	}
	if h == nil {
		return protocol.TermRef{}, time.Time{}
	}
	var ref protocol.TermRef
	if h.Ref != nil {
		ref = *h.Ref
	}
	return ref, h.CreatedAt
}

func (e *Engine) handleFleetOrderFailed(order *orders.Order, fleetDetail string) {
	detail := fleetDetail
	if detail == "" {
		detail = "fleet order failed"
	}
	if err := e.dispatcher.Lifecycle().Fail(order, order.Requester(), "fleet_failed", detail); err != nil {
		e.logFn("engine: fail order %d: %v", order.ID, err)
	}
}

func (e *Engine) handleFleetOrderCancelled(order *orders.Order, snap *fleet.OrderSnapshot) {
	// lifecycle.CancelOrder does the fleet cancel, the transition and the emit;
	// PreviousStatus is captured before the flip. Uncoded: a fleet stop reads
	// as cancelled, and every honest code buckets as failed (CancelCause). The
	// reason is what the fleet said (fleetStopReason), the one string that
	// reaches error_detail, the history row, the Edge and the partner leg.
	e.dispatcher.Lifecycle().CancelOrder(order, order.Requester(), fleetStopReason(snap),
		dispatch.CancelCause{})
}
func (e *Engine) handleGraceExpired(ev GraceExpiredEvent) {
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil {
		e.logFn("engine: grace-expiry: load order %d: %v", ev.OrderID, err)
		return
	}
	if protocol.IsTerminal(order.Status) {
		e.logFn("engine: grace-expiry: order %d already terminal (%s), skipping", order.ID, order.Status)
		return
	}

	// Fail locally first, so grace_timeout is the recorded terminal cause: a
	// vendor cancel first could let the poller see the RDS STOP and cancel the
	// order before this lands. Once locally terminal, the poller's echo no-ops
	// on CancelOrder's terminality guard. The faulted history row carries the
	// fleet's reason onto the terminal row (the poller has dropped its entry).
	ref, since := e.latestFaultReason(order.ID)
	detail := protocol.FormatFaultSentence(
		protocol.FaultPhaseGaveUp, ref, since, clock.Now().UTC(), true)
	if err := e.dispatcher.Lifecycle().FailWithRef(order, order.Requester(),
		string(protocol.TermGraceTimeout), detail, ref); err != nil {
		e.logFn("engine: grace-expiry fail order %d: %v", order.ID, err)
	}

	// Best-effort stop at the fleet vendor (the order is already locally
	// terminal). RDS may be unreachable; the local fail above stands regardless.
	if err := e.fleet.CancelOrder(order.VendorOrderID); err != nil {
		e.logFn("engine: terminate order %d (RDS %s): %v", order.ID, order.VendorOrderID, err)
	}
}
