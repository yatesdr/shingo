package messaging

import (
	"encoding/json"
	"log"

	"shingo/protocol"
	"shingoedge/orders"
)

// EdgeHandler holds the order-channel reply handlers: the message types whose
// handling is intrinsic to the Edge's orders.Manager. Subject-channel
// (TypeData) dispatch is a router.SubjectRouter the composition root wires
// (cmd/shingoedge/main.go, testharness), with per-subject closures that
// capture the engine, the heartbeater and the rest.
type EdgeHandler struct {
	orderMgr *orders.Manager
	DebugLog DebugLogFunc
	// ApplyRows writes the bins rows an order.error carries (Core's rows for
	// the nodes the refusal is about) into the Edge's bins copy, before the
	// refusal reaches the order; Engine.ApplyNodeBinsRows, wired at the
	// composition root. Nil drops them.
	ApplyRows func([]protocol.NodeBinsRow)
}

// NewEdgeHandler creates a handler for order-channel reply messages.
// All subject-channel dispatch lives on the SubjectRouter wired
// alongside this handler at the composition root.
func NewEdgeHandler(orderMgr *orders.Manager) *EdgeHandler {
	return &EdgeHandler{orderMgr: orderMgr}
}

func (h *EdgeHandler) HandleOrderAck(env *protocol.Envelope, p *protocol.OrderAck) {
	h.DebugLog.Log("order_ack uuid=%s shingo_id=%d", p.OrderUUID, p.ShingoOrderID)
	log.Printf("edge_handler: order ack: uuid=%s shingo_id=%d", p.OrderUUID, p.ShingoOrderID)
	if err := h.orderMgr.HandleDispatchReply(p.OrderUUID, orders.ReplyAck, "", "", p.SourceNode); err != nil {
		log.Printf("edge_handler: handle ack for %s: %v", p.OrderUUID, err)
	}
}

func (h *EdgeHandler) HandleOrderWaybill(env *protocol.Envelope, p *protocol.OrderWaybill) {
	h.DebugLog.Log("order_waybill uuid=%s waybill=%s robot=%s", p.OrderUUID, p.WaybillID, p.RobotID)
	log.Printf("edge_handler: order waybill: uuid=%s waybill=%s robot=%s", p.OrderUUID, p.WaybillID, p.RobotID)
	if err := h.orderMgr.HandleWaybill(p); err != nil {
		log.Printf("edge_handler: handle waybill for %s: %v", p.OrderUUID, err)
	}
}

func (h *EdgeHandler) HandleOrderUpdate(env *protocol.Envelope, p *protocol.OrderUpdate) {
	h.DebugLog.Log("order_update uuid=%s status=%s robot=%s version=%d", p.OrderUUID, p.Status, p.RobotID, p.Version)
	log.Printf("edge_handler: order update: uuid=%s status=%s robot=%s version=%d", p.OrderUUID, p.Status, p.RobotID, p.Version)

	// A CORE THAT VERSIONS ITS ORDERS tells the status from the write that set
	// it, and the whole message is applied in one place, only when it is newer
	// than what this Edge holds (orders/core_word.go): the status, the robot,
	// the ETA, the wait and the fault clock. Everything below is the arms for a
	// Core that does not (version 0), unchanged.
	if p.Version > 0 {
		if err := h.orderMgr.ApplyCoreUpdate(p); err != nil {
			log.Printf("edge_handler: apply core word %s v%d for %s: %v", p.Status, p.Version, p.OrderUUID, err)
		}
		return
	}

	// The ETA Core stamps on an update into in_transit, which the HMI renders
	// as a pill: written when the push carries one, independent of the status
	// write below.
	if p.ETA != "" {
		if err := h.orderMgr.SetOrderETA(p.OrderUUID, p.ETA); err != nil {
			log.Printf("edge_handler: set eta for %s: %v", p.OrderUUID, err)
		}
	}

	// The robot, on the same terms as the ETA: written when the push names
	// one, not cleared by a push that does not (an empty omitempty field is
	// an absent one), so it lands even when the status mapping is a no-op.
	// PIN: TestHandleOrderUpdate_StoresTheRobotItNames
	if p.RobotID != "" {
		if err := h.orderMgr.SetOrderRobotID(p.OrderUUID, p.RobotID); err != nil {
			log.Printf("edge_handler: set robot for %s: %v", p.OrderUUID, err)
		}
	}

	// Core's pushed status goes through ApplyCoreStatus's mapping, shared with
	// boot reconciliation (staged, delivered and terminal are no-ops: their
	// own envelopes own them). A refused push goes to the debug log, the file
	// people grep, as well as the process log: the board now disagrees.
	// Scar: messaging-core-status-refusal-invisible
	if err := h.orderMgr.HandleCoreStatusPush(p.OrderUUID, protocol.Status(p.Status), p.Detail); err != nil {
		h.DebugLog.Log("core status push REFUSED uuid=%s status=%s: %v — board now disagrees with Core",
			p.OrderUUID, p.Status, err)
		log.Printf("edge_handler: apply core status %s for %s: %v", p.Status, p.OrderUUID, err)
	}

	// The hold reason is derived from the status, not latched: kept only while
	// the order waits (protocol.IsWaiting, the set Core sends one in), since
	// Core never pushes a clear and an empty pushed reason is an absent one.
	// Cleared, the board falls back to the live status word, not a stored
	// sentence (messaging/queue_reason_clear_test.go says why).
	// PIN: TestHandleOrderUpdate_ClearsQueueReasonOnceMoving, TestHandleOrderUpdate_KeepsQueueReasonWhileStillWaiting
	if protocol.IsWaiting(protocol.Status(p.Status)) {
		if p.QueueReason != "" {
			if err := h.orderMgr.SetOrderQueueReason(p.OrderUUID, p.QueueReason, p.QueueCode); err != nil {
				log.Printf("edge_handler: set queue_reason for %s: %v", p.OrderUUID, err)
			}
		}
	} else if err := h.orderMgr.SetOrderQueueReason(p.OrderUUID, "", ""); err != nil {
		log.Printf("edge_handler: clear queue_reason for %s: %v", p.OrderUUID, err)
	}

	// The fault clock, on the queue reason's terms: kept only while the order
	// is faulted, derived from the status, not the pushed values (an absent
	// omitempty field and a cleared one look alike). The board reads Detail for
	// the sentence; these let it tick the clock between pushes.
	// PIN: TestHandleOrderUpdate_StoresTheFaultClock, TestHandleOrderUpdate_ClearsTheFaultClockOnceMoving
	if protocol.Status(p.Status) == protocol.StatusFaulted {
		if err := h.orderMgr.SetOrderFaultClock(p.OrderUUID,
			p.FaultSince, p.FaultDeadline,
			p.FaultNoticeAfterS, encodeFaultRef(p.FaultRef)); err != nil {
			log.Printf("edge_handler: set fault clock for %s: %v", p.OrderUUID, err)
		}
	} else if err := h.orderMgr.SetOrderFaultClock(p.OrderUUID, nil, nil, 0, ""); err != nil {
		log.Printf("edge_handler: clear fault clock for %s: %v", p.OrderUUID, err)
	}

	// After the last write. Only the status write above emits (and only when
	// the status moved); the ETA, the robot, the reason and the clock do not,
	// and the board does not poll. Named by order, so only its boards rebuild.
	// PIN: TestHandleOrderUpdate_AnnouncesTheOrderAfterItsLastWrite
	h.orderMgr.AnnounceOrder(p.OrderUUID)
}

// encodeFaultRef renders the fleet's reason as the JSON the Edge column stores,
// or "" when Core sent none — which is the common case. A ref that will not
// marshal is stored as absent rather than as broken JSON the board would then
// fail to read back.
func encodeFaultRef(ref *protocol.TermRef) string {
	if ref == nil || ref.Empty() {
		return ""
	}
	b, err := json.Marshal(ref)
	if err != nil {
		return ""
	}
	return string(b)
}

func (h *EdgeHandler) HandleOrderDelivered(env *protocol.Envelope, p *protocol.OrderDelivered) {
	h.DebugLog.Log("order_delivered uuid=%s at=%s", p.OrderUUID, p.DeliveredAt)
	log.Printf("edge_handler: order delivered: uuid=%s at=%s", p.OrderUUID, p.DeliveredAt)
	if err := h.orderMgr.HandleDeliveredNotice(p); err != nil {
		log.Printf("edge_handler: handle delivered for %s: %v", p.OrderUUID, err)
	}
}

func (h *EdgeHandler) HandleOrderError(env *protocol.Envelope, p *protocol.OrderError) {
	h.DebugLog.Log("order_error uuid=%s code=%s", p.OrderUUID, p.ErrorCode)
	log.Printf("edge_handler: order error: uuid=%s code=%s detail=%s", p.OrderUUID, p.ErrorCode, p.Detail)
	if h.ApplyRows != nil && len(p.Rows) > 0 {
		h.ApplyRows(p.Rows)
	}

	// Recoverable: Core could not sync the bin manifest at release (claim
	// mismatch, locked bin, a transient DB error) and the bin is as it was, so
	// the release rolls back with a "release error" chip for the operator to
	// fix the cause and release again; a refusal of an earlier release than
	// the one out changes nothing (RollbackForRetry).
	if p.ErrorCode == "manifest_sync_failed" {
		detail := "Manifest sync failed at Core: " + p.Detail + ". Click release to retry."
		if err := h.orderMgr.RollbackForRetry(corIDOf(env), p.OrderUUID, detail); err != nil {
			log.Printf("edge_handler: rollback for retry %s: %v", p.OrderUUID, err)
		}
		return
	}

	// Recoverable: Core refused a release (invalid_state), as when the
	// two-robot release reaches a leg already finished. A refusal does not end
	// the Edge's row: AnswerReleaseRefusal rolls back the release the reply
	// names (RollbackReleaseRejection), with the sentence naming the blocker,
	// and ignores a terminal or pre-release leg.
	// PIN: TestRollbackReleaseRejection_TerminalIgnored, TestReleaseRejectionDetail_NamesTheBlockerInsteadOfAdvisingRetry
	// PIN: TestVersionedRelease_CoreHoldsAnUnsettledRelease
	if p.ErrorCode == "invalid_state" {
		if err := h.orderMgr.AnswerReleaseRefusal(corIDOf(env), p.OrderUUID, p.Detail); err != nil {
			log.Printf("edge_handler: rollback release rejection %s: %v", p.OrderUUID, err)
		}
		return
	}

	// Core cannot cancel the order this station asked it to (its cart is set
	// down, or the order had already ended): the sentence is written onto the
	// cancel, and only that (orders RefuseCancel). Core's own word moves the
	// row. Sent only to a cancel that asked, so no older Edge gets the codes.
	if (p.ErrorCode == protocol.CancelRefusedSetDown || p.ErrorCode == protocol.CancelRefusedEnded) && env != nil {
		h.orderMgr.RefuseCancel(env.CorID, p.OrderUUID, p.Detail)
		return
	}

	// Core holds no such order: its answer to a cancel this station asked (the
	// reply's CorID is the cancel's envelope) ends the row here, since no word
	// of Core's will (orders EndCancelCoreDoesNotHold). Any other not_found
	// takes the arm below, as it always did.
	if p.ErrorCode == "not_found" && env != nil && h.orderMgr.EndCancelCoreDoesNotHold(env.CorID, p.OrderUUID) {
		return
	}

	if err := h.orderMgr.HandleDispatchReply(p.OrderUUID, orders.ReplyError, "", "", p.Detail); err != nil {
		log.Printf("edge_handler: handle error for %s: %v", p.OrderUUID, err)
	}
}

// HandleOrderSkipped takes Core's "the work was never needed" terminal: Core
// skips a complex order whose source nodes were emptied before dispatch
// (no_source_bin), or one its planner finds not needed (TermNotNeeded).
// orders.Manager.HandleSkipped takes it: the row ends skipped (for a
// versioned order, by Core's own word), its changeover node task advances as
// a finished run's would, and the reason goes on the task's skip_note.
func (h *EdgeHandler) HandleOrderSkipped(env *protocol.Envelope, p *protocol.OrderSkipped) {
	h.DebugLog.Log("order_skipped uuid=%s code=%s", p.OrderUUID, p.ErrorCode)
	log.Printf("edge_handler: order skipped: uuid=%s code=%s detail=%s", p.OrderUUID, p.ErrorCode, p.Detail)

	if err := h.orderMgr.HandleSkipped(p.OrderUUID, p.ErrorCode, p.Detail); err != nil {
		log.Printf("edge_handler: handle skipped for %s: %v", p.OrderUUID, err)
	}
}

func (h *EdgeHandler) HandleOrderCancelled(env *protocol.Envelope, p *protocol.OrderCancelled) {
	h.DebugLog.Log("order_cancelled uuid=%s reason=%s", p.OrderUUID, p.Reason)
	log.Printf("edge_handler: order cancelled: uuid=%s reason=%s", p.OrderUUID, p.Reason)
	if err := h.orderMgr.HandleCancelledNotice(p); err != nil {
		log.Printf("edge_handler: handle cancelled for %s: %v", p.OrderUUID, err)
	}
}

// corIDOf is the correlation id of a reply, "" for none.
func corIDOf(env *protocol.Envelope) string {
	if env == nil {
		return ""
	}
	return env.CorID
}

func (h *EdgeHandler) HandleOrderStaged(env *protocol.Envelope, p *protocol.OrderStaged) {
	h.DebugLog.Log("order_staged uuid=%s detail=%s", p.OrderUUID, p.Detail)
	log.Printf("edge_handler: order staged: uuid=%s detail=%s", p.OrderUUID, p.Detail)
	if err := h.orderMgr.HandleDispatchReply(p.OrderUUID, orders.ReplyStaged, "", "", p.Detail); err != nil {
		log.Printf("edge_handler: handle staged for %s: %v", p.OrderUUID, err)
	}
	// Core holds this station's sent release while it asks the fleet whether
	// it took it: the release is kept, and the point stays the station wait it
	// was sent for (HoldRelease). The kind is never recorded as the wait's.
	if p.WaitKind == protocol.WaitKindSettle {
		if _, err := h.orderMgr.HoldRelease(corIDOf(env), p.OrderUUID); err != nil {
			log.Printf("edge_handler: hold release for %s: %v", p.OrderUUID, err)
		}
		return
	}
	// Where it is parked, when this Core says (an older Core sends no kind,
	// and the point last recorded stands), then the release layer's wake.
	if err := h.orderMgr.NoteStaged(p.OrderUUID, p.StationWait, p.WaitKind); err != nil {
		log.Printf("edge_handler: note staged for %s: %v", p.OrderUUID, err)
	}
}
