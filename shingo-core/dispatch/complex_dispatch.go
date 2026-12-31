package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/fleet"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// dispatchStep carries a phase helper's decision back to the DispatchPreparedComplex
// orchestrator. done=true means the phase parked, failed, or skipped the order and
// the orchestrator must return err verbatim; done=false (the zero value) means the
// phase completed and control proceeds to the next phase. It lives only at the
// orchestrator boundary — phases that consume the package's native reserveOutcome
// enum collapse it to a dispatchStep at their return rather than surfacing it up.
type dispatchStep struct {
	done bool
	err  error
	// byChoice marks a stop the plan's own group choices caused (a group with no
	// room for the choice as made), the one preparation stop a re-made choice can
	// cure (remakeAfter).
	byChoice bool
	// moot marks a leg that found no old bin to take away, for the caller to
	// skip (skipMoot): a pair's only once its partner's robot is sent.
	moot bool
	// exchanged marks a stop where a claim exchange answered a burial
	// (claim_exchange.go): nothing was parked, and the demand is acquired again
	// at once, on the plan and the hold the exchange wrote.
	exchanged bool
}

// DispatchPreparedComplex performs the side-effecting tail of complex-order
// dispatch: the hand (bins, slots, lanes) and the fleet create; the fleet's
// yes writes `dispatched`. The order must carry StepsJSON and be acquiring
// (pending or queued). It is called from the fulfillment scanner (its one
// acquire for a door, and tryFulfill on the bin and order events that free a
// slot). A refusal it can wait out (no bin, no slot, a lane, a partner not
// yet received) parks the order with a queue reason and returns an error the
// scanner logs; what it cannot (unparseable steps, a fleet rejection, a
// partner refused at intake) fails it through lifecycle.Fail.
func (d *Dispatcher) DispatchPreparedComplex(order *orders.Order) error {
	// Defense in depth: the scanner gates on acquiring before calling, and a
	// direct caller must too; proceeding on a non-acquiring order would
	// re-dispatch a parent mid-reshuffle. A non-acquiring order is a no-op (nil).
	if !order.Acquiring() {
		d.dbg("complex: DispatchPreparedComplex called with status=%s, ask %q (want pending/queued, no ask); skipping",
			order.Status, order.AskedVendorOrderID)
		return nil
	}

	// The pair is the unit of work when there is one: a coordinated order
	// dispatches both legs in this pass or neither, forked on pair structure,
	// never SwapMode (complex_pair.go). A solo order falls through.
	legs, wait := d.coordinatedPairLegs(order)
	if wait != nil {
		if wait.unread != nil {
			return d.parkUnreadPair(order, wait.unread)
		}
		if wait.refused != nil {
			return d.failForRefusedPartner(order, wait.refused)
		}
		return d.parkPairAwaitingPartner(order, wait.partner)
	}
	if len(legs) > 1 {
		return d.dispatchPairInOnePass(order, legs)
	}

	resolvedSteps, hand, _, st := d.prepareComplexHand(order, &pairPass{})
	if st.exchanged {
		// A claim exchange gave this order the mouth bin: acquire it once more
		// now, on the plan and hold the exchange wrote, rather than at the next
		// pass.
		if fresh, err := d.db.GetOrder(order.ID); err == nil && fresh != nil && fresh.Acquiring() {
			*order = *fresh
			resolvedSteps, hand, _, st = d.prepareComplexHand(order, &pairPass{})
		}
	}
	if st.moot {
		return d.skipMoot(order)
	}
	if st.done {
		return st.err
	}
	return d.dispatchComplexToFleet(order, resolvedSteps, hand)
}

// prepareComplexHand is a complex order's acquisition up to, and not
// including, anything hard: prepare, the swap gates, the destination's and the
// sources' soft reserves, and the lane verdict. It returns the hand (the
// slots and bins to confirm, the lane mouths to take) and the pickups it
// soft-reserved; dispatchComplexToFleet, or commitPairToFleet for a pair,
// commits it in one transaction with the occupancy and the ask. A wait keeps
// soft reservations only, which the hand's confirm is guarded by. The
// order's saved group choices are re-made on the pass that reaches the hand,
// or after a stop a choice caused (remakeAfter), and the allocator moves the
// holds with them; a stop for anything else re-makes nothing.
func (d *Dispatcher) prepareComplexHand(order *orders.Order, pc *pairPass) ([]resolvedStep, Hand, []reservedPickup, dispatchStep) {
	steps, hand, assigned, st, at := d.prepareComplexHandWith(order, pc, false)
	if !d.remakeAfter(order, at) {
		return steps, hand, assigned, st
	}
	steps, hand, assigned, st, _ = d.prepareComplexHandWith(order, pc, true)
	return steps, hand, assigned, st
}

// handPhase is where a run of the acquisition phases stopped.
type handPhase int

const (
	phasePrepare      handPhase = iota // stopped resolving a group choice (byChoice)
	phasePrepareOther                  // stopped in preparation for anything else
	phaseSwapGates
	phaseDestination
	phaseSources
	phaseHand
	phaseLanes
	phaseReached // the run built the hand
)

// remakeAfter says whether a run that stopped at phase at is followed by one that
// re-makes the plan's group choices. It is the choices' own business, and nothing
// else's: a run that reached the hand re-makes them before they are taken; one
// stopped by its destination re-makes them only if a drop is a group choice, one
// stopped by its sources only if a pickup is; one stopped in preparation if any
// step is. A run stopped by the swap gates, the hand or the lanes waits on
// something no group choice changes, and re-making there is the cost item 7
// counted. Read off the stored plan: a run stopped in preparation returns none.
func (d *Dispatcher) remakeAfter(order *orders.Order, at handPhase) bool {
	if at != phasePrepare && at != phaseDestination && at != phaseSources && at != phaseReached {
		return false
	}
	fresh, err := d.db.GetOrder(order.ID)
	if err != nil || fresh == nil || fresh.StepsJSON == "" {
		return false
	}
	var stored []resolvedStep
	if json.Unmarshal([]byte(fresh.StepsJSON), &stored) != nil {
		return false
	}
	intent := asIntent(stored)
	drop, pickup, reverted := false, false, false
	for i := range stored {
		if stored[i].Action == protocol.ActionDropoff && stored[i].Group != "" && stored[i].Node == stored[i].Group {
			reverted = true // the destination phase put an occupied drop back to its group
		}
		if intent[i].Node == stored[i].Node {
			continue
		}
		switch stored[i].Action {
		case protocol.ActionDropoff:
			drop = true
		case protocol.ActionPickup:
			pickup = true
		}
	}
	switch at {
	case phaseDestination:
		// A drop still naming its group here was reverted by this run (a
		// preparation that failed to resolve one stops in phasePrepare and is not
		// re-run: it would fail the same way, which is packed's ngrp-resolve
		// population at every pass).
		return drop || reverted
	case phaseSources:
		return pickup
	}
	return drop || pickup
}

// heldBinNodes is the set of nodes the order's soft-held bins stand on: the
// pickups asIntent keeps as chosen (asIntentKeeping). Read only on a run that
// re-makes; holds that do not read are an error, for a pickup chosen again lets go
// of the bin held for the last choice.
func (d *Dispatcher) heldBinNodes(order *orders.Order) (map[string]bool, error) {
	held, err := d.allocator.heldReservations(order.ID)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, h := range held {
		if h.kind == reservations.KindBin && h.nodeName != "" {
			out[h.nodeName] = true
		}
	}
	return out, nil
}

// prepareComplexHandWith is one run of the acquisition phases; remake re-makes
// the plan's group choices first (asIntent). It reports where it stopped.
func (d *Dispatcher) prepareComplexHandWith(order *orders.Order, pc *pairPass, remake bool) ([]resolvedStep, Hand, []reservedPickup, dispatchStep, handPhase) {
	resolvedSteps, st := d.prepareComplexSteps(order, pc, remake)
	if st.done {
		if !st.byChoice {
			return nil, Hand{}, nil, st, phasePrepareOther
		}
		return nil, Hand{}, nil, st, phasePrepare
	}
	// The attempt's one read of its plan's nodes (attemptNodes), for the phases
	// that walk the steps again: the destination's gates and slot needs, the
	// sources, the hand's, the lanes verdict and the commit. Dropped with the
	// attempt.
	reads := readAttemptNodes(d.db, resolvedSteps)
	if st := d.applySwapGates(order); st.done {
		return nil, Hand{}, nil, st, phaseSwapGates
	}
	if st := d.reserveComplexDestination(order, resolvedSteps, pc, reads); st.done {
		return nil, Hand{}, nil, st, phaseDestination
	}
	plan, assigned, st := d.reserveComplexSources(order, resolvedSteps, reads)
	if st.done {
		return nil, Hand{}, nil, st, phaseSources
	}
	resolvedSteps = plan.ResolvedSteps
	hand, st := d.handFromComplexPlan(order, plan, assigned, reads)
	if st.done {
		return nil, Hand{}, nil, st, phaseHand
	}
	if st := d.admitComplexLanesVerdict(order, resolvedSteps, reads); st.done {
		return nil, Hand{}, nil, st, phaseLanes
	}
	// The commit walks the same plan again (the splice, the nodes it enters, the
	// seam assertion): the hand carries the attempt's read to it (Hand.reads).
	hand.reads = reads
	return resolvedSteps, hand, assigned, dispatchStep{}, phaseReached
}

// handFromComplexPlan turns a complete soft reserve into the hand that
// confirms it: every slot the plan drops into exclusively (with the bins its
// own earlier pickups take first), and every reserved pickup bin. The claim
// SQL is owner-idempotent (TestConfirmHealsClaimedButPendingBin). The order's
// bin pointer and order_bins rows are written here, before the hand and the
// lanes: they are the plan, not holds, and a refused hand leaves them naming
// soft-held bins for the next pass to rewrite.
func (d *Dispatcher) handFromComplexPlan(order *orders.Order, plan *ComplexPlan, assigned []reservedPickup, reads nodeReads) (Hand, dispatchStep) {
	a := d.allocator
	steps := plan.ResolvedSteps
	claimFailed := func(detail string) (Hand, dispatchStep) {
		d.setQueueReason(order, protocol.QueueWaitingForMaterial, CauseClaimFailed,
			QueueParams{Payload: order.PayloadCode})
		d.dbg("complex: order %d held on claim_failed: %s", order.ID, detail)
		return Hand{}, dispatchStep{done: true, err: &planningError{Code: codeClaimFailed, Detail: detail}}
	}
	unread := func(err error) (Hand, dispatchStep) {
		d.parkUnread(order, protocol.QueueWaitingForSlot, err)
		return Hand{}, dispatchStep{done: true, err: err}
	}

	var hand Hand
	needs, err := a.slotNeedsOver(reads, steps)
	if err != nil {
		return unread(err)
	}
	for _, sn := range needs {
		node, gerr := reads.GetNodeByDotName(sn.nodeName)
		if readFailed(gerr) {
			return unread(notRead("slot "+sn.nodeName, gerr))
		}
		if gerr != nil || node == nil {
			return claimFailed(fmt.Sprintf("confirm slot %s for order %d: node unresolved", sn.nodeName, order.ID))
		}
		// A gated group drop stays paper until release: its slot is chosen across
		// the group again when the robot stands at the group's spot, and the release
		// hand takes it then (DB.ConfirmReleaseDrop). A relay, a person-named slot and
		// a group without lanes are confirmed here.
		if gatedGroupDrop(order, steps, sn.stepIndex, node) {
			continue
		}
		// A set-down a gate credited this pass carries the slot book's answer
		// (Step.Credit: Taken is what its own earlier pickups take), so the slot
		// is not read again. A standing sibling's credit names the bin the slot
		// claim may credit to it (ClaimSlotTx's partner arm, which re-checks
		// inside the claim that the sibling holds it, is live and is linked).
		var takenFirst []int64
		credit := steps[sn.stepIndex].Credit
		if credit != nil {
			takenFirst = credit.Taken
		} else {
			_, tf, oerr := a.binsAtStep(reads, order, steps, sn.stepIndex, sn.nodeName)
			if oerr != nil {
				return unread(notRead("slot "+sn.nodeName, oerr))
			}
			takenFirst = tf
		}
		slot := HandSlot{Node: node, TakenFirst: takenFirst}
		if st := partnerStamp(steps[sn.stepIndex]); st != nil {
			slot.Partner, slot.PartnerTaken = st.Partner, []int64{st.Bin}
		} else if standingCredit(credit) {
			slot.Partner, slot.PartnerTaken = credit.Partner, []int64{credit.Bin}
		}
		hand.Slots = append(hand.Slots, slot)
		nodeID, name := node.ID, sn.nodeName
		hand.AfterCommit = append(hand.AfterCommit, func() {
			d.db.AppendAudit("node", nodeID, "slot_claimed", "",
				fmt.Sprintf("complex order %d slot confirm at %s", order.ID, name), "system")
		})
	}

	if len(assigned) == 0 {
		detail := fmt.Sprintf("complex order %d has no source pickup", order.ID)
		d.failOrderInternal(order, codeNoBin, detail)
		return Hand{}, dispatchStep{done: true, err: &planningError{Code: codeNoBin, Detail: detail}}
	}
	claimed := make([]claimedBin, 0, len(assigned))
	for _, rp := range assigned {
		hand.Bins = append(hand.Bins, HandBin{BinID: rp.binID})
		binID, name := rp.binID, rp.nodeName
		hand.AfterCommit = append(hand.AfterCommit, func() {
			d.db.AppendAudit("bin", binID, "claimed", "",
				fmt.Sprintf("complex order %d confirm at %s", order.ID, name), "system")
		})
		claimed = append(claimed, claimedBin{binID: rp.binID, stepIndex: rp.stepIndex, nodeName: rp.nodeName})
	}
	if err := a.recordClaimedBins(order, steps, claimed); err != nil {
		if ownerEnded(err) {
			d.dbg("complex: order %d ended before its carts were written: nothing held", order.ID)
		} else {
			log.Printf("dispatch: order %d: its carts were not recorded, so it is not handed to the fleet: %v", order.ID, err)
		}
		return Hand{}, dispatchStep{done: true, err: err}
	}
	return hand, dispatchStep{}
}

// admitComplexLanesVerdict is the lane question with no row written: the
// physical admission, which admits every marked lane and can only fail to read
// one, and the tripwire on a plan that revisits a lane it leaves
// (refuseLaneRevisit). A coordinated order takes no mouth hold: every lane is
// marked, and its entry is the gate's (gateEntryVerdict, at the tail append).
func (d *Dispatcher) admitComplexLanesVerdict(order *orders.Order, resolvedSteps []resolvedStep, reads nodeReads) dispatchStep {
	// THE ADMISSION IS A READ HERE. skipsForComplexEntry declares the gate owns the
	// entry, and every lane is marked, so admitPlan admits every lane this plan
	// names and refuses nothing: the in-lane questions are asked at the tail
	// append. What it can still say is that a lane could not be read.
	if _, err := d.admitPlan(order, resolvedSteps, skipsForComplexEntry, reads); err != nil {
		// FAIL CLOSED, with a cause that says so. An unreadable lane is a busy
		// lane; an undetermined answer is Core declining, not a lane that is
		// honestly occupied, and the two are investigated differently.
		log.Printf("dispatch: admission for complex order %d: %v (holding)", order.ID, err)
		d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseAdmissionError,
			QueueParams{Destination: order.DeliveryNode})
		return dispatchStep{done: true, err: err}
	}

	hErr := d.refuseLaneRevisit(resolvedSteps, reads)
	// One of these errors is not a wait: a LaneRevisitError is a malformed plan
	// (it picks from a lane, leaves and comes back) that no retry changes, so it
	// terminates as `structural` with the tripwire's sentence, loudly, since the
	// shape has no producer and the first should be read.
	if revisit, ok := errors.AsType[*LaneRevisitError](hErr); ok {
		log.Printf("dispatch: REFUSING complex order %d — %v", order.ID, revisit)
		d.failOrderInternal(order, codeStructural, revisit.Error())
		return dispatchStep{done: true, err: hErr}
	}
	if hErr != nil {
		log.Printf("dispatch: walking complex order %d's lanes: %v (holding)", order.ID, hErr)
		d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseLaneAcquireError,
			QueueParams{Destination: order.DeliveryNode})
		return dispatchStep{done: true, err: hErr}
	}
	return dispatchStep{}
}

// loadPlan reads the order's plan as sent, which is what each pass starts from,
// beside the stored steps a change is measured against. A plan a refused create
// left spliced loses its waits (withoutInsertedWaits; the splice re-inserts
// them), and one a restart left fitted reads as it was sent (plan.AsSent). A
// queued order keeps its intent, not a choice made on an earlier pass: with
// remake every group choice is made again (asIntent; prepareComplexHand says when).
func (d *Dispatcher) loadPlan(order *orders.Order, remake bool) (sent, stored []resolvedStep, err error) {
	if err := json.Unmarshal([]byte(order.StepsJSON), &stored); err != nil {
		return nil, nil, fmt.Errorf("parse stored steps: %w", err)
	}
	stored = withoutInsertedWaits(stored)
	sent = plan.AsSent(stored)
	if remake {
		held, err := d.heldBinNodes(order)
		if err != nil {
			return nil, nil, err
		}
		sent = asIntentKeeping(sent, held)
	}
	return sent, stored, nil
}

// prepareComplexSteps fits the order's plan to the floor, then re-resolves and
// widens it (Phase A), persisting any changes, and returns the resolved slice for
// the later phases to read. It owns the re-resolution state machine: NGRP re-resolve (buried→replay /
// capacity→queue / other→fail), supply-pickup widening (found / wait / reshuffle /
// structural-fail), the persist-changed-steps + endpoint re-extract block, and the
// dedicated-loader placement. done=true means the order was parked or terminalized
// here and the orchestrator returns st.err verbatim; on done=false the returned
// slice is the single source of truth the read-only phases B–E consume.
func (d *Dispatcher) prepareComplexSteps(order *orders.Order, pc *pairPass, remake bool) ([]resolvedStep, dispatchStep) {
	resolvedSteps, stored, err := d.loadPlan(order, remake)
	if err != nil {
		return nil, d.stopOnPlan(order, err)
	}

	// Before anything is looked for: a bin already on its spot is not fetched, so
	// a dry or buried source does not hold the order.
	resolvedSteps, st := d.fitToFloor(order, resolvedSteps, pc)
	if st.done {
		return nil, st
	}

	// Re-resolve any step still naming an NGRP (it could not answer at intake):
	// capacity failure stays queued with the resolver's reason, a read that failed
	// waits for the database, other errors fail invalid_steps, success persists the
	// chosen children. A resuming parent asks as itself, since after an expose dig
	// it holds the lane it uncovered.
	newSteps, _, rerr := d.reResolveComplexStepsFor(order, resolvedSteps, digAskerFor(order), pc)
	if rerr != nil {
		class, payload := classifyResolutionError(rerr)
		switch class {
		case ResolutionBuried:
			buriedErr := payload.(*BuriedError)
			d.dbg("complex: order %d buried — bin %d in lane %d", order.ID, buriedErr.Bin.ID, buriedErr.LaneID)
			swapped := d.handleComplexBurial(order, buriedErr)
			return nil, dispatchStep{done: true, err: rerr, exchanged: swapped}
		case ResolutionCapacity:
			capDetail := capacityDetailFrom(payload)
			code := queueCodeForCapacity(capDetail.kindOf())
			d.setQueueReason(order, code, causeForCapacity(capDetail),
				queueParamsForCapacity(capDetail, capDetail.partShort(resolvedSteps, order.PayloadCode), order.DeliveryNode))
			d.dbg("complex: order %d still capacity-blocked at NGRP resolution: %s", order.ID, code)
			return nil, dispatchStep{done: true, err: rerr, byChoice: true}
		default: // no plan to run, or ResolutionTransient's read that failed
			return nil, d.stopOnPlan(order, rerr)
		}
	}

	// Supply-pickup widening: every full-material pickup that is not a removal is
	// re-anchored through the node-local finder each pass; a dry anchor parks the
	// order waiting_for_material rather than failing it downstream.
	widened, _, hold := d.widenSupplyPickups(order, newSteps)
	newSteps = widened
	// PERSISTED WHEN THE PLAN DIFFERS FROM THE ONE STORED, not when a stage says
	// it moved something: asIntent puts every group choice back, so the stages
	// report a change on every pass that re-chooses the same slot. Comparing the
	// result with what was loaded writes only a choice that actually changed. A
	// word Fit filled in on an older plan is none.
	// PIN: TestPairRule_APartnerWhoseWaitChangesIsToldOnce
	if !reflect.DeepEqual(plan.AsSent(newSteps), plan.WithTakes(stored, order.ProcessNode)) {
		if err := d.persistWidenedPlan(order, newSteps); err != nil {
			return nil, dispatchStep{done: true, err: err}
		}
	}
	resolvedSteps = newSteps

	// A blocked supply need surfaces AFTER the persist block so partial
	// rewrites (steps widened before the blocked one) are already durable;
	// the next tick re-derives every anchor from the persisted Group stamp.
	if hold != nil {
		switch MapFinderOutcome(*hold) {
		case OutcomeWait:
			d.setQueueReason(order, hold.QueueCode, hold.QueueCause, hold.QueueParams)
			d.dbg("complex: order %d supply pickup waiting for material (%s)", order.ID, hold.QueueCause)
			return nil, dispatchStep{done: true, err: fmt.Errorf("supply pickup waiting for material: %s", hold.QueueCause)}
		case OutcomeReshuffle:
			d.dbg("complex: order %d supply pickup buried at widen — bin %d in lane %d",
				order.ID, hold.Buried.Bin.ID, hold.Buried.LaneID)
			swapped := d.handleComplexBurial(order, hold.Buried)
			return nil, dispatchStep{done: true, err: fmt.Errorf("supply pickup buried; reshuffle planned"), exchanged: swapped}
		case OutcomeFound:
			// Impossible: widenSupplyPickups only holds non-Found results.
			// Fail structurally rather than silently dispatching a plan whose
			// widening never finished.
			fallthrough
		default: // OutcomeStructural — TermCode/Err may be unset on the
			// loud-degrade path out of MapFinderOutcome.
			code := hold.TermCode
			if code == "" {
				code = codeNoBin
			}
			detail := "supply widening failed structurally"
			if hold.Err != nil {
				detail = hold.Err.Error()
			}
			d.failOrderInternal(order, code, detail)
			return nil, dispatchStep{done: true, err: fmt.Errorf("supply pickup structural: %s", detail)}
		}
	}

	// The dedicated loader park (placeForDedicatedLoader), asked of every complex
	// order; a set-down with nowhere to go makes the order wait here rather than
	// be dispatched onto the member found unavailable
	// (docs/bin-loader-unloader-architecture.md, "Parking at a dedicated loader").
	if waitHome := d.placeForDedicatedLoader(order, resolvedSteps, pc); waitHome != "" {
		if d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseLoaderParkNoSlot,
			d.parkNoSlotParams(order, resolvedSteps, waitHome)) {
			log.Printf("dispatch: complex order %d waits — loader home %s cannot take its bin and no buffer is free",
				order.ID, waitHome)
		}
		return nil, dispatchStep{done: true, err: fmt.Errorf("loader home %s unavailable and no buffer free", waitHome)}
	}

	// Quality containment: an FG-bound leg of a contained payload re-points to
	// its claim's containment destination (or parks, containment full). Runs
	// AFTER the dedicated-loader park so both authorities agree on the plan
	// this tick; a non-nil step means the order was parked and the orchestrator
	// returns it verbatim.
	if st := d.placeForContainment(order, resolvedSteps); st != nil {
		return nil, *st
	}

	return resolvedSteps, dispatchStep{}
}

// reserveComplexSources is the sources' SOFT half, shared by the solo order and
// the pair: the plan, and a pending reservation on every
// pickup bin. Nothing is confirmed here: a solo order confirms in its hand, a
// pair's legs in their one hand.
func (d *Dispatcher) reserveComplexSources(order *orders.Order, resolvedSteps []resolvedStep, reads nodeReads) (*ComplexPlan, []reservedPickup, dispatchStep) {
	// The guard against a cancelled order is in the reservation statements: each
	// insert takes the owner's row and refuses a terminal one (OwnerLiveSQL), and
	// the hand's ask CAS is the last before a robot moves. Acquiring writes no
	// status of its own. The reserve reads the carrier rule itself.
	plan := BuildComplexPlan(resolvedSteps)

	// The reserve reconciles held reservations against the distinct source needs
	// and soft-holds the gaps, after the slot reserve (slots before bins). The
	// relay rule gates dispatch on a complete set: an incomplete order holds its
	// partials and parks, and give-up is a person's, not a timer's.
	assigned, outcome, rerr := d.allocator.reserveComplexPlan(order, plan, reads)
	if rerr == nil && outcome == reserveComplete {
		d.placeByContentsAtReserve(order, plan, assigned)
	}
	if plan.Repointed {
		if err := d.persistWidenedPlan(order, plan.ResolvedSteps); err != nil {
			return nil, nil, dispatchStep{done: true, err: err}
		}
	}
	if ownerEnded(rerr) {
		d.dbg("complex: order %d ended before its source reserve: nothing held", order.ID)
		return nil, nil, dispatchStep{done: true, err: rerr}
	}
	if rerr != nil {
		d.parkUnread(order, protocol.QueueWaitingForMaterial, rerr) // reserveComplexPlan's other errors are the database's
		return nil, nil, dispatchStep{done: true, err: rerr}
	}
	say := ""
	if outcome == reserveHolding && plan.InTheWay != nil {
		var asked bool
		if asked, say = d.askFedPosition(order, *plan.InTheWay); asked {
			outcome = reserveHoldingForOutside
		}
	}
	switch outcome {
	case reserveMoot:
		// The work is void: skipped, not held, so Edge's HandleOrderSkipped advances
		// the linked changeover task. A leg that takes the line's bin away is its
		// caller's to skip; any other ends here, and its partner with it.
		if legTakesLineBin(plan.ResolvedSteps, order.ProcessNode) {
			return nil, nil, dispatchStep{done: true, moot: true}
		}
		d.skipOrderInternal(order, codeNoSourceBin, fmt.Sprintf("complex order %d: no bin at any source node", order.ID))
		return nil, nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d moot — skipped", order.ID)}
	case reserveHolding:
		// Only claim "partial set already held" when the order actually holds part
		// of its set. Holding NOTHING (zero reserved, blocked on every need) is a
		// different operator situation and must not render as a partial hold — that
		// was the SPR ALN_006 lie: "partial set already held" while the
		// order held zero reservations and made no progress.
		holdingPartials := len(assigned) > 0
		d.setQueueReason(order, protocol.QueueWaitingForMaterial, CauseReserveHolding,
			QueueParams{Payload: order.PayloadCode, Partial: holdingPartials})
		d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order),
			"complex: order %d incomplete reserve — holding %d partial(s), retrying next tick", order.ID, len(assigned))
		return nil, nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d reserve incomplete", order.ID)}
	case reserveHoldingForOutside:
		// The pair holds for the carrier at a position its cell depends on:
		// coming there, named by a move taking it away, or staying there until a
		// person moves it (say). parkPair copies this wait to the partner whole, so
		// both legs read waiting_for_outside.
		d.setQueueReason(order, protocol.QueueWaitingForOutside, CauseHoldingForOutside,
			QueueParams{Payload: order.PayloadCode, Say: say})
		d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order),
			"complex: order %d holds for outside material, retrying next tick", order.ID)
		return nil, nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d holds for outside material", order.ID)}
	}

	return plan, assigned, dispatchStep{}
}

// askFedPosition asks for the position a pair's line is fed from, where a bin
// stands that the leg cannot take, what spare.keep asks for a kept spot that is
// not to be filled (keepSpare). True when the pair waits for that bin: Core made
// its take-home, or say is the operator's sentence for why not. False when the
// bin is right and only held, a read failed, or the leg names no part, which
// keepSpare would read as a spot no line keeps. It runs under the scan lock its
// pass holds and after the reserve, so the take-home is born and acquired as
// any door's order is.
// PIN: TestFedPosition_WhatCoreCannotDoIsSaidOnThePair (engine)
func (d *Dispatcher) askFedPosition(order *orders.Order, pk pickupNeed) (asked bool, say string) {
	if part := resolvedStepPayload(pk.step, order.PayloadCode); part != "" {
		kept, err := d.keepSpare(order.Requester(), protocol.SpareKeepRequest{Spot: pk.step.Node, Line: order.ProcessNode,
			PayloadCode: part, Empty: pk.step.Empty, OriginID: order.OriginID, OriginClass: order.OriginClass},
			func(format string, args ...any) { d.allocator.say(order.ID, outsideWait, format, args...) })
		if err != nil {
			log.Printf("dispatch: complex order %d: what stands on %s did not read: %v", order.ID, pk.step.Node, err)
		} else if len(kept.Made) > 0 || kept.Say != "" {
			return true, kept.Say
		}
	}
	d.allocator.logReserveMiss(order, pk.stepIndex, pk.step.Node, true)
	return false, ""
}

// ownerEnded reports a reservation refused because its order has ended: a
// cancel landed after the caller read the order. The caller stops — nothing is
// held, nothing is written on the row, nothing is retried — and says so only at
// debug.
func ownerEnded(err error) bool { return errors.Is(err, reservations.ErrOwnerEnded) }

// complexCommit is one complex order's create, built and not yet sent: the
// request, the nodes its first segment enters (whose lanes' occupancy the hand
// takes), the hand, and what to do once the fleet has it. A solo order commits
// one (dispatchComplexToFleet); a pair commits both legs' in one hand
// (commitPairToFleet).
type complexCommit struct {
	order    *orders.Order
	steps    []resolvedStep // the plan the create was built from (spliced when gated)
	req      fleet.CreateOrderRequest
	entering []*nodes.Node
	hand     Hand
	actor    string
	gated    bool
	target   laneGateTarget
	hasWait  bool
}

// dispatchComplexToFleet is the solo complex order's tail (Phase E): build the
// create, take the hand and send it (commitToFleet), then mark it complete or
// leave it staged, clear its wait and emit. A build that does not produce a
// create has already disposed of the order (buildComplexCommit); a handover
// that does not send it goes through refuseComplexHandover.
func (d *Dispatcher) dispatchComplexToFleet(order *orders.Order, resolvedSteps []resolvedStep, hand Hand) error {
	c, err := d.buildComplexCommit(order, resolvedSteps, hand)
	if err != nil {
		return err
	}
	// Record the presence, then claim, commit and name it (commitToFleet, the
	// seam every arm goes through): the occupancy rows of every node the create
	// sends, the pre-wait segment's and not the whole plan's, so the next
	// entrant's admission sees this robot. Steps after a lane's wait are not sent
	// yet, and a row for them would wall that lane for the whole dwell.
	if err := d.commitToFleet(order, c.req, c.actor, hand, c.entering...); err != nil {
		d.refuseComplexHandover(order, err)
		return err
	}
	d.afterComplexCreate(c)
	return nil
}

// stopOnPlan answers an order whose plan did not come out: a plan Core cannot run
// ends it, and a database that did not answer has it wait.
// PIN: TestSplice_OnlyARefusalEndsTheOrder
func (d *Dispatcher) stopOnPlan(order *orders.Order, err error) dispatchStep {
	if databaseFault(err) {
		d.parkUnread(order, protocol.QueueWaitingForSlot, err)
	} else {
		d.failOrderInternal(order, "invalid_steps", err.Error())
	}
	return dispatchStep{done: true, err: err}
}

// buildComplexCommit builds a complex order's create: the lane wait spliced in,
// the junction re-indexed onto the spliced plan, and the request built from the
// segment before the first wait. Nothing is held and nothing is sent. On an
// error the order has been disposed of here — failed for a plan Core cannot
// send, waiting for a database that did not answer, or, for the gated valve's
// own refusals, through refuseComplexHandover — and the caller only returns it.
func (d *Dispatcher) buildComplexCommit(order *orders.Order, resolvedSteps []resolvedStep, hand Hand) (*complexCommit, error) {
	// The splice lives here for a coordinated order, which never reaches
	// dispatchToFleetCore: before splitAtWait, so everything up to the lane goes
	// out now and the rest is the tail. A create the fleet refused re-queues with
	// the spliced plan persisted; the next pass strips the waits at load
	// (withoutInsertedWaits) and splices once again.
	if err := d.storeFitted(order, resolvedSteps); err != nil {
		err = planNotWritten(order.ID, err)
		d.refuseComplexHandover(order, err)
		return nil, err
	}
	reads := hand.nodeReads(d.db)
	spliced, target, gated, err := d.spliceCoreWaits(reads, resolvedSteps, order.ID)
	if err != nil {
		// A refusal of its own is structural: a lane entry not yet concrete, or a wait
		// that would gate nothing, plans Core cannot gate safely. Two gated lanes each
		// get a wait at their mark, released by each lane's own admission.
		return nil, d.stopOnPlan(order, err).err
	}
	// The splice moved the plan; the order's rows still point at the old
	// positions, so repair them before the lane gate reads them. A failure here is
	// a database error, so the order waits in its entry status under the read
	// cause and the scanner replays. PIN: TestReindexFailure_ParksTheDemandInsteadOfKillingIt
	if rErr := d.reindexCartsForSplice(order, spliced); rErr != nil {
		d.parkUnread(order, protocol.QueueWaitingForSlot, fmt.Errorf("re-index its carts onto the spliced plan: %w", rErr))
		return nil, rErr
	}
	if gated {
		// One valve, shared with the plain path. nil load sequence: F4c is scoped
		// to the simple transport path and complex has never been expanded.
		req, preWait, gErr := d.buildGatedCreate(order, target, spliced, nil)
		if gErr != nil {
			d.refuseComplexHandover(order, gErr)
			return nil, gErr
		}
		return &complexCommit{order: order, steps: spliced, req: req, entering: d.planNodes(reads, preWait),
			hand: hand, actor: "dispatcher", gated: true, target: target, hasWait: true}, nil
	}
	// A PLAN THAT GAINED A TURN WAIT AND NO LANE WAIT is STORED, because the
	// table turn's re-driver reads the plan it runs: the ungated arm below
	// creates from the plan as resolved and persists nothing. So it goes the
	// unsealed way, the lane valve's create without the lane (no load sequence:
	// complex has never been expanded).
	if hasTurnWait(spliced) {
		req, preWait, uErr := d.buildUnsealedCreate(order, spliced, nil, "turned")
		if uErr != nil {
			d.refuseComplexHandover(order, uErr)
			return nil, uErr
		}
		return &complexCommit{order: order, steps: spliced, req: req, entering: d.planNodes(reads, preWait),
			hand: hand, actor: "scanner", hasWait: true}, nil
	}

	preWait, hasWait := splitAtWait(resolvedSteps)
	// Every step before the first wait sends a block (a bare wait is never in
	// preWait), so an empty preWait is a create with no blocks. Refused before
	// the carts are read: a plan that cannot be sent reads nothing.
	if len(preWait) == 0 {
		d.failOrderInternal(order, "invalid_steps", "no actionable steps before wait")
		return nil, fmt.Errorf("no actionable blocks")
	}
	vendorOrderID := mintVendorOrderID(order.ID)
	// Complex orders are not load-sequence expanded (nil): the F4c advanced load
	// sequence is scoped to the simple transport path the child-cart delivery
	// uses. Complex is "every other order kind" — byte-identical to before. The
	// carts are read once, for the robot group and the carrier keys both.
	carts := d.capabilityBins(order)
	blocks := d.orderBlocks(order, vendorOrderID, createRun(resolvedSteps, preWait, carts), nil)

	req := fleet.CreateOrderRequest{
		OrderID:    vendorOrderID,
		ExternalID: order.EdgeUUID,
		Blocks:     blocks,
		Priority:   order.Priority,
		RobotGroup: d.robotGroupForOrder(order, carts),
		Vehicle:    pinnedVehicleFor(order),
		// The claim's routing hints, if it configured any. Nil/empty is SEER
		// auto-pick, which is every order in the plant until one does.
		KeyRoute: order.KeyRoute,
		KeyTask:  order.KeyTask,
		Complete: false, // staged: a multi-wait complex order dwells (Complete=false) until its final segment is released
	}
	d.dbg("complex: creating staged order %s with %d initial blocks (hasWait=%v)", vendorOrderID, len(blocks), hasWait)
	return &complexCommit{order: order, steps: resolvedSteps, req: req, entering: d.planNodes(reads, preWait),
		hand: hand, actor: "scanner", hasWait: hasWait}, nil
}

// afterComplexCreate is what follows a create the fleet took: a gated order's
// valve half (the group's pass, which appends its tail now if its turn has
// come and the lane is safe), or an ungated order with no wait marked
// complete; then the wait cleared and the event emitted.
func (d *Dispatcher) afterComplexCreate(c *complexCommit) {
	order := c.order
	if c.gated {
		// Cleared BEFORE the valve: the create ended the wait the order was told,
		// and the pass, refusing entry, writes its own (F2). Clearing after it
		// wiped that refusal, so a complex order held at the mark said nothing.
		d.setQueueReason(order, "", "", QueueParams{})
		d.afterGatedCreate(order, c.target, c.steps, c.req.OrderID)
		log.Printf("dispatch: complex order %d dispatched gated into lane %s (%d steps)",
			order.ID, c.target.lane.Name, len(c.steps))
		return
	}
	if !c.hasWait {
		// No wait: the fleet can complete the order now, after the id write (the
		// create is Complete:false either way). One retry, then it goes on the order:
		// a fleet that never takes this half holds the order open after its last
		// block, and the robot waits for steps that never come.
		if err := d.backend.ReleaseOrder(c.req.OrderID, nil, true); err != nil {
			log.Printf("dispatch: fleet mark complete failed for order %d: %v (retrying once)", order.ID, err)
			if err2 := d.backend.ReleaseOrder(c.req.OrderID, nil, true); err2 != nil {
				log.Printf("dispatch: fleet mark complete failed again for order %d: %v", order.ID, err2)
				d.db.AppendAudit("order", order.ID, "fleet_mark_complete_failed", "",
					"RDS didn't take \"no more steps\" — robot may hold at its last stop: "+err2.Error(), "system")
			}
		}
	}

	log.Printf("dispatch: complex order %d dispatched as %s (%d steps)", order.ID, c.req.OrderID, len(c.steps))
	// Successful dispatch — clear any stale queue_reason from a prior
	// blocked replay attempt.
	d.setQueueReason(order, "", "", QueueParams{})
	d.emitter.EmitOrderDispatched(order.ID, c.req.OrderID, order.SourceNode, order.DeliveryNode)
}

// applySwapGates runs the one coordinated-swap guard left at dispatch: the
// peer-terminal unwind from the surviving side, for a leg whose sibling had
// already gone terminal. done=true means the unwind resolved the order, or the
// database did not answer and the order waits; the orchestrator returns st.err
// verbatim. Nothing else holds a swap at dispatch: every leg of a coordinated swap
// opens with a wait, both legs go in one pass or neither (complex_pair.go), and the
// collision hazard is answered at release, where the bins move.
func (d *Dispatcher) applySwapGates(order *orders.Order) dispatchStep {
	ended, err := d.endedWithItsSibling(order)
	if databaseFault(err) {
		return d.stopOnPlan(order, err)
	}
	return dispatchStep{done: ended, err: err}
}

// endedWithItsSibling re-runs the death rule from the surviving side.
// HandleSwapPeerTerminal fires from the dead leg's, so a leg created after its
// sibling died (a supply skipped moot before its evac existed) would hold forever;
// a moot-evac sibling that lets this supply proceed is a no-op there. True, with
// what it says of the order, when the rule ended it.
// PIN: TestSwapPeerTerminalRace_LiveLegResolvesDeadSibling
func (d *Dispatcher) endedWithItsSibling(order *orders.Order) (bool, error) {
	sibUUID, err := d.db.OrderSiblingUUID(order.ID)
	if err != nil || sibUUID == "" {
		return false, ifUnread("swap sibling's name", err)
	}
	sib, err := d.db.GetOrderByUUID(sibUUID)
	if err != nil || !protocol.IsTerminal(sib.Status) || swapTerminalKind(sib.Status) == "" {
		return false, ifUnread("swap sibling "+sibUUID, err)
	}
	// The dead leg's back-link first (idempotent): the rule finds the peer from the
	// dead leg's side, and the link may not have existed when that leg ended.
	if sib.SiblingOrderUUID != order.EdgeUUID {
		if _, err := d.db.LinkOrderSiblingsByEdgeUUID(order.EdgeUUID, sibUUID); err != nil {
			return false, ifUnread("link to its swap sibling "+sibUUID, err)
		}
	}
	if err := d.HandleSwapPeerTerminal(sib.ID, swapTerminalKind(sib.Status)); err != nil {
		return false, err
	}
	// Re-read: the rule writes this very order, so the scanner's copy is stale, and
	// going on with it could send a robot for a cancelled order.
	self, err := d.db.GetOrder(order.ID)
	if err != nil || !protocol.IsTerminal(self.Status) {
		return false, ifUnread("the order after its swap sibling's end", err)
	}
	return true, fmt.Errorf("complex order %d resolved by swap peer-terminal unwind: sibling %d already %s", order.ID, sib.ID, sib.Status)
}

// waitForSpot is the queue's word for an order whose what, at node, has no room.
func (d *Dispatcher) waitForSpot(order *orders.Order, what, node string, cap CapacityBlock) dispatchStep {
	// cap.Cause, not the coarse tag — see CauseDropoffCapacity's own note.
	d.setQueueReason(order, protocol.QueueWaitingForSlot, cap.Cause, cap.Params)
	d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order), "complex: order %d queued — %s, %s, is blocked: %s", order.ID, what, node, cap.Cause)
	return dispatchStep{done: true, err: fmt.Errorf("dropoff capacity: %s", cap.Cause)}
}

// holdBlocked is the drop gate for the node step i's robot is to stand at with its
// bin (plan.HoldsBin), asked before the robot goes: a bin that is there to stay is
// in its way, the ones its own plan lifts first aside (plan.BinsAtStep). That is
// one no order holds, or one an order that ends there is bringing. Whatever leaves
// again is no bar: a bin another order holds or sets down on its way elsewhere,
// and another robot that is to hold there. A tool change's robots all wait for one
// release, and one that is not sent has not taken the old bin out for it.
// PIN: TestHold_TheTripAsksAboutTheSpotBeforeItGoes
// PIN: TestHold_TwoTripsThatHoldAtOneSpotBothGo
func (d *Dispatcher) holdBlocked(order *orders.Order, steps []resolvedStep, i int, reads nodeReads) (bool, CapacityBlock) {
	p := QueueParams{Destination: steps[i].Node}
	coming, err := d.comingTo(order, steps[i].Node) // before what stands, as lineBare reads it
	if err != nil {
		return true, CapacityBlock{Cause: CauseCapacityCheckFailed, Params: p}
	}
	standing, _, err := plan.BinsAtStepOver(d.db, reads, order.ID, steps, i, steps[i].Node)
	if err != nil {
		return true, CapacityBlock{Cause: CauseCapacityCheckFailed, Params: p}
	}
	for _, b := range standing {
		if binHolder(b) == 0 {
			p.BlockingBins++
		}
	}
	for _, in := range coming {
		if in.DeliveryNode == in.Node {
			p.InboundOrders++
		}
	}
	switch {
	case p.BlockingBins > 0:
		return true, CapacityBlock{Cause: CauseDropoffOccupied, Params: p}
	case p.InboundOrders > 0:
		return true, CapacityBlock{Cause: CauseDropoffInflight, Params: p}
	}
	return false, CapacityBlock{}
}

// reserveComplexDestination runs the destination-side gates: the
// dropoff-capacity gate for concrete storage slots and declared-exclusive
// dropoffs, then the reservation-native slot reserve. done=true means the
// order parked waiting_for_slot (capacity-blocked or incomplete reserve) or
// hit a reserve error; the orchestrator returns st.err verbatim. Runs before
// the bin reserve (slots before bins). Reads the resolved steps read-only.
func (d *Dispatcher) reserveComplexDestination(order *orders.Order, resolvedSteps []resolvedStep, pc *pairPass, reads nodeReads) dispatchStep {
	// The capacity gate covers concrete storage dropoffs only (storageDropoffOf),
	// not a line node a sibling evac clears: this runs before the sources are
	// claimed, so holding a supply there is a mutual wait no event ends.
	// finalChecked composes the arms on what was asked: a final dropoff that is
	// staging is no storage dropoff, so the declared-dropoff loop asks it.
	_, final := extractEndpoints(resolvedSteps)
	finalChecked, err := isStorageDropoff(reads, final)
	if err != nil {
		d.parkUnread(order, protocol.QueueWaitingForSlot, err)
		return dispatchStep{done: true, err: err}
	}
	if finalChecked {
		blocked, cap := CheckDropoffCapacityOver(d.db, reads, final, order.ID)
		// The vacated-slot rule, when the final drop is blocked, in this order:
		//
		//   1. a drop already stamped by the arm that chose it is re-asked, and passes
		//      while the rule holds (else the revert below would loop the market case);
		//   2. an unstamped non-fungible drop asks the rule, and is stamped if admitted;
		//   3. any drop whose swap sibling waits standing on the node and then lifts
		//      its bin passes unstamped (the standing credit), asked before a revert;
		//   4. anything else fungible reverts to its group, so a free child still wins.
		//
		// Only an occupied node is the rule's question.
		if blocked && cap.Cause == CauseDropoffOccupied {
			if f := lastDropIndex(resolvedSteps); f >= 0 && resolvedSteps[f].Node == final {
				fungible := resolvedSteps[f].Group != "" && resolvedSteps[f].Group != resolvedSteps[f].Node
				credit := d.clearAtStep(order, resolvedSteps, f, final, pc)
				switch {
				case credit.Grants() && (plan.StampHonoured(resolvedSteps[f]) != nil || !fungible):
					if d.noOtherInFlight(final, order) {
						// A named drop's own lift is not stamped (plan.StampOf).
						if st := plan.StampOf(final, fungible, credit); st != nil {
							if prev := resolvedSteps[f].Vacate; !plan.SameGrant(prev, st) {
								d.admitVacated(order, resolvedSteps, f, st, "final-drop gate")
							}
						}
						blocked = false
					}
				case credit.By == plan.CreditStanding:
					if d.noOtherInFlight(final, order) {
						resolvedSteps[f].Credit = &credit
						blocked = false
					}
				}
			}
		}
		if blocked {
			// A fungible dropoff re-asks rather than waiting on one slot: the step keeps
			// the group it was resolved from (resolvedStep.Group), and a capacity block
			// hands the question back to the group's resolve rather than parking on one
			// occupied slot while its siblings stand empty.
			if reverted := d.revertFungibleDropoffToGroup(order, resolvedSteps); reverted {
				d.setQueueReason(order, protocol.QueueWaitingForSlot, cap.Cause, cap.Params)
				d.dbg("complex: order %d dropoff %s blocked (%s) — reverted to its group so the next "+
					"tick re-resolves", order.ID, final, cap.Cause)
				return dispatchStep{done: true, err: fmt.Errorf("dropoff capacity: %s (re-asking the group)", cap.Cause)}
			}
			// cap.Cause, not the coarse tag — see CauseDropoffCapacity's own note.
			d.setQueueReason(order, protocol.QueueWaitingForSlot, cap.Cause, cap.Params)
			d.dbg("complex: order %d queued — concrete storage dropoff %s blocked: %s", order.ID, final, cap.Cause)
			return dispatchStep{done: true, err: fmt.Errorf("dropoff capacity: %s", cap.Cause)}
		}
	}

	// The declared-exclusive dropoffs, which the final-destination arm cannot
	// see: a stage-and-accept plan puts a bin down at staging too, or holds one
	// there on its robot. The slot
	// reserve arbitrates between orders; this check is the one that reads the
	// floor (a bin with no order behind it). Queue rather than fail.
	for i, s := range resolvedSteps {
		if plan.HoldsBin(resolvedSteps, i) {
			if blocked, cap := d.holdBlocked(order, resolvedSteps, i, reads); blocked {
				return d.waitForSpot(order, "the spot its robot holds at", s.Node, cap)
			}
			continue
		}
		if s.Action != protocol.ActionDropoff || s.Node == "" || !s.ExclusiveSlot {
			continue
		}
		if finalChecked && s.Node == final {
			continue // already asked, immediately above
		}
		// The order clears this node itself, strictly earlier in its own plan (the
		// keep-staged combined shape): gating on that would wedge the order on a node
		// only it clears. Asked of the node at step i (plan.Planner.ClearAtStep);
		// skipped only when the plan takes every bin on the node before it arrives.
		credit := d.clearAtStepOver(reads, order, resolvedSteps, i, s.Node, pc)
		if credit.By == plan.CreditOwn {
			continue
		}
		if blocked, cap := CheckDropoffCapacityOver(d.db, reads, s.Node, order.ID); blocked {
			// In the branch that would wait, the same credit's sibling half: the
			// partner that acquired earlier in this pass may be the lift that empties
			// this node before the release lets this leg drop.
			if cap.Cause == CauseDropoffOccupied {
				if st := plan.StampOf(s.Node, false, credit); credit.By == plan.CreditSent && credit.Grants() &&
					st != nil && d.noOtherInFlight(s.Node, order) {
					d.admitVacated(order, resolvedSteps, i, st, "exclusive-dropoff gate")
					continue
				}
				// The b2 credit, unstamped, as the final drop's (case 3 above).
				if credit.By == plan.CreditStanding && d.noOtherInFlight(s.Node, order) {
					resolvedSteps[i].Credit = &credit
					continue
				}
			}
			return d.waitForSpot(order, "declared-exclusive dropoff", s.Node, cap)
		}
	}

	// Reserve each concrete storage drop-off slot, the destination dual of the
	// bin reserve: an incomplete order holds its slots as revocable reservations,
	// not nodes.claimed_by, before the bin reserve (slots before bins). A fungible
	// NGRP slot conflict reverts and re-resolves; a fixed one holds. A loser backs
	// off holding only revocable reservations, so no node-id sort is needed.
	if slotOutcome, serr := d.allocator.reserveComplexSlots(order, resolvedSteps, reads); serr != nil {
		// A reserve error is a database error: it writes its cause, as the
		// incomplete-reserve arm does, and the scanner replays.
		if ownerEnded(serr) {
			d.dbg("complex: order %d ended before its slot reserve: nothing held", order.ID)
			return dispatchStep{done: true, err: serr}
		}
		d.parkUnread(order, protocol.QueueWaitingForSlot, serr)
		return dispatchStep{done: true, err: serr}
	} else if slotOutcome != reserveComplete {
		d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseComplexSlotReserve, QueueParams{Destination: final})
		d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order),
			"complex: order %d held — incomplete slot reserve, retrying next tick", order.ID)
		return dispatchStep{done: true, err: fmt.Errorf("complex order %d slot reserve incomplete", order.ID)}
	}

	return dispatchStep{}
}

// setQueueReason is the dispatch side's door onto the queue-reason columns —
// the package-local name for WriteQueueDetail, which holds the decision.
//
// A METHOD RATHER THAN THE BARE CALL, at ~40 sites, because the store handle,
// the log sink and the subsystem name are the same every time here and are not
// what any of those call sites is about. The body that must not be re-spelled
// lives once, in queue_detail.go, along with the account of what the bool and
// the short-circuit are load-bearing for.
func (d *Dispatcher) setQueueReason(order *orders.Order, code protocol.QueueCode, cause QueueCause, params QueueParams) bool {
	return WriteQueueDetail(d.db, log.Printf, "dispatch", order, code, cause, params)
}

// SetQueueReason is the exported form, for a door outside this package that
// parks an order and then transitions it (the engine's bin-move door): the
// transition's history row takes its code from the in-memory order
// (historyReason), so the queue detail goes through WriteQueueDetail, which
// writes the row and the struct, not straight to the store.
func (d *Dispatcher) SetQueueReason(order *orders.Order, code protocol.QueueCode, cause QueueCause, params QueueParams) bool {
	return d.setQueueReason(order, code, cause, params)
}

// failOrderInternal is the scanner-path failure helper. Same as
// failOrder but doesn't take an envelope (no edge-bound reply — the
// edge already has the queued status from intake; it'll learn about
// the failure via EventOrderFailed → edge_handler.HandleOrderError).
func (d *Dispatcher) failOrderInternal(order *orders.Order, code, detail string) {
	if err := d.lifecycle.Fail(order, order.Requester(), code, detail); err != nil {
		log.Printf("dispatch: fail order %d: %v", order.ID, err)
		// A refused transition (finished, or moved by another writer) emits nothing:
		// that transition told the Edge. A write error left the order live and
		// unannounced, so the failure is sent explicitly.
		if !transitionRefused(err) {
			d.emitter.EmitOrderFailed(order.ID, order.EdgeUUID, order.Requester(), code, detail, order.RecoversOrderID)
		}
	}
}

// skipOrderInternal is the scanner-path "the work was never needed" helper.
// Parallel shape to failOrderInternal but routes through lifecycle.Skip
// (which writes status='skipped' via SkipOrderAtomic, no anomaly mark on
// any leaked claims) and emits EventOrderSkipped. Edge subscribes via
// HandleOrderSkipped and advances the linked changeover node task without
// surfacing a failure to the operator.
func (d *Dispatcher) skipOrderInternal(order *orders.Order, code, detail string) {
	if err := d.lifecycle.Skip(order, order.Requester(), code, detail); err != nil {
		log.Printf("dispatch: skip order %d: %v", order.ID, err)
		// As failOrderInternal: only a write error falls back to an explicit
		// emit; a refused transition emits nothing.
		if !transitionRefused(err) {
			d.emitter.EmitOrderSkipped(order.ID, order.EdgeUUID, order.Requester(), code, detail)
		}
	}
}

// transitionRefused reports a lifecycle error that refused the move rather
// than failing to write it: an illegal or concurrent transition, or a wait
// without a cause.
func transitionRefused(err error) bool {
	var illegal IllegalTransition
	var concurrent ConcurrentTransition
	var noCause WaitWithoutCause
	return errors.As(err, &illegal) || errors.As(err, &concurrent) || errors.As(err, &noCause)
}

// SkipOrder is skipOrderInternal for the scanner: a plain move whose named bin
// has left its source ends skipped, the bin it was for having gone.
func (d *Dispatcher) SkipOrder(order *orders.Order, code, detail string) {
	d.skipOrderInternal(order, code, detail)
}

// persistWidenedPlan writes a rewritten step plan back to the order and
// re-extracts its endpoints, which may shift when an NGRP step resolves to a
// concrete child; the handler-side lookups read those columns. What is written
// is the plan as sent, and its rows go with it (waitingPlan), in one write
// (storePlan). A write that fails is logged and the pass goes on:
// the plan is re-derived from the Group stamp next pass. A write refused
// because the stored plan changed since the pass read it is returned: the
// pass is working a plan that is no longer the order's, and the caller ends
// it, so the next pass reads the plan again.
func (d *Dispatcher) persistWidenedPlan(order *orders.Order, newSteps []resolvedStep) error {
	newSteps, rows := waitingPlan(order, newSteps)
	w := planWrite{bins: rows}
	newSource, newDelivery := extractEndpoints(newSteps)
	if newSource != order.SourceNode {
		w.source = &newSource
	}
	if newDelivery != order.DeliveryNode {
		w.delivery = &newDelivery
	}
	err := storePlan(d.db, order, newSteps, w)
	if errors.Is(err, orders.ErrPlanChangeRefused) {
		log.Printf("dispatch: complex order %d: its plan changed under this pass; the pass ends: %v", order.ID, err)
		return err
	}
	if err != nil {
		log.Printf("dispatch: complex order %d: its widened plan is not written this pass: %v", order.ID, err)
	}
	return nil
}

// revertFungibleDropoffToGroup puts a blocked final dropoff back to the node
// group it was resolved from (resolvedStep.Group), so the next pass
// re-resolves it to a slot that can take the bin. Reports whether it changed
// anything. It is the capacity-block twin of the allocator's
// reservation-conflict revert, kept apart because that arm rolls back a
// partial reserve this one must not inherit. A step with no Group was named by
// its author and holds, retrying the one slot.
func (d *Dispatcher) revertFungibleDropoffToGroup(order *orders.Order, steps []resolvedStep) bool {
	idx := lastDropIndex(steps)
	if idx < 0 || steps[idx].Group == "" {
		return false
	}
	group := steps[idx].Group
	if group == steps[idx].Node {
		return false // already sitting at the group; nothing to revert
	}
	log.Printf("dispatch: complex order %d dropoff %s is occupied — reverting to group %s so the next "+
		"tick picks a slot that can take it", order.ID, steps[idx].Node, group)
	steps[idx].Node = group
	steps[idx].Vacate = nil // housekeeping; plan.StampHonoured would ignore it anyway
	// A revert refused because the plan changed under the pass wrote nothing.
	return d.persistWidenedPlan(order, steps) == nil
}

// refuseComplexHandover is a complex order's answer to a handover that did not
// send it, clause for clause the plain path's, and one of its own:
//
//   - the order ended: nothing was held and nothing is written;
//   - a lost ask CAS: another caller owns the order and is dispatching it, so
//     nothing is touched;
//   - its plan write refused (orders.ErrPlanChangeRefused, the create's own
//     plan through the door): nothing was sent and nothing is touched;
//   - the bin it names has gone: skipped, as a plain move is;
//   - a refused hand: nothing was taken; it parks under the refusing leg's cause;
//   - its plan or its ask could not be written (StatusWriteFailed): it waits
//     under read-failed;
//   - anything else is a fleet refusal, through DemoteAfterFleetRefusal under
//     FleetRefusalCause: `fleet_unavailable`, or `ngrp-resolve` for a synthetic
//     location the fleet was never asked about.
func (d *Dispatcher) refuseComplexHandover(order *orders.Order, err error) {
	switch {
	case ownerEnded(err):
		d.dbg("complex: order %d ended before its fleet handover: nothing sent", order.ID)
	case IsConcurrentTransition(err):
		log.Printf("dispatch: complex order %d was dispatched by another caller first — yielding: %v", order.ID, err)
	case errors.Is(err, orders.ErrPlanChangeRefused):
		// The create's plan write (buildUnsealedCreate) found the order's plan,
		// wait or status changed since the pass read it: nothing was sent, and
		// the next pass reads the order again.
		log.Printf("dispatch: complex order %d changed under its create — yielding: %v", order.ID, err)
	case errors.Is(err, reservations.ErrNotTheNamedBin):
		d.skipOrderInternal(order, string(protocol.TermNotNeeded),
			fmt.Sprintf("complex order %d: the bin it names is no longer on its source: %v", order.ID, err))
	case d.parkRefusedHand(order, err):
		d.backToSent(order)
	case IsStatusWriteFailed(err):
		d.backToSent(order)
		d.parkUnread(order, protocol.QueueWaitingForMaterial, err) // its soft holds stay
	default:
		log.Printf("dispatch: complex order %d was not taken by the fleet, re-queuing (paper kept): %v", order.ID, err)
		code, cause, params := FleetRefusalCause(err, order.DeliveryNode)
		d.DemoteAfterFleetRefusal(order, err, code, cause, params)
	}
}

// IsStatusWriteFailed reports an order not sent because the database failed before
// the fleet's ask (StatusWriteFailed).
func IsStatusWriteFailed(err error) bool {
	var swf *StatusWriteFailed
	return errors.As(err, &swf)
}

// parkRefusedHand parks a complex order whose hand refused, under the cause
// the refusing leg carries, and reports whether err was one. A refused hand
// held nothing and the order is still acquiring: it waits, it does not fail.
func (d *Dispatcher) parkRefusedHand(order *orders.Order, err error) bool {
	r, ok := AsHandRefusal(err)
	if !ok {
		return false
	}
	d.setQueueReason(order, r.Code, r.Cause, r.ParkParams(order))
	d.dbg("complex: order %d held — hand refused at the %s leg (%s): %v", order.ID, r.Leg, r.Cause, r.Err)
	return true
}
