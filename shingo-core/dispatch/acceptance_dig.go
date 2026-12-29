package dispatch

import (
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The acceptance arm: a staged order digs its own lane open. The rule a
// demand follows at resolve (it locks its bin's lane and, if the bin is
// buried, summons its own digs) applies when a staged order's lane step comes
// due, with its robot standing at the mark:
//
//	CLEAR  → claim the bin, LOCK the lane, THEN append the tail.
//	BURIED → LOCK the lane, summon ITS OWN digs, and the robot keeps standing
//	         at the mark until they finish.
//
// The robot's plan is intact and only preceded by a dig chapter, so it resumes
// by the splice-append, not through the queue, and no status moves (staged to
// reshuffling is no legal transition). The staged robot does not work the
// excavation; the dig children dispatch like any other work.
// PIN: TestAcceptance_NoAppendWhileItsOwnChapterIsOpen

// acceptanceRequest is a staged order the oracle answered BURIED for, plus the
// node its step works and the wall it is behind.
type acceptanceRequest struct {
	order    *orders.Order
	entry    *nodes.Node
	blockers []reshuffleBlocker
}

// acceptanceDigNeeded reports whether this candidate's refusal is the shape a
// dig fixes: bins physically in the corridor, nobody coming for them. It is
// asked of every candidate the pass did not release, whatever the refusal
// reason, because any of them can sit on the same wall; the question is the
// physics, read directly, four facts: something stands in front of the entry
// slot; a store's own slot is free (else its problem is its destination, not
// the wall); nobody live is coming for any blocker (blockersSpokenFor, the
// liveness-scoped predicate the dissolve path uses, so a dead claim does not
// stand in a dig's way); and the lane is otherwise quiet. A read that fails
// answers no: the order keeps dwelling and is asked again.
// PIN: TestAcceptanceDig_TellsASlowClaimantFromAStoppedOne
func (d *Dispatcher) acceptanceDigNeeded(lane *nodes.Node, c gateCandidate) (acceptanceRequest, bool) {
	blockers, err := findBuriedBlockers(d.db, c.node.ID)
	if err != nil {
		log.Printf("lane gate: could not read what is in front of %s for order %d: %v — "+
			"not summoning a dig", c.node.Name, c.order.ID, err)
		return acceptanceRequest{}, false
	}
	if len(blockers) == 0 {
		return acceptanceRequest{}, false // fact 1: nothing physical in the way
	}

	if !c.retrieve {
		// fact 2: a store's own slot must be empty, or the wall is not its problem.
		here, bErr := d.db.ListBinsByNode(c.node.ID)
		if bErr != nil {
			log.Printf("lane gate: could not read slot %s for order %d: %v — not summoning a dig",
				c.node.Name, c.order.ID, bErr)
			return acceptanceRequest{}, false
		}
		if len(here) > 0 {
			return acceptanceRequest{}, false
		}
	}

	spokenFor, lErr := d.blockersSpokenFor(blockers)
	if lErr != nil {
		// Unreadable answers NO, like every other read in this function: the
		// disposition for "I could not tell" is to leave the order dwelling and
		// re-ask, and digging into a lane whose claims we could not read is the
		// expensive direction to be wrong in.
		log.Printf("lane gate: could not read who is coming for the blockers in front of %s for "+
			"order %d: %v — not summoning a dig", c.node.Name, c.order.ID, lErr)
		return acceptanceRequest{}, false
	}
	if spokenFor {
		// fact 3: somebody IS coming, and that somebody is moving. This is the
		// floor's ordinary wait and it ends by itself when that robot carries the
		// bin out.
		d.dbg("lane gate: order %d is walled in %s and at least one blocker has a LIVE claimant — "+
			"waiting", c.order.ID, lane.Name)
		return acceptanceRequest{}, false
	}

	occupants, err := reservations.OccupantsOf(d.db.DB, lane.ID)
	if err != nil {
		log.Printf("lane gate: could not read occupants of %s: %v — not summoning a dig", lane.Name, err)
		return acceptanceRequest{}, false
	}
	for _, occ := range occupants {
		if occ != c.order.ID {
			// fact 4: somebody is in there working. Let them finish.
			return acceptanceRequest{}, false
		}
	}

	return acceptanceRequest{order: c.order, entry: c.node, blockers: blockers}, true
}

// summonOwnDigs is the BURIED arm, called outside the evaluator's per-lane
// mutex: creating a compound dispatches its first leg synchronously, which
// emits, and subscribers on this goroutine re-enter the evaluator for this
// lane (the mutex is not reentrant). The first act of ownership is the lock:
// the order took its source lane at resolve, and proposeLaneClearDig takes the
// lane again in the requester's name before writing a child (idempotent on a
// lock it holds, admitMouth's admitIdempotent), which acquires it when the
// step's lane is not the one it resolved into. A summon before the lock would
// leave the corridor open to traffic for the length of an excavation.
func (d *Dispatcher) summonOwnDigs(lane *nodes.Node, req acceptanceRequest) {
	defer d.endSummon(req.order.ID) // taken by the pass that decided this summon
	res := d.proposeLaneClearDig(lane, req.entry, req.order)
	switch res.outcome {
	case laneClearStarted:
		log.Printf("lane gate: order %d is walled at %s and has summoned its own dig (%d steps). Its "+
			"robot stays at the mark holding its bin; when the chapter closes Core appends its tail "+
			"where it stands", req.order.ID, lane.Name, res.steps)
	case laneClearLaneBusy:
		// Someone else owns the corridor. An ordinary wait with a real releaser,
		// and the row already carries the classifier's cause saying so.
		d.dbg("lane gate: order %d cannot dig %s open — the lane is held", req.order.ID, lane.Name)
	case laneClearBlockerClaimed:
		if res.blockerPromised {
			// A ranked refusal is not the claimed one and must not reach
			// parkOnClaimedBlocker: a promise-holder has no robot to ask about, and the
			// escalation would call an engineer out on a demand that is only ahead in the
			// queue. Its wait ends when that demand takes its bin or ends.
			log.Printf("lane gate: order %d is walled at %s and yielded the dig — bin %d is promised "+
				"to order %d, whose demand outranks it. No robot is moving that bin; the wait ends "+
				"when order %d takes it or ends",
				req.order.ID, lane.Name, res.blockerBin, res.blockerClaimant, res.blockerClaimant)
			d.setQueueReason(req.order, protocol.QueueStorageRearranging, res.blockerCause,
				buriedIn(d.db, QueueParams{Lane: lane.Name, Payload: req.order.PayloadCode,
					HolderOrderID: res.blockerClaimant}))
			return
		}
		d.parkOnClaimedBlocker(lane, req, res)
	case laneClearNothingInTheWay:
		d.dbg("lane gate: order %d needs no dig at %s after all — the lane changed under the verdict",
			req.order.ID, lane.Name)
	case laneClearParentGone:
		// The order ended while its dig was being written: nothing was written, the
		// lane is released, and there is nobody left to fail or park.
		d.dbg("lane gate: order %d ended while its dig at %s was planned — no dig", req.order.ID, lane.Name)
	case laneClearLaneOccupied, laneClearNoShuffleSlot, laneClearParkingHeldByDig,
		laneClearEpisodeAlreadyDigging:
		// Congestion, each with its own live releaser, and the classifier's cause
		// on the row already names the one that applies. Nothing to arrange.
		d.dbg("lane gate: order %d cannot dig %s open yet (%v)", req.order.ID, lane.Name, res.outcome)
	case laneClearNoGroup, laneClearSlotNotInLane, laneClearBlockerAtDisabledNode, laneClearNamelessSlot, laneClearUnplannable:
		// Geometry and configuration (the lane in no group, a slot in no lane, a
		// blocker on a switched-off node, an unbuildable plan) is loud, as on the
		// complex path: nothing in the plant clears it, so the dweller's wait has no
		// releaser, and res.err names the slot. The order is not failed (a committed
		// robot cannot be re-planned); the next pass re-asks.
		// PIN: TestSummonOwnDigs_GeometryFaultIsLoudAndNamesTheSlot
		log.Printf("lane gate: order %d is walled at %s (entry %s) and no dig can be planned there "+
			"(%v): %v — the robot is waiting on a corridor nothing is going to open; this is a "+
			"configuration fault, not congestion",
			req.order.ID, lane.Name, req.entry.Name, res.outcome, res.err)
	default:
		// Anything a future outcome adds. Held to the old default's shape — loud,
		// floor untouched — so an unnamed outcome can never fall silent just by
		// existing.
		log.Printf("lane gate: order %d could not dig %s open (%v): %v",
			req.order.ID, lane.Name, res.outcome, res.err)
	}
}

// StoppedBlockerAction is the recovery-action name a dig blocked by a STOPPED
// order is filed under. EXPORTED so the log line and the row it points at cannot
// drift — a reader told to search recovery_actions for a name that is not the one
// written there is worse served than one told nothing.
const StoppedBlockerAction = "dig_blocker_order_stopped"

// parkOnClaimedBlocker splits a plan refused because a bin it must move is
// hard-claimed into the two waits behind it. The holder moving: a robot is
// carrying the wall out, ordinary congestion. The holder stopped without
// ending: nothing will move that bin (the claim CAS does not take it from a
// live order, the orphan sweep reaches only terminal holders, and no timer
// reaps it), so the releaser is a person and the alarm names who and what.
// Only this arm can tell them apart, because it asked blockersSpokenFor before
// summoning. The alarm fires on the edge of a new wait (setQueueReason reports
// a changed row), not on every pass this arm re-runs.
// PIN: TestSummonOwnDigs_StoppedBlockerNamesTheOrderAndCallsAHuman
func (d *Dispatcher) parkOnClaimedBlocker(lane *nodes.Node, req acceptanceRequest, res laneClearResult) {
	// Is the holder stopped, or is this dig why it stopped? Asked before the
	// liveness question: a holder refused at this dig's own lane is not touched,
	// so it ages into "stopped" however healthy it is.
	// PIN: TestSummonOwnDigs_AWalledBlockerIsNotAccused
	if d.blockerIsWalledByThisDig(lane, res.blockerClaimant) {
		if d.setQueueReason(req.order, protocol.QueueStorageRearranging, CauseDigBlockerWaitsOnThisDig,
			buriedIn(d.db, QueueParams{Lane: lane.Name, HolderOrderID: res.blockerClaimant})) {
			log.Printf("lane gate: !! DEADLOCK on %s: order %d holds this dig's lane and waits for "+
				"order %d to move bin %d — but order %d is refused on THIS lane by THIS dig's own "+
				"lock, so neither can proceed. Order %d is NOT faulty; the lane has to be released "+
				"for it. No stopped-blocker alarm is filed: it would name a healthy order.",
				lane.Name, req.order.ID, res.blockerClaimant, res.blockerBin, res.blockerClaimant,
				res.blockerClaimant)
		}
		return
	}

	stopped, still, err := d.claimantStopped(res.blockerClaimant)
	if err != nil {
		// Unreadable answers "congestion", which is the direction that costs
		// nothing: the wait stays quiet, the next pass re-asks, and we have not
		// called an engineer out on a database hiccup.
		log.Printf("lane gate: could not read whether order %d (holding bin %d in front of order %d) "+
			"is still moving: %v — waiting under the ordinary claimed-blocker cause",
			res.blockerClaimant, res.blockerBin, req.order.ID, err)
		stopped = false
	}
	if !stopped {
		// A robot is already carrying the wall out. The wait ends when it does —
		// which is what the producer's cause says, and this arm does not re-decide
		// it. What this arm decides is the NARROWING below: the holder is not
		// moving, so the wait is not a drive at all.
		d.setQueueReason(req.order, protocol.QueueStorageRearranging, res.blockerCause,
			buriedIn(d.db, QueueParams{Lane: lane.Name}))
		return
	}

	if !d.setQueueReason(req.order, protocol.QueueStorageRearranging, CauseDigBlockerStopped,
		buriedIn(d.db, QueueParams{Lane: lane.Name, StoppedOrderID: res.blockerClaimant})) {
		return // already standing under this wait; the row said so once and still does
	}

	detail := fmt.Sprintf("STOPPED ORDER IS BLOCKING A DIG: order %d has a robot standing at %s and "+
		"cannot get in, because bin %d in front of it is hard-claimed by ORDER %d — and order %d has "+
		"not moved for %s. Nothing automatic will clear this: the claim is not taken from a live "+
		"order, the orphan sweep only releases claims held by TERMINAL orders, and this house does "+
		"not reap holds on a timer. RESOLVE ORDER %d BY HAND — it is usually a configuration fault "+
		"or a genuine breakdown. The moment it moves, is cancelled, or gives up its claim, the next "+
		"lane pass plans the dig and the waiting robot goes. IF ORDER %d TURNS OUT TO BE FINE, that "+
		"is the named watch item: a robot legitimately sitting at a jack-unload can exceed this "+
		"window (measured p50 91s, max 959s), and one confirmed false alarm is the trigger to split "+
		"it from the re-plan window.",
		req.order.ID, lane.Name, res.blockerBin, res.blockerClaimant, res.blockerClaimant,
		still.Round(time.Second), res.blockerClaimant, res.blockerClaimant)

	log.Printf("lane gate: !! %s", detail)
	if err := d.db.RecordRecoveryAction(StoppedBlockerAction, "order", res.blockerClaimant,
		detail, "system"); err != nil {
		log.Printf("lane gate: could not record the stopped blocker %d for order %d: %v",
			res.blockerClaimant, req.order.ID, err)
	}
}

// blockerIsWalledByThisDig reports whether the order holding our blocker is
// itself refused at the lane this dig holds, the circular wait behind
// CauseDigBlockerWaitsOnThisDig: its queue_cause is a refusal by an exclusive
// mouth hold, and that hold is ours. Both facts are on the rows; neither is
// timing. Every unreadable answer returns false, handing the question back to
// the stall window: at worst a healthy order is named, where a guessed true
// would suppress a real stopped-blocker alarm.
func (d *Dispatcher) blockerIsWalledByThisDig(lane *nodes.Node, claimantID int64) bool {
	if lane == nil || claimantID == 0 {
		return false
	}
	claimant, err := d.db.GetOrder(claimantID)
	if err != nil || claimant == nil {
		return false
	}
	// A refusal produced by an exclusive mouth hold. Any other cause — a station
	// wait, a slot shortage, a fleet fault, or none at all — means the holder is
	// stopped for a reason that is not us, and the stall window is the right
	// question for it.
	switch QueueCause(claimant.QueueCause) {
	case CauseLaneDigActive, CauseLaneHeldSource:
	default:
		return false
	}
	// And the exclusive hold on this lane is ours. laneOwnerFor resolves a child
	// to its compound parent, which is who actually owns the row.
	owner, ok := d.laneOwnerFor(claimantID)
	if !ok {
		return false
	}
	excavator, xErr := d.laneLock.ExcavationOwner(lane.ID)
	if xErr != nil || excavator == 0 {
		return false
	}
	// The holder must not be the excavation's own family — a child working inside
	// its parent's dig is not walled by it, and reporting a deadlock there would
	// hide a real stall inside a compound.
	return excavator != claimantID && excavator != owner
}

// beginSummon claims the right to summon orderID's own dig, or reports that a
// pass has already decided one that is not yet written. endSummon gives it back.
// The claim spans the gap between deciding under the lane's gate lock and
// writing the chapter outside it; after that, hasOpenDigChapter answers.
func (d *Dispatcher) beginSummon(orderID int64) bool {
	d.summonMu.Lock()
	defer d.summonMu.Unlock()
	if d.summoning[orderID] {
		return false
	}
	if d.summoning == nil {
		d.summoning = map[int64]bool{}
	}
	d.summoning[orderID] = true
	return true
}

func (d *Dispatcher) summonInFlight(orderID int64) bool {
	d.summonMu.Lock()
	defer d.summonMu.Unlock()
	return d.summoning[orderID]
}

func (d *Dispatcher) endSummon(orderID int64) {
	d.summonMu.Lock()
	defer d.summonMu.Unlock()
	delete(d.summoning, orderID)
}
