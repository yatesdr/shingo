package dispatch

import (
	"log"

	"shingo/protocol"
	"shingocore/dispatch/plan"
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
		QueueWait{Code: string(code), Cause: string(cause),
			Reason: waitSentence(code, cause, withWantedKind(order, params))})
}

// databaseSilent is the sentence of a wait on Core's own database, whatever was
// being asked for: nothing on the floor is missing, and nobody has to do anything.
const databaseSilent = "Core's database did not answer. Core tries again by itself."

// waitSentence is what a wait says: the code's sentence over its params, but for a
// cause that is a failed read (QueueCause.Unread), where the code's own words would
// name a shortage nobody found.
// PIN: TestWriteQueueDetail_AFailedReadSaysSoUnderEveryCode
func waitSentence(code protocol.QueueCode, cause QueueCause, params QueueParams) string {
	if cause.Unread() {
		return databaseSilent
	}
	return FormatQueueSentence(code, withCartsInFront(cause, params))
}

// ParkUnread parks order on a read or a write of Core's own that failed (err):
// nothing was found out, so nothing is ended or sent on it, and the next pass asks
// again. code is what the caller was asking for. It lets go of nothing: a caller
// whose order must not wait holding (a stopped pair's) lets go itself.
func ParkUnread(db QueueDetailStore, logf func(string, ...any), who string,
	order *orders.Order, code protocol.QueueCode, err error) {
	logf("%s: order %d: %v — waiting for the database", who, order.ID, err)
	WriteQueueDetail(db, logf, who, order, code, CauseReadFailed, QueueParams{})
}

// parkUnread is ParkUnread in this package's name.
func (d *Dispatcher) parkUnread(order *orders.Order, code protocol.QueueCode, err error) {
	ParkUnread(d.db, log.Printf, "dispatch", order, code, err)
}

// withCartsInFront is p marked as a wait for the carts in front to leave when
// cause says the dig was refused on other orders' carts (waitsOnOthersCarts):
// no dig is planned for the wait, so the rearranging words would promise one.
// Every site that parks on such a cause writes through here, and a wait error's
// params are read through it (ReshuffleWaitParams).
// PIN: TestWriteQueueDetail_ABinBehindOthersCartsWaitsForThemWhereNoDigIsPlanned
func withCartsInFront(cause QueueCause, p QueueParams) QueueParams {
	if cause.waitsOnOthersCarts() {
		p.CartsInFront = true
	}
	return p
}

// withWantedKind is p with the kind of cart an empty pull wants (plan.ParkKind,
// the finder's own rule) when the site that parked it left Kind unset: its wait
// names the empty bin it waits for, never the part the empty is for, whichever
// site parked it.
// PIN: TestWriteQueueDetail_AnEmptyPullsWaitNamesNoPart
func withWantedKind(order *orders.Order, p QueueParams) QueueParams {
	if p.Kind == "" && order != nil && SourcesEmpty(order.SourceIntent) {
		p.Kind = plan.ParkKind(sourceNeedOf(order, IntentEmpty))
	}
	return p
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
