package dispatch

import (
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/store/orders"
)

// One burial handler, two entry points: a complex order's bin can be found
// buried at intake and again on the scanner's re-resolve. They differ in where
// the payload code comes from (handed in at intake, read off the order on
// replay) and in who parks (intake parks the demand itself; the replay is the
// scanner's, which parks what it could not dispatch). Everything else is one
// body (handleComplexBurial), so a fix lands at both or neither.
// PIN: TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles
// PIN: TestComplexReplay_NoShuffleSlot_WaitsThenReshuffles

// handleComplexBurial records why a complex demand is waiting and hands it its
// own excavation: the demand is re-parented, wears `reshuffling`, and comes
// back through `pending` and its one acquire. announce may be nil. exchanged:
// a dig refused by a hard claim was answered by a claim exchange instead
// (claim_exchange.go); nothing was parked and the demand is acquired again.
func (d *Dispatcher) handleComplexBurial(order *orders.Order, payloadCode string, buried *BuriedError, announce func()) (exchanged bool) {
	park := func(code protocol.QueueCode, cause QueueCause, params QueueParams) {
		d.setQueueReason(order, code, cause, buriedIn(d.db, params))
		if announce != nil {
			announce()
		}
	}

	// A READ THAT FAILED IS NOT A LANE THAT IS MISSING — see read_vs_missing.go.
	// Releaser for the park: the demand waits in `queued`, which is in the
	// acquiring set, so the fulfillment scanner's ordinary retry brings it back.
	lane, err := d.db.GetNode(buried.LaneID)
	if readFailed(err) {
		d.dbg("complex: could not read buried lane %d for demand %d (%v) — holding", buried.LaneID, order.ID, err)
		park(protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{Payload: payloadCode})
		return false
	}
	if err != nil || lane == nil {
		d.failOrderInternal(order, codeInvalidNode, plan.ConfigFailureID("lane node", buried.LaneID))
		return false
	}

	// The burial cause is written only where no outcome records its own: when
	// the dig is written (before the demand moves into `reshuffling`) and when
	// nothing was left in the way. Written before the dispositions, a parked
	// demand's row flipped between two causes twice a pass.
	buriedHere := func() {
		d.setQueueReason(order, protocol.QueueStorageRearranging, CauseIntakeBuried,
			buriedIn(d.db, QueueParams{Lane: lane.Name, Payload: payloadCode}))
	}

	// The demand becomes the dig: a dig is owned by the demand that caused
	// it unless a vehicle is already committed, and this order is
	// pre-dispatch. So the excavation cannot outlive the reason for it.
	res := d.proposeLaneClearDigThen(lane, buried.Slot, order, buriedHere, buried.Bin.ID)
	switch res.outcome {
	case laneClearStarted:
		d.dbg("complex: service dig %d proposed for demand %d — %d step(s) clearing %s to reach %s",
			res.parent.ID, order.ID, res.steps, lane.Name, buried.Slot.Name)

	case laneClearLaneBusy:
		// Usually a dig serving the same wall for somebody else; its completion
		// re-drives every waiter. The sentence names that dig: the lane and the
		// dig are not this operator's, and which dig has to finish is the one
		// actionable fact.
		park(protocol.QueueStorageRearranging, CauseLaneLocked,
			QueueParams{Lane: lane.Name, Payload: payloadCode,
				DigOrderID: digWaitFor(d.laneLock, lane.ID)})

	case laneClearNoShuffleSlot:
		// Congestion. A freed slot anywhere in the group releases it. The complex
		// sites lacked this arm while the plain path had it, so identical congestion
		// terminated a complex demand and waited for a plain one.
		park(protocol.QueueStorageRearranging, CauseNoShuffleSlot,
			QueueParams{Lane: lane.Name, Payload: payloadCode})

	case laneClearParkingHeldByDig:
		// Right of way. The lane NAMED here is the one the rule refused, not the one
		// being dug — an operator asking "why is nothing happening" needs the lane
		// that has to free, and it is somebody else's.
		parkingLane := parkingLaneOf(res.err, lane.Name)
		park(protocol.QueueStorageRearranging, CauseDigHoldsParking,
			QueueParams{Lane: parkingLane, Payload: payloadCode,
				DigOrderID: digWaitByLaneName(d.db, d.laneLock, parkingLane)})

	case laneClearBlockerClaimed:
		if res.blockerPromised {
			// The ranked take refused the steal: the holder's demand outranks
			// this dig and holds a promise, not a robot. No DigOrderID: creation
			// failed and the lock was dropped, so there is no dig of ours to name.
			park(protocol.QueueStorageRearranging, res.blockerCause,
				QueueParams{Lane: lane.Name, Payload: payloadCode,
					HolderOrderID: res.blockerClaimant})
			return false
		}
		// The commonest holder is a robot already carrying that bin out of the lane.
		// One that has not reached that pickup may hand it over (claim_exchange.go);
		// refused, the wait names a holder parked at its station as such.
		swapped, cause, params := d.tryClaimExchange(order, lane, buried, res,
			QueueParams{Lane: lane.Name, Payload: payloadCode, DigOrderID: digWaitFor(d.laneLock, lane.ID)})
		if swapped {
			return true
		}
		park(protocol.QueueStorageRearranging, cause, params)

	case laneClearEpisodeAlreadyDigging:
		// This demand is already being dug for, on another lane: not a refusal
		// and not congestion. A second excavation for one bin is how two digs
		// ended in a mutual hold. The sentence names that dig, since the lane
		// here is not the one that has to free.
		park(protocol.QueueStorageRearranging, CauseEpisodeAlreadyDigging,
			QueueParams{Lane: lane.Name, Payload: payloadCode,
				DigOrderID: digWaitForEpisode(res)})

	case laneClearLaneOccupied:
		// A robot from another order is inside the corridor: the shortest
		// releaser on the board, and not CauseLaneLocked (nobody is excavating).
		park(protocol.QueueStorageRearranging, CauseLaneOccupied,
			QueueParams{Lane: lane.Name, Payload: payloadCode})

	case laneClearParentGone:
		// The demand ended while its dig was being written: nothing was written, the
		// lane is released, and a terminal order is neither failed nor parked.
		d.dbg("complex: demand %d ended while its dig at %s was planned — no dig", order.ID, buried.Slot.Name)
	case laneClearNothingInTheWay:
		// The lane moved between the resolve and the plan, which is the outcome we
		// wanted. The wait is the burial; the next scan finds the bin reachable.
		buriedHere()
		d.dbg("complex: nothing left in the way of %s for demand %d — re-asking on the next scan",
			buried.Slot.Name, order.ID)

	case laneClearReadFailed:
		// A failed read is not a fact about the lane: hold and retry.
		d.dbg("complex: could not read %s while planning a dig for demand %d (%v) — holding",
			lane.Name, order.ID, res.err)
		park(protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{Payload: payloadCode})

	case laneClearNoGroup:
		d.failOrderInternal(order, codeInvalidNode, fmt.Sprintf(
			"config failure: lane %s is not in a node group, so it has nowhere to park a blocker", lane.Name))

	case laneClearSlotNotInLane, laneClearBlockerAtDisabledNode, laneClearNamelessSlot, laneClearUnplannable:
		// Only a person editing configuration can fix this, so waiting changes
		// nothing: fail loudly so the engineer can.
		d.failOrderInternal(order, "reshuffle_error",
			fmt.Sprintf("cannot plan reshuffle: %v", res.err))
	}
	return false
}

// planBuriedReshuffleAtIntake is the intake entry: the station is waiting on an
// answer to the request it just made, so every park is announced.
func (d *Dispatcher) planBuriedReshuffleAtIntake(order *orders.Order, payloadCode, stationID string, buried *BuriedError) {
	d.handleComplexBurial(order, payloadCode, buried, func() { d.parkBorn(order) })
}

// handleComplexBuriedOnReplay is the scanner entry: the demand is already
// acquiring, so writing the cause IS the retry (the scanner parks it) and there
// is nothing new to announce.
func (d *Dispatcher) handleComplexBuriedOnReplay(order *orders.Order, buried *BuriedError) bool {
	return d.handleComplexBurial(order, order.PayloadCode, buried, nil)
}
