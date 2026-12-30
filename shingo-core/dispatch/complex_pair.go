package dispatch

import (
	"cmp"
	"fmt"
	"log"
	"sort"

	"shingo/protocol"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// A coordinated pair is one job: both legs are admitted in the same scanner
// pass, or neither is, and the first refusal parks the whole pair under one
// cause, holding nothing. The rule reads the pair structure (the order names a
// sibling), never SwapMode. The pivot exception, what counts as the pair, why
// it is decided at dispatch and not at release, the leader, and what still
// queues at full capacity: docs/order-builder-dispatch.md, "A coordinated pair
// is one job". PIN: TestPairRule_BothLegsSourceDispatchInOnePass

// coordinatedPairLegs returns the acquiring legs of order's coordinated pair, in
// ascending order-id order, or, when the pair cannot be evaluated this pass,
// what Core knows of the partner it is missing:
//
//	(nil,  nil)   a solo order. Runs the ordinary per-order phases.
//	(nil,  wait)  an incomplete pair: this order names a partner whose row does
//	              not exist, or whose row is neither acquiring, committed to the
//	              fleet, nor terminal (it is digging its own bin out). Nothing
//	              dispatches. wait.refused is set when Core refused the partner
//	              at intake: its row never will exist, and the leg fails.
//	              wait.unread is set when one of these reads failed: whether
//	              there is a partner, or what it is, is not known, and an order
//	              sent on that could be half of a swap going alone.
//	              PIN: TestPairRule_ALegWhosePartnerDoesNotReadWaits
//	(legs, nil)   the pair, filtered to the legs still acquiring — one leg when
//	              the partner is committed or terminal.
//
// Both legs carry the sibling pointer, so what is missing for the leg created
// first is its partner's row; the partner's intake acquire asks the pair's
// leader and releases it. A terminal sibling is not a leg: the peer-terminal
// handler resolves it from the surviving side (applySwapGates).
// PIN: TestSwapPeerTerminalRace_LiveLegResolvesDeadSibling
func (d *Dispatcher) coordinatedPairLegs(order *orders.Order) ([]*orders.Order, *pairWait) {
	sibUUID, err := d.db.OrderSiblingUUID(order.ID)
	if err != nil {
		return nil, &pairWait{unread: fmt.Errorf("whether it has a partner did not read: %w", err)}
	}
	if sibUUID == "" {
		return nil, nil // not a pair
	}
	// GetOrderByUUID answers a missing row with sql.ErrNoRows, not (nil, nil), so
	// absence is the error's business to say and readFailed's to tell apart.
	sib, sibErr := d.db.GetOrderByUUID(sibUUID)
	if readFailed(sibErr) {
		return nil, &pairWait{unread: fmt.Errorf("its partner %s did not read: %w", sibUUID, sibErr)}
	}
	if sib == nil {
		// Declared partner, no row. Either Core has not received it yet — a wait
		// its intake ends — or Core refused it and it never will. Only the record
		// intake keeps of a refusal tells the two apart.
		refused, rerr := d.db.GetIntakeRefusal(sibUUID)
		if rerr != nil {
			return nil, &pairWait{unread: fmt.Errorf("whether its partner %s was refused did not read: %w", sibUUID, rerr)}
		}
		return nil, &pairWait{refused: refused}
	}

	// On-read repair of the bidirectional link: a peer whose back-link is missing
	// (a failed back-link write, or an older Edge that named the sibling on one
	// leg only) is healed once both rows exist, so the partner does not read
	// itself as a solo order. Idempotent, and only when actually missing.
	if sib.SiblingOrderUUID != order.EdgeUUID {
		if _, rerr := d.db.LinkOrderSiblingsByEdgeUUID(order.EdgeUUID, sibUUID); rerr != nil {
			log.Printf("dispatch: swap back-link repair for order %d sib %s: %v", order.ID, sibUUID, rerr)
		}
	}

	// A partner that is not acquiring is not therefore gone: one committed to the
	// fleet or dead leaves a one-leg slice, but one `reshuffling` has pivoted into
	// its own dig and is coming back, so this leg waits for it rather than an evac
	// lifting the line's bin with no replacement committed.
	if !sib.Acquiring() && !protocol.IsTerminal(sib.Status) && !pairLegCommitted(sib) {
		return nil, &pairWait{partner: sib}
	}

	legs := make([]*orders.Order, 0, 2)
	for _, leg := range []*orders.Order{order, sib} {
		if leg.Acquiring() {
			legs = append(legs, leg)
		}
	}
	sort.Slice(legs, func(i, j int) bool { return legs[i].ID < legs[j].ID })
	return legs, nil
}

// pairWait is what Core knows of the partner an incomplete pair is waiting on.
type pairWait struct {
	// partner is the partner's row, or nil when Core has none.
	partner *orders.Order
	// refused is Core's record of refusing the partner at intake. Non-nil means
	// the row will never exist, so there is nothing to wait for.
	refused *orders.IntakeRefusal
	// unread is the read that failed, nil when every read answered.
	unread error
}

// pairLegCommitted reports whether a pair leg has been handed to the fleet: the
// vendor has it (dispatched, in transit, staged, or faulted inside its grace
// period) or it has delivered. Its partner then goes on its own — the pass that
// committed this leg already made the both-or-neither decision.
//
// A leg Core is asking the fleet for (an open ask) reads committed: its pass
// made that decision and holds its hand, and the fleet's answer, not the
// partner, settles it.
func pairLegCommitted(o *orders.Order) bool {
	return o.AskOpen() || protocol.IsVendorTracked(o.Status) || o.Status == StatusDelivered
}

// preparedLeg is one leg that has cleared every acquisition phase and is
// waiting for the pair's commit stage, with the resolved steps the fleet create
// needs. It exists only between the two stages of one pass.
type preparedLeg struct {
	order *orders.Order
	steps []resolvedStep
	hand  Hand
}

// dispatchPairInOnePass is the pair rule's body. Stage 1 prepares every leg
// (plan, gates, the soft reserves, the lane verdict, the hand it would take);
// only when every leg has cleared does stage 2 build the creates, and
// commitPairToFleet takes both hands in one transaction and asks the fleet.
// Nothing is hard before that hand, so an abort costs a release and a wait.
// The leg with the lowest id among those still acquiring leads and the other
// returns the pass's verdict having touched nothing, derived every pass. A
// one-leg slice is the completion path or the death rule's. A leg that
// pivoted into its own dig keeps its lane (only LaneLock.Unlock may drop a
// dig's mouth row) and its partners park. PIN: TestPairRule_PressIndexPivotingLegHoldsItsPartner
func (d *Dispatcher) dispatchPairInOnePass(self *orders.Order, legs []*orders.Order) error {
	if legs[0].ID != self.ID {
		d.waitLines.Say(d.DebugLog, self.ID, WaitOf(self),
			"complex: order %d defers this pass to pair leader %d", self.ID, legs[0].ID)
		return fmt.Errorf("complex order %d: pair led by order %d this pass", self.ID, legs[0].ID)
	}

	// STAGE 1: each leg's soft half, lifters first (stageOneOrder): its plan, its
	// soft reserves, its admission verdict and the hand it would take. The leg
	// prepared first hands the next its plan and the pickups it reserved
	// (pairPass), which the vacated-slot rule reads; nothing is hard yet.
	ready := make([]preparedLeg, 0, len(legs))
	pc := &pairPass{}
	// A leg with nothing to lift is set aside, and skipped once its partner is
	// sent: until then a person may feed the line, and it has a bin to take away.
	// PIN: TestPair_TheTakeAwayIsSkippedOnlyWhenItsPartnerGoes
	var moot []*orders.Order
	var unread error
	ordered := stageOneOrder(legs, func(n string) bool {
		storage, err := isStorageDropoff(d.db, n)
		unread = cmp.Or(unread, err)
		return storage
	})
	if unread != nil {
		d.parkUnread(self, protocol.QueueWaitingForPartner, unread)
		return d.pairLegStopped(legs, self, unread)
	}
	for _, leg := range ordered {
		steps, hand, reserved, st := d.prepareComplexHand(leg, pc)
		if st.moot {
			moot = append(moot, leg)
			continue
		}
		if st.done {
			return d.pairLegStopped(legs, leg, st.err)
		}
		ready = append(ready, preparedLeg{order: leg, steps: steps, hand: hand})
		if pc.partner == nil {
			pc.partner, pc.steps, pc.claimed = leg, steps, reserved
		}
	}

	// STAGE 2: each leg's create, built and not sent.
	commits := make([]*complexCommit, 0, len(ready))
	for _, p := range ready {
		c, err := d.buildComplexCommit(p.order, p.steps, p.hand)
		if err != nil {
			return d.pairLegStopped(legs, p.order, err)
		}
		commits = append(commits, c)
	}
	var err error
	if len(commits) > 0 {
		err = d.commitPairToFleet(legs, commits)
	}
	for _, leg := range moot {
		if err == nil {
			_ = d.skipMoot(leg)
		} else {
			writeQueueWait(d.db, log.Printf, "dispatch: pair park", leg, WaitOf(commits[0].order))
		}
	}
	return err
}

// commitPairToFleet sends a pair as one job: both legs' hands and asks in one
// transaction (acquireHands), so the pair holds both or neither; then the
// creates, lifter first, each leg's `dispatched` written by its own yes
// (handoverToFleet, LifecycleService.Dispatch), so a cancel can end one leg
// between the two yeses:
//
//   - a hand refused on either leg holds nothing for either: the pair parks on
//     that leg's cause (pairLegStopped), as a refusal in stage 1 does;
//   - the lifter's create refused: nothing of the pair is with the fleet, so
//     both demote through the one door, the return without having been asked;
//   - the lifter accepted and the return refused: the lifter is with the fleet
//     and is not preempted; the return demotes alone, holding nothing hard,
//     bound to its sibling, and re-acquires through its own hand next pass.
//
// PIN: TestVacatedSlot_P12_LifterCreateFailsDropperNotCreated
func (d *Dispatcher) commitPairToFleet(legs []*orders.Order, commits []*complexCommit) error {
	takes := make([]handTake, 0, len(commits))
	for _, c := range commits {
		if err := d.assertDeclaredEveryLaneItEnters(c.order.ID, c.req, c.entering, c.hand.nodeReads(d.db)); err != nil {
			d.refuseComplexHandover(c.order, err)
			return d.pairLegStopped(legs, c.order, err)
		}
		if d.preHandHook != nil {
			d.preHandHook(c.order.ID)
		}
		takes = append(takes, handTake{order: c.order, hand: c.hand, entering: c.entering, ask: c.req.OrderID})
	}
	if i, err := d.acquireHands(takes); err != nil {
		c := commits[i]
		if IsConcurrentTransition(err) {
			// Another caller owns this leg and is dispatching it; the hand rolled
			// back, so nothing of either leg is held. Leave both alone.
			log.Printf("dispatch: pair leg %d was dispatched by another caller first — yielding the pair: %v",
				c.order.ID, err)
			return err
		}
		d.refuseComplexHandover(c.order, err)
		return d.pairLegStopped(legs, c.order, err)
	}

	for i, c := range commits {
		if err := d.handoverToFleet(c.order, c.req, c.actor); err != nil {
			concurrent := IsConcurrentTransition(err)
			if !concurrent {
				d.undoLaneOccupancy(c.order.ID)
			}
			d.refuseComplexHandover(c.order, err)
			if i == 0 && !concurrent {
				// Nothing of the pair is with the fleet: the legs after this one
				// were held with it and are let go with it, through the same door.
				// Their asks were opened with the lifter's and never sent: each
				// closes with its holds demoted in one transaction, as the
				// lifter's did, and then waits under the lifter's cause.
				for _, rest := range commits[1:] {
					refusal := err
					if d.refuseAsk(rest.order, rest.req.OrderID) {
						refusal = &AskClosed{OrderID: rest.order.ID, Err: err}
					}
					d.undoLaneOccupancy(rest.order.ID)
					code, cause, params := FleetRefusalCause(err, rest.order.DeliveryNode)
					d.DemoteAfterFleetRefusal(rest.order, refusal, code, cause, params)
				}
			}
			return err
		}
		d.afterComplexCreate(c)
	}
	return nil
}

// pairLegStopped answers a pair whose leg stopped before the pair was sent —
// in its preparation, its build, or its hand — and returns err. Three shapes,
// asked of the leg as it now stands:
//
//   - it ended: the death rule has the pair (HandleSwapPeerTerminal), and the
//     other legs let go of what they reserved;
//   - it pivoted into its own dig: it keeps its lane, and the others wait for it;
//   - it waits: the pair parks on its cause, holding nothing (parkPair).
func (d *Dispatcher) pairLegStopped(legs []*orders.Order, leg *orders.Order, err error) error {
	fresh, ferr := d.db.GetOrder(leg.ID)
	if ferr == nil && fresh != nil && protocol.IsTerminal(fresh.Status) {
		for _, other := range legs {
			if other.ID != leg.ID {
				d.releaseLegHoldings(other, "pair leg died in the pass")
			}
		}
		if kind := swapTerminalKind(fresh.Status); kind != "" {
			if err := d.HandleSwapPeerTerminal(fresh.ID, kind); err != nil {
				log.Printf("dispatch: pair leg %d died in the pass: %v (the engine asks again)", leg.ID, err)
			}
		}
		d.dbg("complex: pair leg %d went %s during its pass — the death rule has the pair", leg.ID, fresh.Status)
		return err
	}
	if ferr == nil && fresh != nil && fresh.Status == StatusReshuffling {
		for _, other := range legs {
			if other.ID != leg.ID {
				_ = d.parkPairAwaitingPartner(other, fresh)
			}
		}
		d.dbg("complex: pair leg %d pivoted into its own dig — it keeps its lane; its partner waits", leg.ID)
		return err
	}
	d.parkPair(legs, leg)
	return err
}

// parkPair releases everything the pass acquired for every leg and writes the
// blocked leg's cause onto all of them: one pair, one cause. The cause is the
// one the blocked leg's phase computed, copied verbatim (sentence, code, tag),
// since the arm that decided is the one that can name it and its releaser row
// already exists. It holds nothing: an incomplete pair's partials (the
// supply's source bin, the evac's outbound slot) are what another pair needs
// to complete. The release is best-effort and loud; the reconciliation sweeps
// (ReleaseAcquiringOrphanClaims, the owner-liveness reaper) are the backstop.
// PIN: TestPairRule_BlockedEvacParksThePairHoldingNothing
func (d *Dispatcher) parkPair(legs []*orders.Order, blocked *orders.Order) {
	for _, leg := range legs {
		d.releaseLegHoldings(leg, "pair park")
		d.backToSent(leg)
	}

	// Re-read the blocked leg: its phase wrote the queue detail through
	// WriteQueueDetail, which updates the in-memory struct too, but the struct
	// the scanner handed us is not necessarily that one (applySwapGates re-reads
	// its own copy). The row is the authority.
	src, err := d.db.GetOrder(blocked.ID)
	if err != nil || src == nil {
		log.Printf("dispatch: pair park — could not re-read blocked order %d for its cause: %v", blocked.ID, err)
		return
	}
	if src.QueueReason == "" {
		// A phase that parked without naming a cause is a defect in that phase,
		// not something to invent an answer for here. Log it rather than write a
		// blank sentence over the partner's row.
		log.Printf("dispatch: pair park — order %d parked with no queue reason; leaving its partner's row alone", blocked.ID)
		return
	}
	// The partner takes the blocked leg's wait as it stands, through the one
	// door: an unchanged row writes nothing, and a partner whose wait changed is
	// told at its station like any other changed wait.
	for _, leg := range legs {
		if leg.ID == blocked.ID {
			continue
		}
		writeQueueWait(d.db, log.Printf, "dispatch: pair park", leg, WaitOf(src))
	}
	// Said once per wait of the pair, which its leader names (WaitLines).
	d.waitLines.Say(d.DebugLog, legs[0].ID, WaitOf(src),
		"complex: pair parked on order %d's cause (%s); %d leg(s) holding nothing",
		blocked.ID, src.QueueCause, len(legs))
}

// releaseLegHoldings hands back everything a pair leg acquired — bin and slot
// claims, reservations, its bin pointer (ReleaseOrderHoldings) and its lane rows
// — without moving its status. Best-effort and loud: the reconciliation sweeps
// are the backstop for a row that leaks past here, and failing a park because a
// release errored would trade a described wait for an undescribed stall.
func (d *Dispatcher) releaseLegHoldings(leg *orders.Order, why string) {
	// THE SLOTS IT HELD ARE READ FIRST: a lane this leg walled only through a
	// slot row (a never-dispatched deeper store, stillComingToLane) is woken
	// once the row is gone (wakeLanesOfSlots), or its dweller waits for the floor.
	var slots []int64
	if rows, err := d.db.ListReservationsByOrder(leg.ID); err == nil {
		for _, r := range rows {
			if r.Kind == reservations.KindSlot {
				slots = append(slots, r.NodeID)
			}
		}
	}
	if err := d.db.ReleaseOrderHoldings(leg.ID); err != nil {
		log.Printf("dispatch: %s — release holdings for order %d: %v (reconciliation will sweep it)", why, leg.ID, err)
	} else {
		d.wakeLanesOfSlots(slots...)
	}
	if err := d.ReleaseLanesForOrder(leg.ID); err != nil {
		log.Printf("dispatch: %s — release lanes for order %d: %v", why, leg.ID, err)
	}
}

// parkPairAwaitingPartner parks a leg whose partner is not ready to go with it:
// Core has no row for it yet (partner nil), or its row is digging its own bin
// out. Nothing dispatches and nothing is held. It parks under CauseSwapHold,
// that cause's one producer; the sentence says which of the two waits it is,
// because they end at different events. The releasers are the partner's own
// transitions: its intake's acquire asks the pair's leader, and a finished dig
// resumes it through `pending`. A partner refused at intake never lands, and
// failForRefusedPartner ends the wait.
func (d *Dispatcher) parkPairAwaitingPartner(order, partner *orders.Order) error {
	var partnerStatus protocol.Status
	if partner != nil {
		partnerStatus = partner.Status
	}
	d.releaseLegHoldings(order, "awaiting-partner park")
	d.setQueueReason(order, protocol.QueueWaitingForPartner, CauseSwapHold,
		QueueParams{Sibling: order.SiblingOrderUUID, SiblingStatus: partnerStatus})
	d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order),
		"complex: order %d holding — coordinated partner %s is not ready to go with it", order.ID, order.SiblingOrderUUID)
	return fmt.Errorf("complex order %d: waiting for coordinated partner %s", order.ID, order.SiblingOrderUUID)
}

// parkUnreadPair parks an order whose partner Core could not read. A leg whose
// own row names a partner lets go of what it holds, as a stopped pair does; an
// order that names none keeps it, since it may be no pair's at all.
func (d *Dispatcher) parkUnreadPair(order *orders.Order, err error) error {
	if order.SiblingOrderUUID != "" {
		d.releaseLegHoldings(order, "unread-partner park")
	}
	d.parkUnread(order, protocol.QueueWaitingForPartner, err)
	return fmt.Errorf("complex order %d: %w", order.ID, err)
}

// failForRefusedPartner ends a pair leg whose partner Core refused at intake:
// the partner's row will never exist, so a wait for it has no releaser. It
// fails as a failure, not a peer unwind (TermPartnerRefused), carrying the
// partner's own refusal, the only account of what went wrong. Two callers, one
// per order of events: complex intake when the refusal lands on a leg already
// here (refuseComplexIntake), and this leg's own pass when it arrives after
// (DispatchPreparedComplex, from coordinatedPairLegs' record).
func (d *Dispatcher) failForRefusedPartner(order *orders.Order, r *orders.IntakeRefusal) error {
	detail := fmt.Sprintf("partner order %s was refused by Core at intake (%s: %s) — this leg cannot go without it",
		r.EdgeUUID, r.ErrorCode, r.Detail)
	d.releaseLegHoldings(order, "partner refused")
	d.failOrderInternal(order, string(protocol.TermPartnerRefused), detail)
	return fmt.Errorf("complex order %d: %s", order.ID, detail)
}
