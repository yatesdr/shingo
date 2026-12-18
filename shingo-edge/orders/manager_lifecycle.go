package orders

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/orders"
)

// ReleaseOrder sends a release for a staged order with no disposition: the
// release paths that have none. remainingUOP sets the bin's manifest at Core's
// release (protocol.OrderRelease, Core's SyncOrClearForReleased): nil changes
// nothing, &0 marks the bin empty, &N keeps the manifest at N. calledBy is the
// person, for Core's bin audit; "" is a system path, which Core records as
// "system". The disposition's path is ReleaseOrderWithDisposition.
func (m *Manager) ReleaseOrder(orderID int64, remainingUOP *int, calledBy string, stationWait *int) error {
	return m.ReleaseOrderWithDisposition(orderID, remainingUOP, nil, calledBy, stationWait)
}

// ReleaseOrderWithDisposition sends a release carrying the wire disposition
// (protocol.UOPDisposition: its kind, and the person's values against the
// screen's suggested ones, for Core's override audit) beside RemainingUOP,
// which Core's manifest sync reads; disposition may be nil. stationWait is the
// echo (protocol.OrderRelease.StationWait), the station wait the release is
// for. It carries no stream fence (protocol.OrderRelease.AsOf): Core applies a
// count at the RELEASE row the disposition names (LogEra, LogID). The outbox
// row and the intent's sent_at are written in one transaction.
func (m *Manager) ReleaseOrderWithDisposition(orderID int64, remainingUOP *int, disposition *protocol.UOPDisposition, calledBy string, stationWait *int) error {
	order, err := m.db.GetOrder(orderID)
	if err != nil {
		return fmt.Errorf("get order: %w", err)
	}
	// The release act sends only staged and in_transit legs (release.Releasable);
	// a terminal order here is a caller outside the act, and is refused.
	if IsTerminal(order.Status) {
		return fmt.Errorf("order is terminal (%s), cannot release", order.Status)
	}

	env, err := m.sender.build(protocol.TypeOrderRelease, &protocol.OrderRelease{
		OrderUUID:    order.UUID,
		RemainingUOP: remainingUOP,
		Disposition:  disposition,
		CalledBy:     calledBy,
		StationWait:  stationWait,
		// This Edge keeps a release Core holds while the fleet settles it
		// (HoldRelease) and answers its hand-back (AnswerReleaseRefusal).
		HoldUnsettled: true,
	})
	if err != nil {
		return fmt.Errorf("enqueue release: %w", err)
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("enqueue release: marshal envelope: %w", err)
	}
	if err := m.db.InTx(func(tx *sql.Tx) error {
		if _, err := store.EnqueueOutboxIn(tx, data, env.Type); err != nil {
			return err
		}
		return orders.MarkReleaseIntentSent(tx, orderID, time.Now().UTC().Format(time.RFC3339Nano), env.ID)
	}); err != nil {
		return fmt.Errorf("enqueue release: %w", err)
	}
	storemsg.NotifyEnqueued()

	// A versioned order's tap is an intent, not a status: the leg stays
	// staged until Core tells in_transit, and the board reads the sent intent
	// as released (release.ReleasedFromWait). A version-0 order's tap writes
	// in_transit, which a rejection rolls back.
	if versioned(order) {
		if err := m.db.InsertOrderHistory(order.ID, string(order.Status), string(order.Status), ReleasedFromStagingDetail); err != nil {
			log.Printf("orders: history for the release of order %d: %v", order.ID, err)
		}
		m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
	} else if err := m.TransitionOrder(orderID, StatusInTransit, ReleasedFromStagingDetail); err != nil {
		return fmt.Errorf("transition to in_transit: %w", err)
	}

	// One log shape whatever is nil (%v prints "<nil>").
	m.DebugLog.Log("release: id=%d uuid=%s remaining_uop=%v disposition=%v called_by=%q",
		orderID, order.UUID, remainingUOP, disposition, calledBy)
	return nil
}

// TransitionOrder moves an order to a new status with validation.
func (m *Manager) TransitionOrder(orderID int64, newStatus protocol.Status, detail string) error {
	m.lifecycle.debug = m.DebugLog
	return m.lifecycle.Transition(orderID, newStatus, detail)
}

// AnnounceOrder tells the boards that draw an order to refetch: a handler
// wrote order fields no scoped event announces (the queue reason, the fault
// clock). Called once, after the handler's last write (messaging
// HandleOrderUpdate). It names the order and its process node, read here (one
// indexed read), so a board that draws neither does not rebuild: a global
// nudge here rebuilt every board on every order update. An order this Edge
// does not hold had nothing written, and is announced to nobody.
func (m *Manager) AnnounceOrder(uuid string) {
	o, err := m.db.GetOrderByUUID(uuid)
	if err != nil || o == nil {
		return
	}
	m.emitter.EmitOrderTouched(o.ID, o.UUID, o.ProcessNodeID)
}

// SetOrderQueueReason persists Core's blocking reason and its code for a
// waiting order. Its caller is the version-0 arm of the messaging layer's
// order.update; a boot snapshot and a versioned word write the reason through
// the store, not here. A waiting_for_material code on a changeover supply
// order also stamps its node task awaiting_material (stampAwaitingMaterial),
// so only a version-0 order.update stamps it.
func (m *Manager) SetOrderQueueReason(uuid, reason, code string) error {
	if err := m.db.SetOrderQueueReason(uuid, reason, code); err != nil {
		return err
	}
	if code == string(protocol.QueueWaitingForMaterial) {
		m.stampAwaitingMaterial(uuid)
	}
	return nil
}

// SetOrderFaultClock persists (or clears) Core's fault window for an order,
// from the version-0 arm of the messaging layer's order.update (the snapshot
// and the applier write it through the store). Nothing branches on it: the
// board reads it to draw the fault sentence and tick its clock.
func (m *Manager) SetOrderFaultClock(uuid string, since, deadline *time.Time, noticeAfterS int, ref string) error {
	return m.db.SetOrderFaultClock(uuid, since, deadline, noticeAfterS, ref)
}

// stampAwaitingMaterial moves a changeover supply leg's node task to
// awaiting_material when Core parks the supply order for lack of material.
// Best-effort: a miss costs only visibility, so it returns no error. Guards:
// the supply leg only (an evac never parks for material), the changeover live,
// the task not terminal for its situation. The task does not revert when the
// order un-parks: the staged delivery advances it, or the changeover's CANCEL
// ends it.
func (m *Manager) stampAwaitingMaterial(uuid string) {
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil || order == nil {
		return
	}
	task, coState, terr := m.db.FindChangeoverNodeTaskByOrderID(order.ID)
	if terr != nil || task == nil {
		return
	}
	if task.NextMaterialOrderID == nil || *task.NextMaterialOrderID != order.ID {
		return
	}
	if coState.IsTerminal() {
		return
	}
	if task.State == domain.NodeTaskAwaitingMaterial || task.State.IsTerminal(task.Situation) {
		return
	}
	if err := m.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskAwaitingMaterial); err != nil {
		log.Printf("orders: stamp node task %d awaiting_material: %v", task.ID, err)
		return
	}
	m.DebugLog.Log("changeover: node task %d (%s) -> awaiting_material (supply order %d parked by core)",
		task.ID, task.NodeName, order.ID)
}

// SetOrderRobotID persists the robot a version-0 order.update names, called
// only with a non-empty robot (an empty one is absent, not a clear). Nothing
// branches on it.
func (m *Manager) SetOrderRobotID(uuid, robotID string) error {
	return m.db.SetOrderRobotID(uuid, robotID)
}

// SetOrderETA persists the ETA a version-0 order.update carries, apart from
// the status write, so the ETA pill moves even when the status mapping writes
// nothing.
func (m *Manager) SetOrderETA(uuid, eta string) error {
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil {
		return err
	}
	return m.db.UpdateOrderETA(order.ID, eta)
}

// ErrDelivered is the cancel's refusal of an order that reads delivered: its
// cart is set down, so a cancel has nothing left to stop, and the person
// confirms the order instead. No cancel goes out on a delivered order or one
// past it. Callers read it with errors.Is; its words are the Orders page's
// toast, after "order N is".
// PIN: TestAbortOrder_RefusesADeliveredOrder
var ErrDelivered = errors.New("delivered: its bin is already set down. Confirm it instead of cancelling")

// operatorCancelReason is the reason a person's cancel carries when its door
// names none: CancelOrder's (the Orders page, the changeover CANCEL), and the
// resend's when the cancel's own reason cannot be read. Core's classifier
// (shingo-core domain ClassifyCancelOrigin, ClassifyTermination) takes
// "cancelled by" and "aborted by" alike as a person's, so an older Edge's
// "aborted by operator" classifies the same.
// PIN: TestClassifyCancelOrigin, TestClassifyTermination
const operatorCancelReason = "cancelled by operator"

// CancelOrder cancels a live order that is not delivered, with a person's
// reason, through the one cancel door (AskCancel): for an order whose status
// is Core's versioned word it asks Core, and the row ends by Core's word.
func (m *Manager) CancelOrder(orderID int64) error {
	return m.AskCancel(orderID, CancelAsk{})
}

// CancelOrderWithReason is CancelOrder with a caller-chosen cancel reason. The
// reason travels in the OrderCancel envelope and Core keys behavior on it —
// protocol.CancelReasonAcceptHalfSwap tells Core's swap-peer arm to leave the
// partner leg alone (the accepted half-swap) where any other reason cascades
// the cancel. It is also the row's end detail, so the HMI shows it.
func (m *Manager) CancelOrderWithReason(orderID int64, reason string) error {
	return m.AskCancel(orderID, CancelAsk{Reason: reason})
}

// cancelOrder is the one door's body for an order with no versioned word of
// Core's (AskCancel): the cancel queued first, so Core is sure to hear it and
// no robot goes on working an order ended here, then a person's hold
// (a.By, keeper_hold.go), then the row ended at the tap. The hold is written
// before the end, whose completion runs the keeper (engine kickKeepSpot), so
// the keeper reads it. It refuses an order that has ended, and one that reads
// delivered (ErrDelivered), sending nothing.
func (m *Manager) cancelOrder(orderID int64, reason string, a CancelAsk) error {
	m.DebugLog.Log("cancel: id=%d reason=%q", orderID, reason)
	order, err := m.db.GetOrder(orderID)
	if err != nil {
		return fmt.Errorf("get order: %w", err)
	}
	if IsTerminal(order.Status) {
		return fmt.Errorf("order is already in terminal state: %s", order.Status)
	}
	if order.Status == StatusDelivered {
		return fmt.Errorf("order %d is %w", order.ID, ErrDelivered)
	}

	// The cancel is queued before the row ends: a failed enqueue leaves the
	// order as it was, to retry, rather than cancelled here with a robot
	// still working it.
	if err := m.sender.Queue(protocol.TypeOrderCancel, &protocol.OrderCancel{
		OrderUUID: order.UUID,
		Reason:    reason,
		Actor:     a.Actor,
	}); err != nil {
		return fmt.Errorf("enqueue cancel message: %w", err)
	}
	if a.By == domain.CancelByPerson {
		m.holdPersonAt(order, a.Who)
	}
	if err := m.TransitionOrder(orderID, StatusCancelled, reason); err != nil {
		return err
	}
	return nil
}

// CancelAsk is who asks the one cancel door (AskCancel) and why.
type CancelAsk struct {
	// Reason is the cancel's reason, sent to Core and written as the row's
	// end; "" is a person's, operatorCancelReason.
	Reason string
	// Actor is protocol.CancelActorEdge for a cancel the Edge decided itself
	// (the idle rule), so Core files it abandoned; "" is a person's.
	Actor string
	// By is who asked, for what follows Core's end of the order
	// (domain.CancelIntent.By): domain.CancelByPerson or
	// domain.CancelByDecided, "" for the other doors. Who is the person's
	// name for CancelByPerson (CancelOrderByPerson), "" when not known.
	By  string
	Who string
}

// errCancelRowMoved is the ask's write finding the row moved since the door
// read it (a word of Core's in between): the door reads it again.
var errCancelRowMoved = errors.New("the order moved while its cancel was asked")

// AskCancel is the one door for a cancel. It refuses an order that has ended,
// and one that reads delivered (ErrDelivered), sending nothing.
//
// For a versioned order the cancel asks: in one transaction the order.cancel
// goes out (protocol.OrderCancel.Intent) and the row takes the cancel
// (orders.cancel_intent), with no status or history row. Core's word ends the
// row, or Core answers that it cannot (RefuseCancel) or holds no such order
// (EndCancelCoreDoesNotHold). A cancel sent and unanswered sends nothing. A
// word of Core's between the read and the write makes the write miss, and the
// door reads again once. A version-0 order is ended at the tap (cancelOrder).
// PIN: TestAskCancel_TheOneDoor
func (m *Manager) AskCancel(orderID int64, a CancelAsk) error {
	reason := a.Reason
	if reason == "" {
		reason = operatorCancelReason
	}
	for attempt := 0; ; attempt++ {
		order, err := m.db.GetOrder(orderID)
		if err != nil {
			return fmt.Errorf("get order: %w", err)
		}
		if !versioned(order) {
			return m.cancelOrder(orderID, reason, a)
		}
		err = m.askCancel(order, reason, a)
		if !errors.Is(err, errCancelRowMoved) || attempt > 0 {
			return err
		}
	}
}

// askCancel is AskCancel's write for an order whose status is Core's word.
func (m *Manager) askCancel(order *orders.Order, reason string, a CancelAsk) error {
	m.DebugLog.Log("cancel asked: id=%d reason=%q actor=%q by=%q", order.ID, reason, a.Actor, a.By)
	if IsTerminal(order.Status) {
		return fmt.Errorf("order is already in terminal state: %s", order.Status)
	}
	if order.Status == StatusDelivered {
		return fmt.Errorf("order %d is %w", order.ID, ErrDelivered)
	}
	if askedCancel(order) != nil {
		m.DebugLog.Log("cancel asked: id=%d already sent and unanswered; nothing sent", order.ID)
		return nil
	}
	env, err := m.sender.build(protocol.TypeOrderCancel, &protocol.OrderCancel{
		OrderUUID: order.UUID, Reason: reason, Actor: a.Actor, Intent: true,
	})
	if err != nil {
		return fmt.Errorf("enqueue cancel message: %w", err)
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("enqueue cancel message: marshal envelope: %w", err)
	}
	intent, err := domain.CancelIntent{Reason: reason, Actor: a.Actor, By: a.By, Who: a.Who, Env: env.ID,
		SentAt: clock.Now().UTC().Format(time.RFC3339Nano)}.Encode()
	if err != nil {
		return err
	}
	if err := m.db.InTx(func(tx *sql.Tx) error {
		if _, err := store.EnqueueOutboxIn(tx, data, env.Type); err != nil {
			return err
		}
		wrote, err := orders.AskCancel(tx, order.ID, intent, string(order.Status), order.CoreVersion)
		if err != nil {
			return err
		}
		if !wrote {
			return errCancelRowMoved
		}
		return nil
	}); err != nil {
		if errors.Is(err, errCancelRowMoved) {
			return err
		}
		return fmt.Errorf("enqueue cancel message: %w", err)
	}
	storemsg.NotifyEnqueued()
	m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
	return nil
}

// SubmitOrder moves a pending order to submitted. It sends nothing: an order's
// message to Core is queued with its row when it is made (createAndQueue), and
// Core's replies move it on.
func (m *Manager) SubmitOrder(orderID int64) error {
	order, err := m.db.GetOrder(orderID)
	if err != nil {
		return err
	}

	m.DebugLog.Log("submit: id=%d uuid=%s type=%s", orderID, order.UUID, order.OrderType)

	return m.TransitionOrder(orderID, StatusSubmitted, "submitted to dispatch")
}

// ConfirmDelivery confirms a delivered order: the final count, the receipt to
// Core queued, then the row to confirmed. A receipt that will not queue
// returns its error and the row stays delivered.
// PIN: TestConfirmDeliveryDoesNotTransitionWhenReceiptEnqueueFails
func (m *Manager) ConfirmDelivery(orderID int64, finalCount int64) error {
	order, err := m.db.GetOrder(orderID)
	if err != nil {
		return err
	}

	if order.Status != StatusDelivered {
		return fmt.Errorf("order must be in delivered status to confirm, got %s", order.Status)
	}

	m.DebugLog.Log("confirm: id=%d uuid=%s count=%d", orderID, order.UUID, finalCount)

	if err := m.db.UpdateOrderFinalCount(orderID, finalCount, true); err != nil {
		return err
	}

	if err := m.sender.Queue(protocol.TypeOrderReceipt, &protocol.OrderReceipt{
		OrderUUID:   order.UUID,
		ReceiptType: "confirmed",
		FinalCount:  finalCount,
	}); err != nil {
		return fmt.Errorf("enqueue delivery receipt %s: %w", order.UUID, err)
	}

	return m.TransitionOrder(orderID, StatusConfirmed, fmt.Sprintf("confirmed with count %d", finalCount))
}

// RollbackForRetry undoes a release Core refused with a recoverable error
// (manifest_sync_failed), so the operator presses release again: the intent
// is cleared and detail written for the chip (domain.StationNodeView's
// LastReleaseError). A versioned order's tap wrote no status, so that is all;
// a version-0 order, at in_transit since the tap, is forced back to staged.
// The caller has judged the rollback right, from Core's error code. As
// AnswerReleaseRefusal, it answers the release out only when corID, the
// reply's correlation id, names that release's envelope (release.Intent.Env):
// a redelivered refusal of the release before a second press changes nothing.
// PIN: TestRunTwice_EveryInboundKey ("manifest_sync_failed to the release
// out, then a second press")
func (m *Manager) RollbackForRetry(corID, orderUUID, detail string) error {
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("get order %s: %w", orderUUID, err)
	}
	if in, _ := release.DecodeIntent(order.ReleaseIntent); in != nil && in.Env != "" && corID != "" && corID != in.Env {
		m.DebugLog.Log("manifest refusal for order %s answers %s, not the release out (%s): ignored",
			orderUUID, corID, in.Env)
		return nil
	}
	m.clearIntentForRejection(order, detail)
	if versioned(order) {
		// The tap wrote no status (ReleaseOrderWithDisposition): the leg never
		// left staged, and the cleared intent is the rollback.
		m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
		return nil
	}
	m.lifecycle.debug = m.DebugLog
	return m.lifecycle.ForceTransition(order.ID, StatusStaged, detail)
}

// RollbackReleaseRejection takes Core's refusal of a release (invalid_state)
// and never fails the order on it: a release that fanned out to a leg not
// releasable is refused, and the mirror lives. A versioned order whose release
// went out has the intent cleared and RELEASE offered again; one with no sent
// release ignores it. A version-0 order is rolled back to staged only from
// in_transit: a staged leg is already retryable, and a terminal or pre-release
// leg is not moved. The chip's sentence is composed here, where the order is
// in hand (releaseRejectionDetail).
// PIN: TestRollbackReleaseRejection_InTransitRollsBack, TestRollbackReleaseRejection_TerminalIgnored
func (m *Manager) RollbackReleaseRejection(orderUUID, coreDetail string) error {
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("get order %s: %w", orderUUID, err)
	}
	return m.rollbackRelease(order, releaseRejectionDetail(order, coreDetail))
}

// rollbackRelease is RollbackReleaseRejection on the order in hand, with the
// chip's sentence.
func (m *Manager) rollbackRelease(order *orders.Order, sentence string) error {
	if versioned(order) {
		// The rejection keys on the sent intent: the tap wrote no status.
		in, derr := release.DecodeIntent(order.ReleaseIntent)
		if derr != nil || in == nil || !in.Sent() {
			m.DebugLog.Log("release rejection ignored for order %s (no release sent)", order.UUID)
			return nil
		}
		m.clearIntentForRejection(order, sentence)
		m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
		return nil
	}
	if order.Status != StatusInTransit {
		m.DebugLog.Log("release rejection ignored for order %s (status=%s, not in_transit)", order.UUID, order.Status)
		return nil
	}
	m.clearIntentForRejection(order, sentence)
	m.lifecycle.debug = m.DebugLog
	return m.lifecycle.ForceTransition(order.ID, StatusStaged, sentence)
}

// AnswerReleaseRefusal takes Core's invalid_state for an order, which answers
// the release this station has out only when corID, the reply's correlation
// id, names that release's envelope (release.Intent.Env): a refusal of an
// earlier release, or of another message, changes nothing. A reply with no
// correlation id, or a release sent before the envelope was recorded, is
// answered as before (RollbackReleaseRejection). A release Core held while it
// settled (release.Intent.Unsettled) was handed back: rolled back the same way,
// with HandedBack's sentence and a history row.
// PIN: TestVersionedRelease_CoreHoldsAnUnsettledRelease
func (m *Manager) AnswerReleaseRefusal(corID, orderUUID, coreDetail string) error {
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return fmt.Errorf("get order %s: %w", orderUUID, err)
	}
	in, _ := release.DecodeIntent(order.ReleaseIntent)
	if in != nil && in.Env != "" && corID != "" && corID != in.Env {
		m.DebugLog.Log("release refusal for order %s answers %s, not the release out (%s): ignored",
			orderUUID, corID, in.Env)
		return nil
	}
	if in == nil || !in.Sent() || !in.Unsettled {
		return m.rollbackRelease(order, releaseRejectionDetail(order, coreDetail))
	}
	sentence := release.HandedBack(coreDetail)
	if err := m.db.InsertOrderHistory(order.ID, string(order.Status), string(order.Status), sentence); err != nil {
		log.Printf("orders: history for the hand-back of order %d: %v", order.ID, err)
	}
	return m.rollbackRelease(order, sentence)
}

// HoldRelease takes Core's word that it holds this station's sent release
// while it asks the fleet whether it took the segment (protocol.WaitKindSettle).
// The release stays out, marked unsettled (release.Intent.Unsettled), and the
// leg's point stays the station wait it was sent for. corID is the reply's
// correlation id: one naming another envelope than the release out is not
// this release's. It reports whether a release was marked.
// PIN: TestVersionedRelease_CoreHoldsAnUnsettledRelease
func (m *Manager) HoldRelease(corID, orderUUID string) (bool, error) {
	order, err := m.db.GetOrderByUUID(orderUUID)
	if err != nil {
		return false, fmt.Errorf("get order %s: %w", orderUUID, err)
	}
	in, derr := release.DecodeIntent(order.ReleaseIntent)
	if derr != nil || in == nil || !in.Sent() || (corID != "" && in.Env != "" && corID != in.Env) {
		m.DebugLog.Log("release hold ignored for order %s (no release out that it answers)", orderUUID)
		return false, nil
	}
	if in.Unsettled {
		return true, nil
	}
	marked, err := m.db.MarkReleaseIntentUnsettled(order.ID, in.SentAt)
	if err != nil || !marked {
		return false, err
	}
	if err := m.db.InsertOrderHistory(order.ID, string(order.Status), string(order.Status),
		"Core holds the release until the robot system says whether it took it"); err != nil {
		log.Printf("orders: history for the hold of order %d: %v", order.ID, err)
	}
	m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
	return true, nil
}

// releaseRejectionDetail builds the chip's sentence for a refused release
// (orders.release_held, clearIntentForRejection). When Core has said why the
// order waits (its QueueReason and QueueCode on the row) the blocker is named
// and no retry is offered, since the release fails the same way until it
// clears; only with no account of the blocker does it say "click release to
// retry". protocol.OrderError carries no attempt count to show.
// PIN: TestReleaseRejectionDetail_NamesTheBlockerInsteadOfAdvisingRetry, TestReleaseRejectionDetail_AdvisesRetryWhenTheBlockerIsUnknown
func releaseRejectionDetail(order *orders.Order, coreDetail string) string {
	var b strings.Builder
	b.WriteString("Core rejected the release")
	if coreDetail != "" {
		b.WriteString(": ")
		b.WriteString(coreDetail)
	}
	b.WriteString(".")
	if reason := strings.TrimSpace(order.QueueReason); reason != "" {
		b.WriteString(" Blocked by: ")
		b.WriteString(reason)
		if code := strings.TrimSpace(order.QueueCode); code != "" {
			b.WriteString(" (")
			b.WriteString(code)
			b.WriteString(")")
		}
		b.WriteString(". Release again once that clears.")
		return b.String()
	}
	b.WriteString(" Click release to retry.")
	return b.String()
}

// ReleasedFromStagingDetail is the order_history detail this Edge writes when
// it releases a leg from a wait: the row that records the tap, whether the tap
// moved the status (an older Core) or not.
const ReleasedFromStagingDetail = "released from staging"

// clearIntentForRejection is a Core rejection's effect on the release intent:
// the changeover position's task the release marked released goes back to its
// state before the tap (release.Intent.TaskWas) while nothing has moved it on
// (store.DB.PutBackReleasedNodeTask);
// the intent is cleared, in its own statement, before the rollback's status
// emit (so the emit cannot wake a re-fire of the release Core just refused);
// and the rejection's sentence is written for the chip.
func (m *Manager) clearIntentForRejection(order *orders.Order, sentence string) {
	if in, _ := release.DecodeIntent(order.ReleaseIntent); in != nil && in.TaskID != 0 && in.TaskWas != "" {
		if err := m.db.PutBackReleasedNodeTask(in.TaskID, order.ID, domain.NodeTaskState(in.TaskWas)); err != nil {
			m.DebugLog.Log("rollback: put node task %d back to %s for order %d: %v", in.TaskID, in.TaskWas, order.ID, err)
		}
	}
	if err := m.db.SetOrderReleaseIntent(order.ID, ""); err != nil {
		m.DebugLog.Log("rollback: clear release intent for order %d: %v", order.ID, err)
	}
	if err := m.db.SetOrderReleaseHeld(order.ID, sentence); err != nil {
		m.DebugLog.Log("rollback: write release held for order %d: %v", order.ID, err)
	}
}

// NoteReleaseHeld records in the order's history why its release is held at a
// live light curtain, as an order_history row with no status change. The
// board's chip reads the sentence from orders.release_held, which the engine
// writes beside it.
func (m *Manager) NoteReleaseHeld(orderID int64, sentence string) error {
	return m.NoteRelease(orderID, sentence)
}

// NoteRelease records a sentence about the order's release in its history, as
// an order_history row with no status change: a hold (NoteReleaseHeld), or a
// count its release did not apply (the engine's release commit).
func (m *Manager) NoteRelease(orderID int64, sentence string) error {
	order, err := m.db.GetOrder(orderID)
	if err != nil {
		return fmt.Errorf("get order %d: %w", orderID, err)
	}
	return m.db.InsertOrderHistory(order.ID, string(order.Status), string(order.Status), sentence)
}
