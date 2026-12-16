package dispatch

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/fleet"
	"shingocore/store/orders"
)

// Settling is how Core's row is brought back into agreement with what the fleet
// holds, when the two may differ: after a fleet call that failed with no clear
// answer, after a write that failed once the fleet had taken a segment, or
// across a restart. The fleet's own record decides (fleet.CompareHeld): held as
// sent is landed and the row advances. Right after a call with no clear answer,
// held none or held in part is "not known yet", as is a read that does not
// answer: the fleet may still be applying the segment, so nothing advances,
// nothing is given back, and the next ask settles it. At that next ask, held
// none is not sent, and anything else is a disagreement a person settles.

// AppendUnknownError is a fleet append whose outcome is not known: the call
// failed with no clear refusal, and the read that would say whether the fleet
// took the segment did not answer, or found it holding none or part of it yet.
// The robot may be driving it. Nothing may be given back and nothing advances:
// the row stays owed, a cause says so, and the next ask settles it (the next
// append's own compare, the poller's settle when the robot reports, or boot).
type AppendUnknownError struct{ err error }

func (e AppendUnknownError) Error() string { return e.err.Error() }
func (e AppendUnknownError) Unwrap() error { return e.err }

// IsAppendUnknown reports whether err is an append whose outcome is not known.
func IsAppendUnknown(err error) bool {
	var u AppendUnknownError
	return errors.As(err, &u)
}

// SegmentMismatchError is a segment the fleet holds block ids of, but not as
// Core cut them: an id at another location, or some and not others at an ask
// after the one whose call failed. Block ids are positional, and a re-pointed
// plan re-uses them. Nothing was sent and nothing advances; a person decides
// which is right.
type SegmentMismatchError struct {
	Answer fleet.HeldAnswer
	err    error
}

func (e SegmentMismatchError) Error() string { return e.err.Error() }
func (e SegmentMismatchError) Unwrap() error { return e.err }

// appendMayHaveLanded reports whether a failed append may have put the segment
// on the robot: it landed (AppendLandedError) or nobody knows
// (AppendUnknownError). A caller gives back what it booked only when this is
// false: the fleet surely does not hold the segment.
func appendMayHaveLanded(err error) bool {
	return IsAppendLanded(err) || IsAppendUnknown(err)
}

// settleCause is the cause a settle outcome leaves on the row, with the
// params its sentence reads; ok is false for an error that is not one.
// PIN: TestSettleCause_AnUnknownOutcomeIsNoRefusal
func settleCause(err error) (cause QueueCause, p QueueParams, ok bool) {
	var m SegmentMismatchError
	switch {
	case errors.As(err, &m):
		return CauseSegmentDisagrees, QueueParams{FleetReason: m.Answer.String() + ": a person decides; nothing was sent"}, true
	case IsAppendUnknown(err):
		return CauseSegmentUnsettled, QueueParams{FleetUnanswered: true}, true
	}
	return "", QueueParams{}, false
}

// settleFailedAppend answers what a failed fleet append did. landed is a
// sentence when the fleet holds the segment as sent, so the caller advances the
// row exactly as on success. Otherwise out is the error to return: the fleet's
// clear refusal as it came, a SegmentMismatchError, or an AppendUnknownError.
//
//	the fleet refused a segment it holds    its compare's answer (fleet.HeldError)
//	the fleet answered, or nothing was sent not taken (fleet.ClearRefusal)
//	anything else (a timeout)               one read of what the fleet holds:
//	                                        none or part of it, not known yet
//
// PIN: TestSettle_AReadBetweenTwoBlocksIsNotADisagreement
func (d *Dispatcher) settleFailedAppend(order *orders.Order, blocks []fleet.OrderBlock, err error) (landed string, out error) {
	ans, held := fleet.AsHeld(err)
	if !held {
		if fleet.ClearRefusal(err) {
			return "", err
		}
		var rErr error
		if ans, rErr = d.readHeld(order.VendorOrderID, blocks); rErr != nil {
			return "", AppendUnknownError{err: fmt.Errorf("order %d: the fleet append failed (%v) and the read of what "+
				"the fleet holds did not answer (%v): outcome not known yet", order.ID, err, rErr)}
		}
	}
	switch {
	case ans.Held == fleet.HeldAll:
		if held {
			return "the fleet already held the segment as sent: an earlier append landed", nil
		}
		return fmt.Sprintf("the fleet call failed (%v) after the fleet took the segment", err), nil
	case ans.Held == fleet.HeldMismatch && (held || !ans.Part):
		return "", SegmentMismatchError{Answer: ans, err: fmt.Errorf("order %d: %s", order.ID, ans)}
	}
	return "", AppendUnknownError{err: fmt.Errorf("order %d: the fleet append failed (%v) and %s yet: it may still "+
		"be applying it, outcome not known yet", order.ID, err, heldSoFar(ans))}
}

// heldSoFar is a read of none or part of a segment held, in words.
func heldSoFar(ans fleet.HeldAnswer) string {
	if ans.Part {
		return fmt.Sprintf("the fleet holds part of the segment (block %s %s)", ans.Block, ans.Why)
	}
	return ans.String()
}

// readHeld is one read of what the fleet holds for an order, compared with
// blocks. A backend that cannot read (no fleet.SegmentReader) cannot be settled
// against: an error, as a read that failed.
func (d *Dispatcher) readHeld(vendorOrderID string, blocks []fleet.OrderBlock) (fleet.HeldAnswer, error) {
	r, ok := d.backend.(fleet.SegmentReader)
	if !ok {
		return fleet.HeldAnswer{}, fmt.Errorf("the fleet backend %s cannot read what an order holds", d.backend.Name())
	}
	held, err := r.HeldBlocks(vendorOrderID)
	if err != nil {
		return fleet.HeldAnswer{}, err
	}
	return fleet.CompareHeld(held, blocks), nil
}

// noteSettled is the log line and audit row of a segment settled as landed.
func (d *Dispatcher) noteSettled(order *orders.Order, wait int, what, how string) {
	msg := fmt.Sprintf("%s: settled against the fleet at wait_index %d: %s; the row advances as on a sent release",
		what, wait, how)
	log.Printf("dispatch: order %d: %s", order.ID, msg)
	d.db.AppendAudit("order", order.ID, "release_settled", "", msg, "system")
}

// owedBlocks is the segment the row says is owed at its wait_index, cut as an
// append would send it; nil when nothing is owed (no plan, past the last wait,
// or no fleet order to hold it).
func (d *Dispatcher) owedBlocks(order *orders.Order) (blocks []fleet.OrderBlock, moreWaits bool) {
	if order.VendorOrderID == "" || protocol.IsTerminal(order.Status) {
		return nil, false
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return nil, false
	}
	segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)
	if segment == nil {
		return nil, false
	}
	return d.orderBlocks(order, order.VendorOrderID, d.appendRun(order, segment, blockOffset), nil), moreWaits
}

// SettleAtWait settles an order the fleet reports parked at a wait, before the
// Edge is told which wait: if the fleet holds the segment owed after the wait
// the row names, the robot is parked at the next one, and the row advances to
// it. Status is left alone: the robot is at a wait, as the poller just wrote.
// PIN: TestSettle_TheEdgeIsToldTheWaitTheRobotIsAt
func (d *Dispatcher) SettleAtWait(orderID int64) {
	d.settleOwed(orderID, "the robot reports parked", false)
}

// SettleAtBoot settles an open order whose segment may have reached the fleet
// before the restart: held as sent, the row advances and the order leaves
// staging exactly as after a sent release. Boot calls it for every open order
// with a fleet order and a segment owed, before it re-arms released orders.
// PIN: TestSettle_AFreshDispatcherSettlesWhatTheFleetTook
func (d *Dispatcher) SettleAtBoot(orderID int64) {
	d.settleOwed(orderID, "boot", true)
}

// settleOwed is SettleAtWait's and SettleAtBoot's one body: the order's claim
// (waitClaim), so a releaser at that wait answers for itself, then the settle
// under it (settleClaimed). leave is whether the order also leaves staging, as
// an append's success does.
func (d *Dispatcher) settleOwed(orderID int64, why string, leave bool) {
	peek, err := d.db.GetOrder(orderID)
	if err != nil || peek == nil || !owedTried(peek) {
		return
	}
	claim, err := d.claimWait(orderID, peek.WaitIndex)
	if err != nil {
		return // a releaser at this wait holds it and answers for it
	}
	defer claim.release()
	d.settleClaimed(claim, why, leave)
}

// owedTried reports whether an append of the segment owed at the row's
// wait_index was ever claimed: ClaimAppend records a segment's block ids before
// the fleet call, so a segment none of whose ids is recorded never reached the
// fleet and needs no read. A row with no record (block_actions NULL, sent
// before the record) could have. Ids are positions (blockNumber), so nothing
// is read to know them.
func owedTried(order *orders.Order) bool {
	if order.VendorOrderID == "" || protocol.IsTerminal(order.Status) {
		return false
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return false
	}
	segment, _, blockOffset := splitSegment(steps, order.WaitIndex)
	if segment == nil {
		return false
	}
	if order.BlockActions == nil {
		return true
	}
	for i, s := range segment {
		if n, ok := blockNumber(s, i, blockOffset); ok {
			if _, recorded := order.BlockActions[mintBlockID(order.VendorOrderID, n)]; recorded {
				return true
			}
		}
	}
	return false
}

// settleClaimed settles the segment owed at a wait the caller has claimed,
// before anything is decided there: a segment the row records as tried is read
// against the fleet. landed: the fleet holds it as cut, and the row advanced as
// on a sent release (leave: the order also leaves staging; the claim's order
// follows the row). err: the fleet holds it otherwise (SegmentMismatchError,
// refused where a person finds it) or the read did not answer
// (AppendUnknownError), and nothing may be decided or booked. Neither: nothing
// was tried, or the fleet holds none of it, and the caller decides.
// PIN: TestSettle_ALaneRetrySettlesBeforeItDecides
// PIN: TestSettle_AFreshDispatcherSettlesWhatTheFleetTook
func (d *Dispatcher) settleClaimed(claim *waitClaim, why string, leave bool) (landed bool, err error) {
	order := claim.order
	if !owedTried(order) {
		return false, nil
	}
	blocks, _ := d.owedBlocks(order)
	if len(blocks) == 0 {
		return false, nil
	}
	wait := order.WaitIndex
	ans, rErr := d.readHeld(order.VendorOrderID, blocks)
	if rErr != nil {
		log.Printf("dispatch: settle (%s): order %d: the read of what the fleet holds did not answer: %v — "+
			"the row stays at wait_index %d and the next ask settles it", why, order.ID, rErr, wait)
		return false, AppendUnknownError{err: fmt.Errorf("order %d: the read of what the fleet holds for the "+
			"segment owed at wait_index %d did not answer (%v): outcome not known yet", order.ID, wait, rErr)}
	}
	switch ans.Held {
	case fleet.HeldNone:
		return false, nil
	case fleet.HeldMismatch:
		d.refuseMismatch(order, ans, why)
		return false, SegmentMismatchError{Answer: ans, err: fmt.Errorf("order %d: %s", order.ID, ans)}
	}
	if uErr := d.db.UpdateOrderWaitIndex(order.ID, wait, wait+1); uErr != nil {
		log.Printf("dispatch: settle (%s): order %d: the fleet holds the segment after wait_index %d but the row "+
			"did not advance: %v", why, order.ID, wait, uErr)
		return false, fmt.Errorf("order %d: the fleet holds the segment owed at wait_index %d and the row did not "+
			"advance: %w", order.ID, wait, uErr)
	}
	// Release BEFORE the in-memory bump: its audit names the wait being left.
	if leave && order.Status == StatusStaged {
		if lErr := d.lifecycle.Release(order, "dispatcher"); lErr != nil && !d.releaseReachedInTransit(order, lErr, "settle") {
			log.Printf("dispatch: settle (%s): order %d advanced to wait_index %d but did not leave staging: %v",
				why, order.ID, wait+1, lErr)
		}
	}
	d.noteSettled(order, wait, "settle ("+why+")", ans.String())
	order.WaitIndex = wait + 1
	return true, nil
}

// refuseMismatch writes a disagreement between the row and the fleet where a
// person will find it: the cause on the row, a log line and an audit row.
func (d *Dispatcher) refuseMismatch(order *orders.Order, ans fleet.HeldAnswer, why string) {
	sentence := ans.String() + ": a person decides; nothing was sent"
	log.Printf("dispatch: settle (%s): order %d at wait_index %d: %s", why, order.ID, order.WaitIndex, sentence)
	d.db.AppendAudit("order", order.ID, "release_disagrees", "", sentence, "system")
	d.setQueueReason(order, protocol.QueueFleetUnavailable, CauseSegmentDisagrees, QueueParams{FleetReason: sentence})
}
