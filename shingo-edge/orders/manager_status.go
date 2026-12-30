package orders

import (
	"errors"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// HandleDeliveredNotice is the wire's order.delivered: the facts of the bin.
// They go on the row once (orders.WriteDelivery), and a repeat writes and runs
// nothing. They bind nothing: the carrier Core placed is bound by its landing
// (transit.bin_landed). A versioned order's status is Core's word: with its
// delivered already on the row the follow-ons run now, else when that word or
// Core's confirm lands (coreMoved), and an ended order runs none. A version-0
// order is delivered by this message. An order not found by UUID (a Core-admin
// order has no Edge row) raises the fallback event with the delivery node's
// dot-name, so the engine checks the node by name.
// PIN: TestDelivery_TheFollowOnsRunOnceAcrossARestart
func (m *Manager) HandleDeliveredNotice(p *protocol.OrderDelivered) error {
	order, err := m.db.GetOrderByUUID(p.OrderUUID)
	if err != nil {
		if p.BinID != nil && p.DeliveryNode != "" {
			m.emitter.EmitOrderDeliveredFallback(*p.BinID, p.DeliveryNode)
		}
		return fmt.Errorf("order %s not found: %w", p.OrderUUID, err)
	}
	status, wrote, err := m.db.WriteDelivery(order.ID, p.BinID, p.BinDestNode)
	if err != nil {
		log.Printf("orders: write the delivery of order %d: %v", order.ID, err)
	}
	if !versioned(order) {
		return m.deliverUnversioned(order, p.DeliveredAt.Format(time.RFC3339))
	}
	if wrote && status == StatusDelivered {
		if fresh, err := m.db.GetOrder(order.ID); err != nil {
			log.Printf("orders: delivered follow-ons for order %d: %v", order.ID, err)
		} else {
			m.deliveredFollowOns(fresh, false)
		}
	}
	if m.OnDeliveredMessage != nil {
		m.OnDeliveredMessage(order.ID, order.ProcessNodeID)
	}
	return nil
}

// deliverUnversioned moves a version-0 order to delivered, and confirms one
// that confirms itself.
func (m *Manager) deliverUnversioned(order *orders.Order, statusDetail string) error {
	if err := m.lifecycle.Transition(order.ID, StatusDelivered, statusDetail); err != nil {
		return err
	}
	if order.AutoConfirm {
		m.DebugLog.Log("auto-confirm: id=%d uuid=%s qty=%d", order.ID, order.UUID, order.Quantity)
		return m.ConfirmDelivery(order.ID, order.Quantity)
	}
	return nil
}

// HandleDispatchReply processes an inbound reply from central dispatch.
func (m *Manager) HandleDispatchReply(orderUUID, replyType, waybillID, eta, statusDetail string) error {
	m.DebugLog.Log("dispatch reply: uuid=%s type=%s", orderUUID, replyType)
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", orderUUID, err)
	}

	// With a version a reply writes no status (CoreWord): the toast and the
	// reorder holds are the applier's. The waybill keeps its facts below.
	if versioned(order) {
		switch replyType {
		case ReplyAck, ReplyQueued, ReplyDelivered, ReplyError, ReplySkipped, ReplyStaged, ReplyCancelled:
			m.DebugLog.Log("dispatch reply: uuid=%s type=%s writes no status (version %d)", orderUUID, replyType, order.CoreVersion)
			return nil
		}
	}
	switch replyType {
	case ReplyAck:
		return m.mirrorTransition(order.ID, StatusAcknowledged, statusDetail)
	case ReplyWaybill:
		// No robot through this door: the stored one is left as it is. The
		// wire's waybill comes through HandleWaybill, which carries it.
		return m.applyWaybill(order, waybillID, "", eta)
	case ReplyQueued:
		return m.mirrorTransition(order.ID, StatusQueued, statusDetail)
	case ReplyUpdate:
		// The ETA only; waybill_id is left as it is.
		if eta != "" {
			if err := m.db.UpdateOrderETA(order.ID, eta); err != nil {
				return err
			}
		}
		return nil
	case ReplyDelivered:
		// A dispatch reply is not an order.delivered: no bin id and no notice
		// (those ride the OrderDelivered envelope).
		return m.deliverUnversioned(order, statusDetail)
	case ReplyError:
		// Each end's hold is written before the end, whose completion runs
		// the keeper (engine kickKeepSpot), so the keeper reads it.
		if !IsTerminal(order.Status) {
			m.holdFailedAt(order, statusDetail)
		}
		return m.TransitionOrder(order.ID, StatusFailed, statusDetail)
	case ReplySkipped:
		// "The work was never needed", not a failure: the status and a
		// keep-staged refill's retry. The node task's advance and note are
		// HandleSkipped's.
		if !IsTerminal(order.Status) {
			m.holdSkippedAt(order, statusDetail)
		}
		return m.TransitionOrder(order.ID, StatusSkipped, statusDetail)
	case ReplyStaged:
		return m.mirrorTransition(order.ID, StatusStaged, statusDetail)
	case ReplyCancelled:
		// A cancel this station did not ask for is announced; "did not ask"
		// is read off the status before the mirror moves it, since AskCancel
		// ends the station's own here before Core echoes it. One toast per
		// dead swap (swapEndTold).
		// PIN: TestHandleDispatchReply_Cancelled, TestHandleDispatchReply_CancelledEchoOfOwnAbort, TestHandleDispatchReply_OneToastPerDeadSwap
		// The hold is per cancel, the toast per swap.
		wasLive := !IsTerminal(order.Status)
		if wasLive {
			m.holdCancelledAt(order, statusDetail)
		}
		if err := m.mirrorTransition(order.ID, StatusCancelled, statusDetail); err != nil {
			return err
		}
		if wasLive && !m.swapEndTold(order) {
			m.emitter.EmitOrderCancelledByCore(order.ID, order.UUID, order.OrderType, statusDetail)
		}
		return nil
	default:
		return fmt.Errorf("unknown reply type: %s", replyType)
	}
}

// HandleCancelledNotice is the wire's order.cancelled. For an order whose
// status is Core's versioned word it writes no status of its own: Core's tell
// wrote the status, its toast and its hold, and a bin the order left short of
// its last drop is Core's to take home. For an older Core's order it is the
// cancelled reply, as it always was. Either way Core's word on who cancelled
// then settles the hold the end wrote (settleCancelHold). Core queues the
// notice after the versioned tell, so the tell's hold should be there to
// settle; a notice that lands first finds none, and the retry stands.
func (m *Manager) HandleCancelledNotice(p *protocol.OrderCancelled) error {
	order, err := m.db.GetOrderByUUID(p.OrderUUID)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", p.OrderUUID, err)
	}
	if versioned(order) {
		m.settleCancelHold(order.ID, p)
		return nil
	}
	if err := m.HandleDispatchReply(p.OrderUUID, ReplyCancelled, "", "", p.Reason); err != nil {
		return err
	}
	m.settleCancelHold(order.ID, p)
	return nil
}

// HandleWaybill is the wire's order.waybill: the vendor order, the robot Core
// assigned and the ETA, then the mirror's move to in_transit. For a plain
// order Core sends one at dispatch, which names no robot yet, and one on the
// robot's first assignment, which names it; a complex order gets only the
// second.
func (m *Manager) HandleWaybill(p *protocol.OrderWaybill) error {
	m.DebugLog.Log("dispatch reply: uuid=%s type=%s robot=%s", p.OrderUUID, ReplyWaybill, p.RobotID)
	order, err := m.db.GetOrderByUUID(p.OrderUUID)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", p.OrderUUID, err)
	}
	return m.applyWaybill(order, p.WaybillID, p.RobotID, p.ETA)
}

// applyWaybill is a waybill's two writes: the waybill row (one statement,
// the robot only when one is named) and the mirror's move to in_transit.
func (m *Manager) applyWaybill(order *orders.Order, waybillID, robotID, eta string) error {
	if err := m.db.UpdateOrderWaybill(order.ID, waybillID, robotID, eta); err != nil {
		return err
	}
	if versioned(order) {
		// The waybill is not a status: Core tells dispatched and in_transit
		// from the writes that set them.
		return nil
	}
	return m.mirrorTransition(order.ID, StatusInTransit, fmt.Sprintf("waybill %s, ETA %s", waybillID, eta))
}

// swapEndTold reports whether the order's swap sibling (the Edge's own link)
// was already cancelled or failed, which told the station the swap is dead. A
// skipped or finished sibling told it nothing. No link, or an unreadable
// sibling, is false: the station is told, as it would be with no pair at all.
// PIN: TestHandleDispatchReply_APartnerThatToldNobodyDoesNotHideTheCancel
func (m *Manager) swapEndTold(order *orders.Order) bool {
	if order.SiblingOrderID == nil {
		return false
	}
	sib, err := m.db.GetOrder(*order.SiblingOrderID)
	return err == nil && sib != nil && (sib.Status == StatusCancelled || sib.Status == StatusFailed)
}

// mirrorJumpDetail prefixes the order_history detail written when the mirror
// had to jump. A count is taken on it (detail LIKE 'MIRROR JUMP%'), so it is
// one constant.
const mirrorJumpDetail = "MIRROR JUMP"

// expectedMirrorJumps are the forward jumps a version-0 Core never announces,
// each with why its silence is intended: the steps between are pure
// transitions in Core's dispatch.LifecycleService, which pushes only its
// actionMap's actions. A versioned Core tells every status it writes and its
// words never come here (CoreWord). A jump row is a ticket queue: a jump not
// listed is recorded as a MIRROR JUMP naming the step that did not notify, and
// a queue never empty for expected reasons stops being read. An entry claims
// Core means the silence: it is expected on a status Core passes through, not
// on one the Edge is parked in ({reshuffling, queued} carries fireResumed).
// PIN: TestExpectedMirrorJumps_OnlySilenceWhatCoreNeverAnnounced
var expectedMirrorJumps = map[[2]protocol.Status]string{
	{protocol.StatusPending, protocol.StatusAcknowledged}:     "the steps between are pending->dispatched (or pending->queued->dispatched, with the park told by its own push), pure transitions with no actionMap entry: the Edge is told the outcome, the ack, rather than the scheduling",
	{protocol.StatusReshuffling, protocol.StatusAcknowledged}: "the steps between are reshuffling->pending->dispatched: a parent whose dig was dissolved goes back to the ladder's start and gets its one acquire, and its ack is the news",
}

// mirrorTransition applies a status Core has already reached: every caller is
// a Core-authored report (an ack, a waybill, a staged, a cancel), and the Edge
// mirrors Core. A forward jump (reachable, not adjacent: a missed message) is
// taken in one move and recorded, as a MIRROR JUMP ticket naming the gap or as
// an expected catch-up (expectedMirrorJumps). Backward and impossible stay
// refused: nothing is reachable from a terminal, and a status Core could not
// have reached is a bug in the sender, not a gap in the wire.
// PIN: TestMirrorFollowsCore_ForwardJumpLandsAndAlarms, TestMirrorFollowsCore_BackwardAndImpossibleStayRefused
func (m *Manager) mirrorTransition(orderID int64, target protocol.Status, detail string) error {
	err := m.TransitionOrder(orderID, target, detail)
	if err == nil || !errors.Is(err, ErrInvalidTransition) {
		return err
	}
	order, gErr := m.db.GetOrder(orderID)
	if gErr != nil || order == nil {
		return err
	}
	if !protocol.IsForwardJump(order.Status, target) {
		return err // backward, or somewhere Core could not have got to
	}
	// An expected jump moves the same way and does not ticket.
	if why, expected := expectedMirrorJumps[[2]protocol.Status{order.Status, target}]; expected {
		caught := fmt.Sprintf("mirror caught up %s->%s (expected: %s). %s",
			order.Status, target, why, detail)
		m.DebugLog.Log("orders: mirror caught up order %d %s->%s — expected silence: %s",
			orderID, order.Status, target, why)
		return m.lifecycle.ForceTransition(orderID, target, caught)
	}
	jump := fmt.Sprintf("%s %s->%s: a notification was skipped; Core is already at %s. %s",
		mirrorJumpDetail, order.Status, target, target, detail)
	log.Printf("orders: MIRROR JUMP order %d %s->%s — the Edge was never told about the step(s) "+
		"between, so it is catching up to Core in one move. Find the transition that does not "+
		"notify: %s", orderID, order.Status, target, detail)
	return m.lifecycle.ForceTransition(orderID, target, jump)
}

// ApplyCoreStatusSnapshot reconciles a local order with Core's status. A row
// that has already ended is left as it ended. A snapshot with a version goes
// through the applier as the live word does (CoreWord), as a reconcile; a
// version-0 snapshot takes LifecycleService.ApplyCoreStatusSnapshot's arms.
func (m *Manager) ApplyCoreStatusSnapshot(snapshot protocol.OrderStatusSnapshot) error {
	m.lifecycle.debug = m.DebugLog
	if snapshot.Found && snapshot.Version > 0 {
		detail := "startup reconciliation with core"
		if snapshot.ErrorDetail != "" && IsTerminal(protocol.Status(snapshot.Status)) {
			detail = snapshot.ErrorDetail
		}
		return m.ApplyCoreWord(snapshot.OrderUUID, CoreWord{
			Status:            protocol.Status(snapshot.Status),
			Version:           snapshot.Version,
			Detail:            detail,
			QueueReason:       snapshot.QueueReason,
			QueueCode:         snapshot.QueueCode,
			HasFault:          true,
			FaultSince:        snapshot.FaultSince,
			FaultDeadline:     snapshot.FaultDeadline,
			FaultNoticeAfterS: snapshot.FaultNoticeAfterS,
			FaultRef:          encodeSnapshotFaultRef(snapshot.FaultRef),
			Reconcile:         true,
		})
	}
	return m.lifecycle.ApplyCoreStatusSnapshot(snapshot)
}

// ApplyCoreStatus is a version-0 Core's status mapping on the live path
// (LifecycleService.ApplyCoreStatus has the arms).
func (m *Manager) ApplyCoreStatus(order *orders.Order, coreStatus protocol.Status, detail string) error {
	m.lifecycle.debug = m.DebugLog
	return m.lifecycle.ApplyCoreStatus(order, coreStatus, detail)
}

// HandleCoreStatusPush is the live entry of a version-0 Core's status mapping:
// the messaging layer's EdgeHandler.HandleOrderUpdate calls it with Core's
// pushed status, after its own queue-reason and ETA writes.
func (m *Manager) HandleCoreStatusPush(orderUUID string, coreStatus protocol.Status, detail string) error {
	m.DebugLog.Log("core status push: uuid=%s status=%s", orderUUID, coreStatus)
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", orderUUID, err)
	}
	return m.ApplyCoreStatus(order, coreStatus, detail)
}

// HandleSkipped is Core's order.skipped: the work was never needed (Core's
// dispatch.LifecycleService.Skip; a complex order whose every pickup node was
// empty is no_source_bin). In order:
//
//  1. The row goes to skipped, forced (a version-0 order only: a versioned
//     order's status is Core's word).
//  2. A changeover node task linked to the order (either leg) advances to the
//     state a successful run would have left (skippedTerminalState), so the
//     changeover moves on with no one stepping in.
//  3. The task's skip_note gets a chip's sentence (formatSkipNote), not a red
//     toast.
//
// A repeated skip writes the same values again.
func (m *Manager) HandleSkipped(orderUUID, errorCode, detail string) error {
	m.DebugLog.Log("dispatch reply: uuid=%s type=skipped code=%s", orderUUID, errorCode)
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", orderUUID, err)
	}
	// Forced: Core's skip overrides a row the ack already moved past the
	// skippable statuses (acknowledged -> skipped is no transition), and the
	// override is logged.
	// PIN: TestHandleSkipped_OverridesAcknowledged
	if order.Status != StatusSkipped && !IsValidTransition(order.Status, StatusSkipped) {
		log.Printf("orders: core-driven skip overriding local status: uuid=%s old=%s -> skipped detail=%q",
			order.UUID, order.Status, detail)
	}
	m.lifecycle.debug = m.DebugLog
	// With a version the status is Core's word (CoreWord); this message
	// keeps only the node task's work.
	if !versioned(order) {
		if err := m.lifecycle.ForceTransition(order.ID, StatusSkipped, detail); err != nil {
			return err
		}
	}
	task, _, terr := m.db.FindChangeoverNodeTaskByOrderID(order.ID)
	if terr != nil || task == nil {
		// Not a changeover-linked order — nothing more to advance.
		return nil
	}
	postState := skippedTerminalState(task, order.ID)
	if err := m.db.UpdateChangeoverNodeTaskState(task.ID, postState); err != nil {
		log.Printf("orders: advance node task %d to %s on skip: %v", task.ID, postState, err)
	}
	note := formatSkipNote(task, order.ID, errorCode, detail)
	if err := m.db.SetChangeoverNodeTaskSkipNote(task.ID, note); err != nil {
		log.Printf("orders: set skip_note on node task %d: %v", task.ID, err)
	}
	return nil
}

// skippedTerminalState picks the node-task state a successful run of the
// skipped order would have left, as the engine's completion chain does:
//
//   - evac leg (OldMaterialReleaseOrderID == orderID): line_cleared
//   - otherwise (the supply leg, NextMaterialOrderID): released
func skippedTerminalState(task *processes.NodeTask, orderID int64) domain.NodeTaskState {
	if task.OldMaterialReleaseOrderID != nil && *task.OldMaterialReleaseOrderID == orderID {
		return domain.NodeTaskLineCleared
	}
	return domain.NodeTaskReleased
}

// formatSkipNote builds the chip's short sentence; the full detail is in the
// log. It names the leg that was skipped, and only the evac's missing bin is
// "at <node>" (the line's); a supply's is at its source.
// PIN: TestFormatSkipNote
func formatSkipNote(task *processes.NodeTask, orderID int64, errorCode, detail string) string {
	leg := "order"
	switch {
	case task.OldMaterialReleaseOrderID != nil && *task.OldMaterialReleaseOrderID == orderID:
		leg = "evac"
	case task.NextMaterialOrderID != nil && *task.NextMaterialOrderID == orderID:
		leg = "supply"
	}
	if errorCode == "no_source_bin" {
		if leg == "evac" {
			return "evac skipped: bin missing at " + task.NodeName
		}
		return leg + " skipped: no bin at its source"
	}
	return leg + " skipped: " + detail
}
