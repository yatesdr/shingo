package dispatch

import (
	"errors"
	"log"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/store/orders"
)

// settle_hold.go — a station release Core holds while it settles
// (PopReleaseUnsettled). The station released a wait, Core sent the segment,
// and the fleet did not answer whether it took it. For an Edge that keeps a
// release Core holds (protocol.OrderRelease.HoldUnsettled), Core takes the
// release (markSettle): the wait carries the settle mark (plan.Step.Settle)
// and is Core's until it settles, or until Core hands it back (handBack). One
// re-driver asks the fleet again, on the robot's staged report and on the
// 60 s floor.

// settleResendAfter is how old the last failed call for a held segment must be
// before Core sends the segment again, so that the fleet should no longer be
// applying the call that failed: the fleet client's default timeout (10 s) and
// one floor period.
const settleResendAfter = 70 * time.Second

// settleHandBackAfter is how long from the press Core holds a station's
// release with nothing settled before it stops asking and hands the release
// back to the station (handBack).
const settleHandBackAfter = 5 * time.Minute

// HoldsUnsettledRelease reports, from the stored plan's text alone, whether o
// may carry a settle mark: the staged hook's first question, so an order with
// none is not read again.
func (d *Dispatcher) HoldsUnsettledRelease(o *orders.Order) bool {
	return o != nil && strings.Contains(o.StepsJSON, `"settle":`)
}

// pressHeld reports whether env is the press whose release Core holds at the
// order's wait: the settle mark names its envelope.
func pressHeld(order *orders.Order, env *protocol.Envelope) bool {
	if env == nil || env.ID == "" || !strings.Contains(order.StepsJSON, `"settle":`) {
		return false
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return false
	}
	_, w := settleMarkAt(steps, order.WaitIndex)
	return w != nil && w.Settle.Env == env.ID
}

// RedriveUnsettledReleases is PopReleaseUnsettled's re-driver, for one order
// (the staged hook, when the robot reports parked) or for every order whose
// plan carries a settle mark (0, the floor). It returns the orders whose row
// advanced.
//
// Statements: one order read (an order) or one population read (0); per order
// held at its wait, the claim's read, one fleet read, and the append path or
// one plan write when the segment is sent again.
func (d *Dispatcher) RedriveUnsettledReleases(orderID int64) []int64 {
	now := clock.Now().UTC()
	var advanced []int64
	for _, o := range d.heldCandidates(orderID, "settle") {
		if d.redriveUnsettledOrder(o, now) {
			advanced = append(advanced, o.ID)
		}
	}
	return advanced
}

// heldCandidates is a held release's re-driver's set: the one order, or (0)
// every live order whose plan carries mark (store.DB.HeldWaitCandidates).
func (d *Dispatcher) heldCandidates(orderID int64, mark string) []*orders.Order {
	if orderID != 0 {
		o, err := d.db.GetOrder(orderID)
		if err != nil || o == nil {
			return nil
		}
		return []*orders.Order{o}
	}
	cands, err := d.db.HeldWaitCandidates(mark)
	if err != nil {
		log.Printf("dispatch: held %s: could not read the held set: %v (the floor retries)", mark, err)
	}
	return cands
}

// sweepSettleWaiters is the floor of the two sends Core holds while it
// settles them against the fleet, PopReleaseUnsettled's and PopRedirectHeld's
// (redirect_home.go), on the lane floor's 60 s tick, with a record for each order
// whose row advanced.
func (d *Dispatcher) sweepSettleWaiters() {
	for _, id := range d.RedriveUnsettledReleases(0) {
		d.recordFloorRelease(floorWaiter{orderID: id, pop: PopReleaseUnsettled, cause: CauseSegmentUnsettled})
	}
	for _, id := range d.RedriveRedirects(0) {
		d.recordFloorRelease(floorWaiter{orderID: id, pop: PopRedirectHeld, cause: CauseSegmentUnsettled})
	}
}

// settleMarkAt is the settle mark on the wait at waitIndex, with the wait's
// position in steps; nil when that wait carries none.
func settleMarkAt(steps []resolvedStep, waitIndex int) (int, *resolvedStep) {
	i := waitPosition(steps, waitIndex)
	if i < 0 || steps[i].Settle == nil {
		return -1, nil
	}
	return i, &steps[i]
}

// redriveUnsettledOrder asks the fleet again for one order held at its wait,
// under the order's claim there: a releaser already at the wait answers for
// it. True when the row advanced.
func (d *Dispatcher) redriveUnsettledOrder(peek *orders.Order, now time.Time) bool {
	if protocol.IsTerminal(peek.Status) {
		return false
	}
	if steps, ok := decodeSteps(peek.StepsJSON); !ok {
		return false
	} else if _, w := settleMarkAt(steps, peek.WaitIndex); w == nil {
		return false
	}
	claim, err := d.claimWait(peek.ID, peek.WaitIndex)
	if err != nil {
		return false
	}
	defer claim.release()
	return d.redriveUnsettledClaimed(claim, now)
}

// redriveUnsettledClaimed is one ask under the claim. The row is settled
// against the fleet first (settleClaimed):
//
//	held as sent    the row advances, and the fleet's tracker is told the robot
//	                is bound for its next wait (expectNextWait)
//	held otherwise  refused where a person finds it (refuseMismatch), and
//	                handed back
//	no answer       the next ask
//	held none       sent again (appendHeldSegment) once the last call that
//	                failed is settleResendAfter old; a send that is not taken
//	                becomes the last call that failed
//
// Not held as sent settleHandBackAfter from the press, it is handed back and
// not sent. The station's count is never synced again: it went with the press.
// PIN: TestSettleHold_TheRedriverSettlesWaitsOrSendsAgain
// PIN: TestSettleHold_NothingSettledInFiveMinutesHandsTheReleaseBack
func (d *Dispatcher) redriveUnsettledClaimed(claim *waitClaim, now time.Time) bool {
	order := claim.order
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok || protocol.IsTerminal(order.Status) {
		return false
	}
	_, w := settleMarkAt(steps, order.WaitIndex)
	if w == nil {
		return false
	}
	mark := *w.Settle
	blocks, moreWaits := d.owedBlocks(order)
	landed, err := d.settleClaimed(claim, "held release", true)
	if landed {
		d.expectNextWait(order, blocks, moreWaits)
		d.evaluateLaneWaitAfterAppend(order)
		return true
	}
	var mismatch SegmentMismatchError
	if errors.As(err, &mismatch) || now.Sub(mark.PressedAt) >= settleHandBackAfter {
		d.handBack(claim, steps, mark, err)
		return false
	}
	if err != nil || now.Sub(mark.AskedAt) < settleResendAfter {
		return false
	}
	if d.appendHeldSegment(claim, steps, "held release") {
		d.expectNextWait(order, blocks, moreWaits)
		return true
	}
	d.stampAsked(order, now)
	return false
}

// handBack ends Core's hold of a station's release, with nothing sent: the
// fleet holds the segment other than as sent (refuseMismatch has put that on
// the row), or nothing settled settleHandBackAfter from the press. The mark
// comes off, so the wait is the station's again; the row says why; and the
// press is refused under its own envelope, so the Edge rolls that release back
// and offers RELEASE with the sentence.
func (d *Dispatcher) handBack(claim *waitClaim, steps []resolvedStep, mark plan.SettleHold, err error) {
	order := claim.order
	idx, w := settleMarkAt(steps, order.WaitIndex)
	if w == nil {
		return
	}
	steps[idx].Settle = nil
	if sErr := d.storeHeldSteps(order, steps); sErr != nil {
		log.Printf("dispatch: held release: order %d: the hand-back did not write: %v (the next ask hands it back)",
			order.ID, sErr)
		return
	}
	sentence := "the robot system did not say within 5 minutes whether it took the release, so Core " +
		"stopped asking and sent nothing twice"
	if mismatch, ok := errors.AsType[SegmentMismatchError](err); ok {
		sentence = mismatch.Answer.String() + ": a person decides; nothing was sent"
	} else {
		d.setQueueReason(order, protocol.QueueWaitingForPartner, CauseReleaseHandedBack,
			QueueParams{Destination: steps[idx].Node})
	}
	d.tellHandedBack(order, mark, sentence)
}

// tellHandedBack tells a station that Core gave up a release it held: the row
// says why, and the press is refused under its own envelope, so the Edge rolls
// that release back and offers RELEASE with the sentence. Sent through the
// outbox after the hold's write commits.
func (d *Dispatcher) tellHandedBack(order *orders.Order, press plan.SettleHold, sentence string) {
	log.Printf("dispatch: held release handed back: order %d at wait_index %d: %s", order.ID, order.WaitIndex, sentence)
	d.db.AppendAudit("order", order.ID, "release_handed_back", "", sentence, "system")
	env := &protocol.Envelope{ID: press.Env, Src: protocol.Address{Station: press.Station}}
	d.replies.SendError(env, order.EdgeUUID, "invalid_state", sentence)
}

// stampAsked records a send of a held segment that the fleet did not take, or
// did not answer, as the last call that failed, on the wait's settle mark or
// its redirect mark. Only while the row is still the one the send was cut
// from: an order cancelled, advanced or re-planned since keeps what it has.
func (d *Dispatcher) stampAsked(sent *orders.Order, now time.Time) {
	fresh, err := d.db.GetOrder(sent.ID)
	if err != nil || fresh == nil || protocol.IsTerminal(fresh.Status) || fresh.WaitIndex != sent.WaitIndex ||
		fresh.StepsJSON != sent.StepsJSON {
		return
	}
	steps, ok := decodeSteps(fresh.StepsJSON)
	if !ok {
		return
	}
	switch i := waitPosition(steps, fresh.WaitIndex); {
	case i < 0:
		return
	case steps[i].Redirect != nil:
		steps[i].Redirect.AskedAt = now
	case steps[i].Settle != nil:
		steps[i].Settle.AskedAt = now
	default:
		return
	}
	if err := d.storeHeldSteps(fresh, steps); err != nil {
		log.Printf("dispatch: held release: order %d: record the send that failed: %v", fresh.ID, err)
	}
}

// expectNextWait tells the fleet's tracker that the robot is bound for its
// next wait (fleet.NextWaitArmer), as an append the fleet answered does: a
// segment settled as held was never answered. Nothing for the last segment.
func (d *Dispatcher) expectNextWait(order *orders.Order, blocks []fleet.OrderBlock, moreWaits bool) {
	a, ok := d.backend.(fleet.NextWaitArmer)
	if !ok || !moreWaits || len(blocks) == 0 {
		return
	}
	a.ExpectNextWait(order.VendorOrderID, blocks[len(blocks)-1].BlockID)
}
