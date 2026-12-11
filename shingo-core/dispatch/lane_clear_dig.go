package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The staged-order lane clear: a dig raised at the gate, for an order already
// past every planner. A robot stands at a lane's mark and cannot go in because
// a bin sits in front of its slot that nobody is coming for (no claim, no
// order, no dig planned). Every other route from buried to a dig (the finder's
// accessibility check, the group resolver, the complex re-resolve) runs before
// dispatch, so the discovery is made at the gate. The dig is an ordinary
// compound through the ordinary door (createCompoundOrder, then
// AdvanceCompoundOrder), so a hard-claimed blocker waits, a soft-held one goes
// to the ranked take, a full group waits, and a lane a dig owns is left alone.
// PIN: TestWindow3_UnclaimedMouthBinIsDugOutWithNobodyAsking

// laneClearOutcome names what a lane-clear proposal actually did.
//
// It exists because the two callers owe their requester different things. The
// gate's dweller already carries a cause explaining its wait, so every refusal
// there is silent; a buried COMPLEX demand owes the operator a queue cause and
// has to name which refusal happened. One proposer, two reporting policies —
// rather than two proposers that drift.
type laneClearOutcome int

const (
	// laneClearStarted — the dig exists and its first leg is dispatching.
	laneClearStarted laneClearOutcome = iota
	// laneClearLaneBusy — somebody holds the lane. Whatever frees it re-drives
	// every waiter, so there is nothing to arrange.
	laneClearLaneBusy
	// laneClearLaneOccupied — a robot from another order is inside the lane
	// (Hold B), so an excavation would put a second one in there with it: a
	// different fact from laneClearLaneBusy, which is about the mouth (the two
	// holds have different lifetimes, reservations/mouth.go). Its releaser is
	// CauseLaneOccupied's: the robot inside places or picks.
	laneClearLaneOccupied
	// laneClearNoShuffleSlot — congestion. The pool frees as soon as anything
	// anywhere in the group places.
	laneClearNoShuffleSlot
	// laneClearParkingHeldByDig — right of way: the group has room and it is
	// inside a lane another dig holds. Congestion on a narrower releaser, the
	// named dig releasing its lane. The dig did not start and holds nothing: this
	// is reached before any order is written.
	laneClearParkingHeldByDig
	// laneClearEpisodeAlreadyDigging — the demand this would serve already has a
	// dig running, and the releaser is that dig finishing. A buried demand
	// re-resolves onto another bin while its dig runs, finds that buried too, and
	// a second dig for the same need competes for the same parking: a closed mutual
	// hold, since right of way is a plan-time rule and both planned before either
	// took its lane. Keyed on the episode, the tie a dig has (it serves a lane, not
	// one requester). PIN: TestServiceDig_OneEpisodeGetsOneExcavationAtATime
	laneClearEpisodeAlreadyDigging
	// laneClearNothingInTheWay — the lane moved between the decision and the
	// plan. That is the outcome we wanted; re-ask.
	laneClearNothingInTheWay
	// laneClearNoGroup — the lane is in no node group, so a dig has nowhere to
	// park a blocker. Config geometry, not congestion.
	laneClearNoGroup
	// laneClearBlockerClaimed — a blocker was claimed while the dig was being
	// written. The holder is carrying it out, which is the releaser.
	laneClearBlockerClaimed
	// laneClearReadFailed — the database did not answer while the excavation was
	// being planned. Not a fact about the lane: the same question usually answers
	// on the next sweep. Waits under CauseReadFailed.
	laneClearReadFailed
	// laneClearSlotNotInLane — the target slot is a child of no lane, so there is
	// no corridor to dig. A configuration fault: no bin moving anywhere will ever
	// change it, so it fails loudly and names the slot.
	laneClearSlotNotInLane
	// laneClearBlockerAtDisabledNode — a bin in front of the target is standing
	// on a node the plant has switched off. A configuration fault of the same
	// kind as laneClearSlotNotInLane: automation may not lift that bin, so no
	// amount of waiting clears it. An engineer moves the bin or re-enables the
	// node. It names the slot and the bin so the floor knows which.
	laneClearBlockerAtDisabledNode
	// laneClearNamelessSlot — a slot the dig would go through has no name, so no
	// leg through it can be sent (NamelessSlotError). The same kind of fault
	// again: an engineer names the slot.
	laneClearNamelessSlot
	// laneClearUnplannable — anything else out of the planner. Should now be
	// empty: every remaining path is either a read or the geometry above. Kept
	// fail-closed for whatever a future planner adds.
	laneClearUnplannable
	// laneClearParentGone — the requester ended (a cancel landed) between the
	// plan and the compound write. Nothing was written and the lane is released;
	// the caller stops, failing and parking nothing.
	laneClearParentGone
)

// classifyPlanError maps an excavation planner's error onto the disposition its
// requester gets. Extracted so it can be tested for ALL its inputs at once: three
// of the four planner reads are indistinguishable from the outside (they read the
// same tables through the same store), so the only place the decision can be
// pinned exhaustively is where the decision is made.
//
// ORDER MATTERS. readFailed() answers true for ANY non-nil error that is not
// sql.ErrNoRows — including every sentinel above it — so the named outcomes have
// to be asked first. Get that backwards and a configuration fault parks forever
// under a cause nothing can clear, which is worse than the failure it replaced.
func classifyPlanError(err error) laneClearOutcome {
	switch {
	case err == nil:
		return laneClearStarted
	case errors.Is(err, ErrDigHoldsTheParking):
		// ABOVE ErrNoShuffleSlot ON PURPOSE. The two are siblings and this one is
		// the specific: it does not wrap the general one today, and if a later
		// refactor makes it wrap, this arm must still be asked first or every right-
		// of-way refusal reports as a full group and loses the order it was naming.
		return laneClearParkingHeldByDig
	case errors.Is(err, ErrLaneMouthHeld):
		// The mouth's own refusal, above ErrNoShuffleSlot for the reason right of
		// way is: it names a lane. ErrMouthUnreadable gets no arm: readFailed below
		// answers for it the same way.
		return laneClearLaneBusy
	case errors.Is(err, ErrNoShuffleSlot):
		return laneClearNoShuffleSlot
	case errors.Is(err, ErrNothingInTheWay):
		return laneClearNothingInTheWay
	case errors.Is(err, ErrSlotNotInLane):
		return laneClearSlotNotInLane
	case errors.Is(err, ErrBlockerAtDisabledNode):
		// Asked before readFailed for the reason ErrSlotNotInLane is: a plain
		// fmt.Errorf is non-nil and is not sql.ErrNoRows, so a configuration
		// fault left to the read arm would park under a cause that never clears.
		return laneClearBlockerAtDisabledNode
	case isNamelessSlot(err):
		// Before readFailed, for the same reason.
		return laneClearNamelessSlot
	case readFailed(err):
		// The same predicate the layer above already uses for the lane read — ONE
		// spelling of "the database did not answer", not a second.
		return laneClearReadFailed
	}
	return laneClearUnplannable
}

// laneClearResult is the proposal's answer. parent and steps are set only when
// the dig actually started; err carries the planner's or the transaction's own
// error for the caller's log.
type laneClearResult struct {
	outcome laneClearOutcome
	parent  *orders.Order
	steps   int
	err     error
	// blockingDig is the excavation that caused the refusal, when the refusal
	// names one — today the already-digging arm, whose whole content is "another
	// dig is serving this episode".
	//
	// CARRIED STRUCTURALLY, not parsed back out of err. The id is already in the
	// error text ("dig %d is already excavating for this episode"), and reading it
	// back would be the PayloadDesc scar: a human sentence mined for a machine
	// fact, which breaks the day somebody improves the wording.
	blockingDig int64
	// blockerClaimant and blockerBin name the hard claim that refused the dig:
	// which bin the plan could not move and which order holds it. Set only on
	// laneClearBlockerClaimed. Carried structurally, as blockingDig is, because
	// the caller asks about that order by id (is it still moving), names it in
	// the operator's wait and in the alarm.
	blockerClaimant int64
	blockerBin      int64
	// blockerCause is the cause the refusal parks under, decided here, once, by
	// the arm that read the refusal, for every consumer.
	// parkOnClaimedBlocker narrows `claimed` to dig-blocker-stopped when the
	// holder is not moving: a liveness read at park time, which stays with that
	// reader.
	blockerCause QueueCause
	// blockerPromised says which refusal this was, and the difference is the
	// releaser. False: the holder has a hard claim, so a robot is driving the
	// blocker out. True: the ranked take refused the steal because the holder's
	// demand outranked the dig, so the holder has a promise and no robot, and the
	// wait ends when that demand takes its bin or ends. The stopped-blocker
	// escalation is for claims only.
	blockerPromised bool
}

// proposeLaneClearDig is the one writer of a lane-clear dig: it takes the lane
// and writes the excavation that makes target reachable, and the demand that
// asked becomes its parent. There is no other kind of dig: a second demand
// behind the same wall does not need an ownerless excavation, only a dig on
// that lane (the one-dig-per-lane mouth claim), and an owned dig cannot outlive
// the reason for it. The plain retrieve re-parents through
// PlanningService.planBuriedReshuffle, whose planner has a target bin, where
// this one's has a target slot. PIN: TestPlainBuriedRetrieve_KeepsDemandAsItsOwnDigParent
func (d *Dispatcher) proposeLaneClearDig(lane, target *nodes.Node, requester *orders.Order) laneClearResult {
	return d.proposeLaneClearDigThen(lane, target, requester, nil, 0)
}

// proposeLaneClearDigThen is proposeLaneClearDig with legsWritten passed to the
// compound write: it runs only when the dig is written, before the requester
// moves into `reshuffling` (createCompoundOrder).
func (d *Dispatcher) proposeLaneClearDigThen(lane, target *nodes.Node, requester *orders.Order,
	legsWritten func(), aimBin int64) laneClearResult {
	if lane.ParentID == nil {
		// A lane with no group has nowhere to park a blocker. Same terminal-shaped
		// geometry planBuriedReshuffle names, and equally not worth an order.
		return laneClearResult{outcome: laneClearNoGroup}
	}
	// Ask the question the acquire will answer: a dig excludes every other owner,
	// so a lane an ordinary order holds is refused here before a parent is
	// written, not on every event after. Asked for the requester: its own mouth
	// row is not an obstacle to its own rescue.
	// PIN: TestWindow3_TheRequestersOwnMouthHoldDoesNotRefuseItsOwnRescue
	digFor := digAskerFor(requester)
	// Rows of orders parked at this lane's own mark stand outside the corridor and
	// do not refuse the dig either; the acquire below takes the same set, computed
	// the same way (CanTakeFor), so the pre-check and the acquire agree.
	atMark := stagedAtMarkOnLane(d.db, lane.ID)
	if !d.laneLock.CanTakeFor(lane.ID, digFor, atMark) {
		return laneClearResult{outcome: laneClearLaneBusy}
	}

	// Is anybody physically in there: the mouth and the inside are two holds, and
	// a complex order takes no mouth row, so a dig could otherwise take a lane
	// with a robot inside. The one writer asks once for every caller; the
	// requester is exempt, and a failed read refuses. Only the dug lane is asked;
	// parking lanes are answered at the leg. PIN: TestWindow3_ADigIsNotStartedIntoALaneWithARobotInIt
	occupants, err := reservations.OccupantsOf(d.db.DB, lane.ID)
	if err != nil {
		return laneClearResult{outcome: laneClearReadFailed, err: err}
	}
	for _, occ := range occupants {
		if !digFor.Owns(occ) {
			return laneClearResult{
				outcome: laneClearLaneOccupied,
				err:     fmt.Errorf("order %d is inside lane %s", occ, lane.Name),
			}
		}
	}

	// One episode, one excavation at a time, asked before the plan and the parent.
	// A read failure does not refuse: fail-closed would stop every dig in the
	// plant on a database stutter. For a demand with no episode the gate cannot
	// run; that is counted, not changed (noteUngatedDigProposal).
	dig, asked, err := d.db.LiveServiceDigInEpisode(requester.OriginID)
	switch {
	case err != nil:
		d.dbg("dispatch: could not check for a running dig in episode %s (%v) — proceeding",
			requester.OriginID, err)
	case !asked:
		d.noteUngatedDigProposal(requester)
	case dig != 0:
		return laneClearResult{outcome: laneClearEpisodeAlreadyDigging,
			blockingDig: dig,
			err:         fmt.Errorf("dig %d is already excavating for this episode", dig)}
	}

	// The plan asks as reservations.Anyone, so every dig-held lane in the group is
	// out of its parking: the dig has taken no lane yet and its episode runs no
	// other dig (the arm above). It is ranked for the requester, the demand it
	// carries, which may take a stranger's pending slot it outranks.
	plan, err := planLaneMouthClearFor(d.db, target, lane, *lane.ParentID, reservations.Anyone, requester.ID, ownDropOf(requester))
	if err != nil {
		// Order matters: readFailed answers true for any non-nil error that is not
		// sql.ErrNoRows, so classifyPlanError asks the named outcomes first.
		return laneClearResult{outcome: classifyPlanError(err), err: err}
	}

	// Ask the question the transaction will answer, one layer down: a blocker an
	// ordinary order hard-claims refuses the dig, so it is refused here, from the
	// plan, before a parent and a cancellation are written on every event. A
	// claimed blocker is congestion and the requester's wait was already right
	// (CauseDigBlockerClaimed). The claim CAS in the transaction stays the authority.
	// PIN: TestWindow3_ClaimedBlockerRefusesTheHealBeforeMintingAParent
	for _, step := range plan.Steps {
		if step.StepType != protocol.StepUnbury {
			continue
		}
		b, bErr := d.db.GetBin(step.BinID)
		if bErr != nil {
			// Fail closed, and as a READ rather than as a fact about the lane — the
			// same disposition every other unreadable answer on this path takes.
			return laneClearResult{outcome: laneClearReadFailed, err: bErr}
		}
		if !binIsUnclaimed(b) {
			d.dbg("dispatch: not digging %s for order %d — blocker bin %d is claimed by order %d, "+
				"which is carrying it out", lane.Name, requester.ID, step.BinID, *b.ClaimedBy)
			return laneClearResult{
				outcome:         laneClearBlockerClaimed,
				err:             fmt.Errorf("blocker bin %d is claimed by order %d", step.BinID, *b.ClaimedBy),
				blockerClaimant: *b.ClaimedBy,
				blockerBin:      step.BinID,
				// A HARD CLAIM, so a robot is carrying the blocker out. The
				// pre-check only ever catches this shape — binIsUnclaimed reads a
				// claim, and a promise is not one.
				blockerCause: CauseDigBlockerClaimed,
			}
		}
	}

	// The demand takes its own excavation: no other order is written, so
	// createCompoundOrder writes the legs under the requester, moves it into
	// `reshuffling`, and takes the lane in its hand with the legs (digLaneTake),
	// re-reading the exemption so a dweller that walked in since is seen. The
	// requester comes back through `pending` (ResumeCompound), its own work owed.
	err = d.createCompoundOrder(requester, plan, legsWritten,
		&digLaneTake{laneID: lane.ID, asker: digFor, staged: stagedAtMarkOnLane(d.db, lane.ID),
			aim: aimForDig(requester, aimBin)})
	if err != nil {
		if digLaneRefused(err) {
			return laneClearResult{outcome: laneClearLaneBusy}
		}
		// A REQUESTER THAT HAS ENDED HOLDS NOTHING: the transaction that would
		// have taken its lane rolled back, or the lane was released as its legs
		// were withdrawn (createCompoundOrder).
		if errors.Is(err, store.ErrParentGone) {
			return laneClearResult{outcome: laneClearParentGone, err: err}
		}
		// A refused dig holds nothing: the lane step rolled back with the legs, and a
		// gate-staged requester keeps the mouth row and occupancy its own hand took.
		// The refusal carries who and which (claimed or the ranked take), so the
		// caller can name the holder and park under the right cause.
		var refused *store.BlockerClaimedError
		if errors.As(err, &refused) {
			return laneClearResult{
				outcome:         laneClearBlockerClaimed,
				err:             err,
				blockerClaimant: refused.HolderID,
				blockerBin:      refused.BinID,
				blockerPromised: refused.Promised,
				blockerCause:    digBlockerCause(err),
			}
		}
		if errors.Is(err, store.ErrBlockerClaimed) {
			// The untyped sentinel: a claim refused the dig and nothing said which
			// kind. digBlockerCause answers `claimed` for it, which is both the
			// commoner shape and the one whose sentence describes a drive already
			// under way rather than a queue position.
			return laneClearResult{outcome: laneClearBlockerClaimed, err: err,
				blockerCause: digBlockerCause(err)}
		}
		// THE VERDICT RE-ASKED IN THE HAND REFUSED IT (plan.DigStillFits): the
		// same refusals the plan-time verdict makes, so the same waits.
		if errors.Is(err, ErrNoShuffleSlot) || errors.Is(err, ErrLaneMouthHeld) {
			return laneClearResult{outcome: classifyPlanError(err), err: err}
		}
		return laneClearResult{outcome: laneClearUnplannable, err: err}
	}
	return laneClearResult{outcome: laneClearStarted, parent: requester, steps: len(plan.Steps)}
}

// binIsUnclaimed is the plan-time pre-check of a dig's blocker claims. It is
// not the authority: the leg's claim at its handover is
// (store.ClaimCompoundLegBinTx), tested and taken under one lock, and a stale
// read here lands there (the leg rests pending under the blocker cause). It is
// not the liveness question either (blockersSpokenFor): it asks may this dig
// take this bin, which a live order's claim answers no, since a claim held
// through a legitimate long wait at a station is a robot mid-job. A stopped
// holder gets a named wait and an alarm, not a stolen bin.
func binIsUnclaimed(b *bins.Bin) bool { return b != nil && b.ClaimedBy == nil }

// ownDropOf is the demand a lane-clear dig carries, as the dig verdict counts
// it: the groups its drops name (domain.OwnDrop). Read off the steps already in
// hand; a step list that does not parse owes nothing, which is the verdict's
// answer before the demand's drop was counted.
func ownDropOf(requester *orders.Order) domain.OwnDrop {
	own := domain.OwnDrop{DemandID: requester.ID}
	if requester.StepsJSON == "" {
		return own
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(requester.StepsJSON), &steps) != nil {
		return own
	}
	for _, s := range steps {
		if s.Action == protocol.ActionDropoff && s.Group != "" {
			own.Groups = append(own.Groups, s.Group)
		}
	}
	return own
}
