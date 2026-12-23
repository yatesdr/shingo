package orders

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store/orders"
)

// CoreWord is one word of Core's about an order: its status at its version
// (protocol.OrderUpdate.Version, bumped by the write that set the status), and
// the facts that ride it. Every word (the live order.update, the reconcile's
// snapshot, the projection) goes through applyCoreWord, which writes it only
// when its version is newer than orders.core_version, in the UPDATE's WHERE:
// the one writer of a status Core told and the one emitter of its events, so a
// late, repeated or reordered word moves and fires nothing. With a version the
// other messages (ack, waybill, order.staged, .delivered, .error, .cancelled,
// .skipped) write no status; a version-0 Core takes the arms of
// lifecycle_service.go and manager_status.go.
// PIN: TestCoreWord_AnOlderWordMovesNothing, TestCoreWord_WithAVersionTheDedicatedEnvelopesWriteNoStatus
type CoreWord struct {
	Status  protocol.Status
	Version int64
	// Detail is the history row's sentence; "" writes a plain one.
	Detail  string
	RobotID string
	ETA     string
	// QueueReason and QueueCode are kept only while the order waits
	// (protocol.IsWaiting), as the live push always did.
	QueueReason, QueueCode string
	// ErrorCode is the code Core failed the order with (protocol.OrderUpdate.
	// ErrorCode), carried to the failed event and not stored. "" from an older
	// Core, a snapshot or a projection, none of which carries one.
	ErrorCode string
	// HasFault: the word carries the fault clock (an order.update, a snapshot).
	// A projection carries none, and a faulted order keeps the clock it has.
	HasFault          bool
	FaultSince        *time.Time
	FaultDeadline     *time.Time
	FaultNoticeAfterS int
	FaultRef          string
	// Reconcile: the word is a reconcile's (a snapshot, an Unlisted
	// projection), not a live tell. An operator-cancelled order Core still
	// reports live at the very version this Edge last applied sends its cancel
	// again: the live tell that would be newer may never come.
	Reconcile bool
	// Steps is the order's new plan when Core changed it (protocol.
	// OrderUpdate.Steps), written with the word (planRow). nil on every other
	// word, and from an older Core: the row keeps its plan.
	Steps *protocol.OrderSteps
}

// versionClashDetail opens the history row written when Core reports a
// different status at a version this Edge already applied. Each status write at
// Core bumps the version, so this is a defect to find, not a race; the row is
// kept. A constant, so it can be counted as MIRROR JUMP is.
const versionClashDetail = "VERSION CLASH"

// ApplyCoreWord applies a versioned word of Core's to the order with edge uuid
// uuid (applyCoreWord).
func (m *Manager) ApplyCoreWord(uuid string, w CoreWord) error {
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil {
		return fmt.Errorf("order %s not found: %w", uuid, err)
	}
	return m.applyCoreWord(order, w)
}

// ApplyCoreUpdate is a versioned order.update's whole effect: the status, the
// robot, the ETA, the wait and the fault clock, in one statement when it is
// newer (applyCoreWord).
func (m *Manager) ApplyCoreUpdate(p *protocol.OrderUpdate) error {
	m.DebugLog.Log("core word: uuid=%s status=%s version=%d robot=%s", p.OrderUUID, p.Status, p.Version, p.RobotID)
	return m.ApplyCoreWord(p.OrderUUID, CoreWord{
		Status:            protocol.Status(p.Status),
		Version:           p.Version,
		Detail:            p.Detail,
		RobotID:           p.RobotID,
		ETA:               p.ETA,
		QueueReason:       p.QueueReason,
		QueueCode:         p.QueueCode,
		ErrorCode:         p.ErrorCode,
		HasFault:          true,
		FaultSince:        p.FaultSince,
		FaultDeadline:     p.FaultDeadline,
		FaultNoticeAfterS: p.FaultNoticeAfterS,
		FaultRef:          encodeSnapshotFaultRef(p.FaultRef),
		Steps:             p.Steps,
	})
}

// applyCoreWord is the applier (CoreWord). An equal version with another
// status is a defect at Core: it is recorded (versionClashDetail) and the row
// kept.
func (m *Manager) applyCoreWord(order *orders.Order, w CoreWord) error {
	if IsTerminal(order.Status) {
		return m.coreWordOnEnded(order, w)
	}
	if w.Reconcile && !IsTerminal(w.Status) { // at any version: the newer word may never come
		m.resendAskedCancel(order, w)
		m.resendLostRelease(order, w)
	}
	if w.Version <= order.CoreVersion {
		if w.Version == order.CoreVersion && w.Status != order.Status {
			detail := fmt.Sprintf("%s: Core says %s at version %d, which this Edge applied as %s; the row is kept",
				versionClashDetail, w.Status, w.Version, order.Status)
			log.Printf("orders: order %d: %s", order.ID, detail)
			if err := m.db.InsertOrderHistory(order.ID, string(order.Status), string(order.Status), detail); err != nil {
				log.Printf("orders: record a version clash on order %d: %v", order.ID, err)
			}
		}
		return nil
	}
	row := orders.CoreWordRow{
		Status:    string(w.Status),
		RobotID:   w.RobotID,
		ETA:       w.ETA,
		Version:   w.Version,
		KeepFault: w.Status == StatusFaulted && !w.HasFault,
	}
	if protocol.IsWaiting(w.Status) {
		row.QueueReason, row.QueueCode = w.QueueReason, w.QueueCode
	}
	if w.Status == StatusFaulted && w.HasFault {
		row.FaultSince, row.FaultDeadline = w.FaultSince, w.FaultDeadline
		row.FaultNoticeAfterS, row.FaultRef = w.FaultNoticeAfterS, w.FaultRef
	}
	row.Plan = m.planRow(order, w.Steps)
	wrote, err := m.db.ApplyCoreWord(order.ID, row)
	if err != nil {
		return fmt.Errorf("apply core word to order %d: %w", order.ID, err)
	}
	if !wrote {
		return nil // a newer word landed first
	}
	departed := row.Plan != nil && row.Plan.Departed && !order.Departed
	if row.Plan != nil {
		m.DebugLog.Log("core word plan: id=%d uuid=%s steps=%d done=%d delivery=%q no_receipt=%v departed=%v",
			order.ID, order.UUID, len(w.Steps.Steps), w.Steps.Done, row.Plan.DeliveryNode, row.Plan.NoReceipt, row.Plan.Departed)
		order = withPlan(order, row.Plan)
	}
	if w.Status == order.Status {
		// The status stands; the robot, the wait, the clock, the ETA or the
		// plan moved. No scoped event announces those, so the boards drawing
		// the order refetch.
		m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
	} else {
		m.coreMoved(order, w)
	}
	// A live order the new plan takes out of its cell (an end announces
	// itself: its completion).
	// PIN: TestCoreWord_ANewPlanThatDepartsItsCellIsAnnouncedOnce
	if departed && !IsTerminal(w.Status) && m.OnDeparted != nil {
		m.OnDeparted(order)
	}
	return nil
}

// planRow is what the row keeps from the new plan a word carries (CoreWord.
// Steps), read by the engine (PlanRowOf). nil keeps the row's plan: a word
// with no steps, an order that is not complex (a plain order's delivery node
// is its own, and Core's plan-change door changes complex plans only), and an
// Edge whose engine has not wired the reading.
func (m *Manager) planRow(order *orders.Order, plan *protocol.OrderSteps) *orders.PlanRow {
	if plan == nil {
		return nil
	}
	if order.OrderType != TypeComplex || m.PlanRowOf == nil {
		m.DebugLog.Log("core word plan not applied: id=%d uuid=%s type=%s reader=%v",
			order.ID, order.UUID, order.OrderType, m.PlanRowOf != nil)
		return nil
	}
	row, err := m.PlanRowOf(order, *plan)
	if err != nil {
		// The word's status still lands; the row keeps the plan it had, which
		// every reader of it already reads.
		log.Printf("orders: order %d: Core's new plan is not applied: %v", order.ID, err)
		return nil
	}
	return &row
}

// withPlan is order with the facts a plan wrote that the same word's
// follow-ons read: the destination and whether the order confirms itself
// (deliveredFollowOns), and whether it has departed its position (a departed
// order's end holds no keeper there: holdKeeperAt).
func withPlan(order *orders.Order, plan *orders.PlanRow) *orders.Order {
	o := *order
	if plan.DeliveryNode != "" {
		o.DeliveryNode = plan.DeliveryNode
	}
	o.AutoConfirm = o.AutoConfirm || plan.NoReceipt
	o.Departed = o.Departed || plan.Departed
	return &o
}

// coreMoved is a status Core told, applied: its history row, then the events in
// the order every status move fires them (applyTransition's), then the
// operator's word at the live→terminal edge.
func (m *Manager) coreMoved(order *orders.Order, w CoreWord) {
	old := order.Status
	detail := w.Detail
	if detail == "" {
		detail = fmt.Sprintf("core: %s (version %d)", w.Status, w.Version)
	}
	m.DebugLog.Log("core word applied: id=%d uuid=%s %s->%s version=%d", order.ID, order.UUID, old, w.Status, w.Version)
	if err := m.db.InsertOrderHistory(order.ID, string(old), string(w.Status), detail); err != nil {
		log.Printf("orders: history for order %d: %v", order.ID, err)
	}
	eta := w.ETA
	if eta == "" && order.ETA != nil {
		eta = *order.ETA
	}
	m.emitter.EmitOrderStatusChanged(order.ID, order.UUID, order.OrderType, string(old), string(w.Status), eta, nil, order.ProcessNodeID)
	if w.Status == StatusDelivered {
		m.coreDelivered(order)
	}
	if !IsTerminal(w.Status) {
		return
	}
	// Held delivered facts can meet no delivered word now. A dug order's
	// confirm is its delivery (Core never says delivered), so they run the
	// follow-ons once; any other end drops them.
	// PIN: TestHandleDeliveredNotice_FactsNoDeliveredWordCanMeetAreNotKept, TestPullbackIntent_ADugPullbackClearsOnCoresConfirm
	if v, held := m.deliveredFacts.LoadAndDelete(order.ID); held && w.Status == StatusConfirmed {
		m.DebugLog.Log("delivered follow-ons on Core's confirm: id=%d uuid=%s (no delivered word)", order.ID, order.UUID)
		m.deliveredFollowOns(order, v.(deliveredSeed), true)
	}
	cancelBy := ""
	if asked := askedCancel(order); asked != nil && w.Status == StatusCancelled {
		cancelBy = asked.By
	}
	m.endHold(order, w.Status, detail)
	m.emitter.EmitOrderCompleted(order.ID, order.UUID, order.OrderType, nil, order.ProcessNodeID, cancelBy)
	if w.Status == StatusFailed {
		m.emitter.EmitOrderFailed(order.ID, order.UUID, order.OrderType, w.ErrorCode, detail)
	}
	m.coreEnded(order, w.Status, detail)
	m.cancelAnswered(order.ID)
}

// askedCancel is the cancel this station asked Core for on the row as it was
// before Core's word (domain.CancelIntent), while unanswered; nil when none
// (an unreadable one reads as none, as the scan reads it).
func askedCancel(order *orders.Order) *domain.CancelIntent {
	in, err := domain.DecodeCancelIntent(order.CancelIntent)
	if err != nil || in == nil || !in.Unanswered() {
		return nil
	}
	return in
}

// endHold is the hold Core ending a live order leaves, live tell or reconcile
// alike: the keeper the order was for holds at its position for a cancel, a
// failure or a skip (keeper_hold.go). A cancel this station asked (on the row,
// unanswered) holds as the asker's: a person's (domain.CancelByPerson) holds
// here, once Core has done it, so a refused cancel leaves no hold; the Edge's
// own doors hold nothing here. Written before the completion is announced,
// which runs the keeper (engine kickKeepSpot), so the keeper reads it. A
// cancel ended at the tap never reaches here (coreWordOnEnded).
// PIN: TestCoreWord_TheStationsOwnCancelIsNotCoresToast
func (m *Manager) endHold(order *orders.Order, status protocol.Status, detail string) {
	switch status {
	case StatusCancelled:
		if asked := askedCancel(order); asked != nil {
			if asked.By == domain.CancelByPerson {
				m.holdPersonAt(order, asked.Who)
			}
			return
		}
		held, why := coreCancelHold(detail)
		m.holdKeeperAt(order, held, domain.KeeperByCore, why, detail)
	case StatusFailed:
		m.holdFailedAt(order, detail)
	case StatusSkipped:
		m.holdSkippedAt(order, detail)
	}
}

// coreEnded is what Core ending a live order says to the operator: a cancel
// this station did not ask for is announced, once per dead swap. A cancel it
// asked (on the row, unanswered) is the station's cancel ended, not announced.
// PIN: TestCoreWord_TheStationsOwnCancelIsNotCoresToast
func (m *Manager) coreEnded(order *orders.Order, status protocol.Status, detail string) {
	if status == StatusCancelled && askedCancel(order) == nil && !m.swapEndTold(order) {
		m.emitter.EmitOrderCancelledByCore(order.ID, order.UUID, order.OrderType, detail)
	}
}

// coreWordOnEnded is a word of Core's about an order whose row has ended. A
// terminal Core told is final. A terminal this Edge wrote (the operator's
// confirm, or a cancel ended at the tap before any versioned word) is the
// operator's word, which Core may not have yet: a newer word that the order is
// live leaves the row as it is, sends a cancelled row's cancel again (the first
// may be lost) and holds a delivered on a confirmed row. An older word moves
// nothing; a newer one's version is noted.
// PIN: TestCoreWord_ACancelEndedAtTheTapIsSentAgainOnALiveWord, TestCoreWord_AnOperatorsConfirmHoldsCoresDelivered
func (m *Manager) coreWordOnEnded(order *orders.Order, w CoreWord) error {
	if w.Version < order.CoreVersion {
		return nil
	}
	newer := w.Version > order.CoreVersion
	switch {
	case order.Status == StatusCancelled && !IsTerminal(w.Status) && (newer || w.Reconcile):
		m.resendCancel(order, w)
	case order.Status == StatusConfirmed && w.Status == StatusDelivered && newer:
		m.DebugLog.Log("core word held: id=%d uuid=%s Core says delivered at version %d; the operator confirmed",
			order.ID, order.UUID, w.Version)
	}
	if newer {
		if err := m.db.NoteCoreVersion(order.ID, w.Version); err != nil {
			log.Printf("orders: note core version on order %d: %v", order.ID, err)
		}
	}
	return nil
}

// resendCancel sends this station's cancel of an order again, with the reason
// its abort gave (Core keys the partner leg's fate on it: an accepted half-swap
// leaves the partner alone). The first may never have reached Core, and the
// robot is still working the order. A copy Core already acted on is a no-op
// there: it does not move an ended order.
func (m *Manager) resendCancel(order *orders.Order, w CoreWord) {
	reason := operatorCancelReason
	if d, err := m.db.LatestOrderHistoryDetailsForStatus([]int64{order.ID}, string(StatusCancelled)); err == nil && d[order.ID] != "" {
		reason = d[order.ID]
	}
	if err := m.sendCancel(&protocol.OrderCancel{OrderUUID: order.UUID, Reason: reason}, nil); err != nil {
		log.Printf("orders: re-send the cancel of order %d: %v", order.ID, err)
		return
	}
	log.Printf("orders: order %d was cancelled here and Core still holds it %s (version %d); the cancel is sent again",
		order.ID, w.Status, w.Version)
}

// coreDelivered is Core's word that an order is delivered, at the applier's
// edge. The delivered follow-ons (EventOrderDelivered's carrier check and
// pullback clear, an auto-confirmed order's confirm) need order.delivered's
// facts as well, which Core queues before the status write, so they normally
// land first. Whichever of the two lands second runs them, once
// (deliveredFollowOns). Both halves are held in memory: an Edge restart between
// the two drops the follow-ons for that order, and Core's stuck-delivered sweep
// still confirms it.
func (m *Manager) coreDelivered(order *orders.Order) {
	if v, ok := m.deliveredFacts.LoadAndDelete(order.ID); ok {
		m.deliveredFollowOns(order, v.(deliveredSeed), false)
		return
	}
	m.deliveredAwaiting.Store(order.ID, struct{}{})
}

// deliveredFactsIn is a versioned order.delivered's facts, after their columns
// are written: the follow-ons run now if Core's delivered has already been
// applied, else they wait for it, unless the order has ended.
func (m *Manager) deliveredFactsIn(order *orders.Order, seed deliveredSeed) {
	if _, ok := m.deliveredAwaiting.LoadAndDelete(order.ID); ok {
		fresh, err := m.db.GetOrder(order.ID)
		if err != nil {
			log.Printf("orders: delivered follow-ons for order %d: %v", order.ID, err)
			return
		}
		// An order that ended before its facts landed (the operator confirmed
		// it on Core's delivered) has had its completion: a carrier check
		// after it would run in the wrong order. The facts are on the row.
		if IsTerminal(fresh.Status) {
			m.DebugLog.Log("delivered follow-ons dropped: id=%d uuid=%s ended %s before order.delivered landed",
				fresh.ID, fresh.UUID, fresh.Status)
			return
		}
		m.deliveredFollowOns(fresh, seed, false)
		return
	}
	// An order already ended will hear no delivered word (coreMoved runs what
	// it held at a confirm and drops it at any other end): the facts are on the
	// row, and nothing waits for them.
	if IsTerminal(order.Status) {
		m.DebugLog.Log("delivered facts not held: id=%d uuid=%s ended %s before order.delivered landed",
			order.ID, order.UUID, order.Status)
		return
	}
	m.deliveredFacts.Store(order.ID, seed)
}

// deliveredFollowOns is a delivery's follow-ons, once: the delivered event with
// the carrier's facts, then an auto-confirmed order's confirm. coreConfirmed is
// a delivery Core confirmed with no delivered word (a dug order, coreMoved):
// the confirm is Core's own, so none is sent. ConfirmDelivery takes only a
// delivered row, and the receipt would reach an order Core has completed (its
// ConfirmReceipt does nothing then).
func (m *Manager) deliveredFollowOns(order *orders.Order, seed deliveredSeed, coreConfirmed bool) {
	m.emitter.EmitOrderDelivered(order.ID, order.UUID, order.OrderType, order.ProcessNodeID, order.BinID,
		seed.binDestNode, order.DeliveryNode, seed.fromNotice)
	if order.AutoConfirm && !coreConfirmed {
		m.DebugLog.Log("auto-confirm: id=%d uuid=%s qty=%d", order.ID, order.UUID, order.Quantity)
		if err := m.ConfirmDelivery(order.ID, order.Quantity); err != nil {
			log.Printf("orders: auto-confirm order %d: %v", order.ID, err)
		}
	}
}

// versioned reports whether an order's status is Core's versioned word: a
// versioned word of Core's has been applied to it. Its non-status messages then
// write no status (CoreWord).
func versioned(order *orders.Order) bool { return order.CoreVersion > 0 }

// CoreHoldsNoSuchOrderDetail is the history row's sentence for a row this Edge
// ended because Core holds no such order (endNotHeld).
const CoreHoldsNoSuchOrderDetail = "Core holds no such order"

// EndCancelCoreDoesNotHold is Core's not_found answer to the cancel this
// station asked (corID is the reply's correlation id, the cancel's envelope
// id): Core holds no such order, so no word of Core's will end the row, and
// the Edge ends it as asked, cancelled, with CoreHoldsNoSuchOrderDetail. Core
// has no row, so the two sides cannot read the order two ways (endNotHeld). It
// reports whether the answer was the cancel's; any other not_found is left to
// the error's other arms.
// PIN: TestCoreWord_ANotFoundToTheCancelEndsTheRow
func (m *Manager) EndCancelCoreDoesNotHold(corID, uuid string) bool {
	if corID == "" {
		return false
	}
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil || order == nil || IsTerminal(order.Status) {
		return false
	}
	asked := askedCancel(order)
	if asked == nil || asked.Env != corID {
		return false
	}
	if err := m.endNotHeld(order); err != nil {
		log.Printf("orders: end order %d Core holds no row for: %v", order.ID, err)
	}
	return true
}

// EndOrderCoreDoesNotHold ends the live order with edge uuid uuid, which Core
// has said it holds no row for (engine CoreSyncService): no word of Core's will
// end it. It reports whether it did. A delivered order is left: its bin is
// down, and a person's CONFIRM ends it.
// PIN: TestOrderNotHeld_WhatIsEndedAndWhatIsLeft
func (m *Manager) EndOrderCoreDoesNotHold(uuid string) (bool, error) {
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil {
		return false, fmt.Errorf("order %s not found: %w", uuid, err)
	}
	if IsTerminal(order.Status) || order.Status == StatusDelivered {
		return false, nil
	}
	if err := m.endNotHeld(order); err != nil {
		return false, err
	}
	return true, nil
}

// endNotHeld ends a live order Core holds no row for: cancelled, with
// CoreHoldsNoSuchOrderDetail. A person's unanswered cancel of it holds at its
// position, as Core's end of it would (endHold); nothing else holds the
// keeper, which asks for the line's material again. An end the station did not
// ask for is told to it (coreEnded).
func (m *Manager) endNotHeld(order *orders.Order) error {
	m.lifecycle.debug = m.DebugLog
	if asked := askedCancel(order); asked != nil && asked.By == domain.CancelByPerson {
		m.holdPersonAt(order, asked.Who) // before the end runs the keeper (endHold)
	}
	if err := m.lifecycle.ForceTransition(order.ID, StatusCancelled, CoreHoldsNoSuchOrderDetail); err != nil {
		return err
	}
	m.coreEnded(order, StatusCancelled, CoreHoldsNoSuchOrderDetail)
	m.cancelAnswered(order.ID)
	return nil
}

// RefuseCancel is Core's "cannot" to the cancel this station asked: an
// order.error with protocol.CancelRefusedSetDown (the cart is set down) or
// protocol.CancelRefusedEnded (the order had already ended), its Detail the
// sentence a person reads, its CorID the cancel's envelope. It writes only the
// sentence onto the cancel, and only when the refusal answers the cancel sent
// last and unanswered (orders.RefuseCancel): no status, no history row. The
// row keeps Core's status, which Core's own word moves (a set-down cart's
// delivered, an ended order's terminal), and offers what that status allows.
// It reports whether the answer was the cancel's.
// PIN: TestCoreWord_ARefusalWritesOnlyTheSentence
func (m *Manager) RefuseCancel(corID, uuid, sentence string) bool {
	if corID == "" {
		return false
	}
	order, err := m.db.GetOrderByUUID(uuid)
	if err != nil || order == nil {
		return false
	}
	wrote, err := orders.RefuseCancel(m.db.DB, order.ID, corID, sentence)
	if err != nil {
		log.Printf("orders: write Core's refusal of the cancel of order %d: %v", order.ID, err)
		return true
	}
	if !wrote {
		m.DebugLog.Log("cancel refusal ignored: id=%d uuid=%s answers envelope %s, not the cancel sent", order.ID, order.UUID, corID)
		return true
	}
	m.DebugLog.Log("cancel refused: id=%d uuid=%s: %s", order.ID, order.UUID, sentence)
	m.emitter.EmitOrderTouched(order.ID, order.UUID, order.ProcessNodeID)
	m.cancelAnswered(order.ID)
	return true
}

// resendAfter is how old an unanswered cancel or release must be before a
// reconcile that finds Core still where it was sends it again: one younger
// than an ask's whole life (protocol.AskTTL, and the slack the ask pair keeps
// past it) may still be on its way.
const resendAfter = protocol.AskTTL + 10*time.Second

// onItsWay reports whether what this station sent at sentAt (RFC 3339) is
// younger than resendAfter. A time that does not read is old.
func onItsWay(sentAt string) bool {
	sent, err := time.Parse(time.RFC3339Nano, sentAt)
	return err == nil && clock.Now().Sub(sent) < resendAfter
}

// UnansweredRelease is the release this station sent of a leg that still reads
// staged at the wait it was released from, longer after the tap than it can be
// on its way: lost, unless Core's word of the robot's move was. nil for any
// other leg. A release Core holds while it settles is Core's to answer, and a
// leg going home or asked to be cancelled goes no further on this line's word.
// PIN: TestVersionedRelease_ALostReleaseIsSentAgain, TestLostRelease_ThePassAsksAtOnce
func UnansweredRelease(order *orders.Order) *release.Intent {
	if !order.ReleaseSent || order.ReleaseUnsettled || order.SentHome || askedCancel(order) != nil {
		return nil
	}
	in, err := release.DecodeIntent(order.ReleaseIntent)
	if err != nil || in == nil || onItsWay(in.SentAt) {
		return nil
	}
	return in
}

// resendLostRelease has the engine send an UnansweredRelease again
// (OnReleaseLost), on a reconcile's word that Core still holds the leg staged:
// Core did not take it, and the board offers no RELEASE while one is out. A
// copy of a release Core did take releases nothing, since it names a wait the
// robot has left.
// PIN: TestVersionedRelease_ALostReleaseIsSentAgain
func (m *Manager) resendLostRelease(order *orders.Order, w CoreWord) {
	if m.OnReleaseLost == nil || w.Status != StatusStaged {
		return
	}
	in := UnansweredRelease(order)
	if in == nil {
		return
	}
	log.Printf("orders: order %d was released at station wait %d at %s and Core still holds it %s (version %d); the release is sent again",
		order.ID, in.StationWait, in.SentAt, w.Status, w.Version)
	m.OnReleaseLost(order, in)
}

// resendAskedCancel sends again the cancel this station asked and Core has not
// answered, on a reconcile's word (the boot or gap snapshot, an unlisted
// projection) that says Core holds the order live: the first copy, or its
// answer, may be lost (the cancel never expires, but a tell expires and a
// refusal can be dead-lettered). The copy carries the reason and the actor the
// cancel had (resendCancel, on an ended row, sends no actor), and asks as the
// first did; the cancel's envelope moves to it, so Core's refusal of the copy
// is the one that matches.
// PIN: TestCoreWord_AReconcileSendsAnUnansweredCancelAgain
func (m *Manager) resendAskedCancel(order *orders.Order, w CoreWord) {
	asked := askedCancel(order)
	if asked == nil || onItsWay(asked.SentAt) {
		return
	}
	if err := m.sendCancel(&protocol.OrderCancel{OrderUUID: order.UUID, Reason: asked.Reason, Actor: asked.Actor, Intent: true}, func(tx *sql.Tx, envID string) error {
		return orders.ResentCancel(tx, order.ID, envID)
	}); err != nil {
		log.Printf("orders: re-send the asked cancel of order %d: %v", order.ID, err)
		return
	}
	log.Printf("orders: order %d's cancel is unanswered and Core still holds it %s (version %d); the cancel is sent again",
		order.ID, w.Status, w.Version)
}
