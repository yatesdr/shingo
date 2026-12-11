package dispatch

import (
	"shingo/protocol"
	"shingocore/store/orders"
)

// WriteQueueDetail and writeQueueWait are where a wait is written; every park
// should go through them. The other caller of SetOrderQueueDetail is
// LifecycleService.ResumeCompound, which clears the three columns: no code, no
// sentence, so a different decision. A write that repeats the row's wait,
// cause included (two causes can share a code and a sentence), is skipped:
// SetOrderQueueDetail bumps updated_at, which every age on the board reads, so
// a wait re-asserted each pass would read one pass old forever, and the touch
// can re-trigger the scan that parked it.
// PIN: TestBuriedReplay_AnIdlePassWritesNothingAndTellsNobody

// QueueDetailStore is the single store method the door needs. Narrow on purpose:
// the fulfillment Scanner holds an interface, not the concrete *store.DB, and a
// wider dependency here would drag that whole surface into the door.
type QueueDetailStore interface {
	SetOrderQueueDetail(id int64, reason string, code protocol.QueueCode, cause string) error
}

// QueueWait is what an order is waiting on, as its row carries it: the code
// and the sentence the station reads, and the cause, which stays in Core
// (orders.Wait).
type QueueWait = orders.Wait

// WaitOf reads the wait an order struct carries.
func WaitOf(o *orders.Order) QueueWait {
	return QueueWait{Code: o.QueueCode, Cause: o.QueueCause, Reason: o.QueueReason}
}

// WriteQueueDetail formats the operator sentence from code and params and
// writes sentence, code and cause together, reporting whether it wrote a new
// wait: parkOnClaimedBlocker files its stopped-blocker alarm on that edge, not
// on every pass. A failed write is logged under who and returns false: queue
// detail describes a wait and gates nothing, and failing a park over it would
// trade a described wait for an undescribed stall. A changed wait is told to
// the station by the store in the write's own transaction when orders.WaitTells
// says so (a changed wait on a waiting order that is not a leg); a pending
// order's first cause is told by the park that follows it.
// PIN: TestPairRule_APartnerWhoseWaitChangesIsToldOnce
func WriteQueueDetail(db QueueDetailStore, logf func(string, ...any), who string,
	order *orders.Order, code protocol.QueueCode, cause QueueCause, params QueueParams) bool {
	return writeQueueWait(db, logf, who, order,
		QueueWait{Code: string(code), Cause: string(cause), Reason: FormatQueueSentence(code, params)})
}

// writeQueueWait is WriteQueueDetail for a sentence that is already formatted:
// the pair park copies the blocked leg's wait onto its partner as it stands.
// It writes the wait back onto order: callers keep using the struct, and the
// transition that queues it takes its history row's code from it
// (LifecycleService.historyReason). logf is the caller's sink, the scanner's
// injected log or the standard logger.
func writeQueueWait(db QueueDetailStore, logf func(string, ...any), who string,
	order *orders.Order, next QueueWait) bool {
	prev := WaitOf(order)
	if prev == next {
		return false
	}
	if err := db.SetOrderQueueDetail(order.ID, next.Reason, protocol.QueueCode(next.Code), next.Cause); err != nil {
		logf("%s: set queue_reason (%s) for order %d: %v", who, next.Cause, order.ID, err)
		return false
	}
	order.QueueReason, order.QueueCode, order.QueueCause = next.Reason, next.Code, next.Cause
	return true
}
