package dispatch

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The lane liveness floor: the periodic pass that wakes a quiesced plant. The
// evaluator and the held-leg re-drive are driven by change events, and when a
// plant quiesces the orders that could produce the next event are the ones
// waiting. So this pass derives lanes from the same durable state the handlers
// do and calls the same two functions, for both populations. It decides
// nothing (no threshold, no age). 60 seconds is the longest a releasable order
// sits after its event went missing; on a healthy plant it releases nobody.
// docs/lanes.md, "Liveness — every wait declares what ends it".

// floorWaiter is one order the floor found waiting, and enough of its state to
// tell afterwards whether the pass actually moved it.
//
// The snapshot exists because of the TRIPWIRE, not the release: the pass must
// record a defect for every order IT freed and stay silent otherwise, and
// "otherwise" is most passes. Comparing before and after is the only way to know
// which — EvaluateLaneReleases reports nothing to its caller, deliberately, and
// giving it a return value for this would put the floor's bookkeeping into the
// path the event handlers share.
type floorWaiter struct {
	orderID int64
	laneID  int64
	pop     WaitPopulation
	cause   QueueCause
	// state is the tuple that changes when an order is released: its status, how
	// far through its plan it is, and whether the fleet has it. Compared as a
	// whole rather than field by field because any one of them moving means the
	// pass did something.
	state string
	// key is the waiting state as the snapshot read it, before any cause
	// refresh: what the next pass compares against (R1).
	key floorKey
}

func waiterState(o *orders.Order) string {
	return fmt.Sprintf("%s|%d|%s", o.Status, o.WaitIndex, o.VendorOrderID)
}

// refreshWaiterCauses re-reads the live queue_cause for the waiters on one lane,
// in place, immediately before that lane is re-driven.
//
// Best-effort by construction: an unreadable order keeps the cause it was
// snapshotted with, which is exactly the behaviour that existed before this. A
// bookkeeping refresh must never be able to stop the floor from freeing anybody.
//
// It does NOT re-derive who is waiting — laneWaiters owns that, and a second
// opinion on the population is how a backstop becomes a second mechanism. Only
// the label is refreshed.
func (d *Dispatcher) refreshWaiterCauses(waiters []floorWaiter, laneID int64) {
	for i := range waiters {
		if waiters[i].laneID != laneID {
			continue
		}
		o, err := d.db.GetOrder(waiters[i].orderID)
		if err != nil || o == nil {
			continue
		}
		waiters[i].cause = QueueCause(o.QueueCause)
	}
}

// SweepLaneWaiters is one floor pass. Returns the number of defect records it
// wrote: the orders it freed that the previous pass had already left waiting
// (R1, below). It frees every waiter it can either way.
//
// A pass that frees nobody is the expected outcome and says nothing at all —
// see recordFloorRelease for why that silence is load-bearing.
func (d *Dispatcher) SweepLaneWaiters() int {
	// THE SWEEPS OVER LANE ROWS RUN FIRST, AND UNCONDITIONALLY: each releases a
	// ROW, not an order, and logs it, so they sit ahead of the early return and
	// outside the freed count. A row's release is otherwise an exit event, and an
	// order that resolved onto a bin elsewhere makes none (sweepLaneRows).
	d.sweepLaneRows()

	// PopVacateHeld's floor rides this tick too (vacate_hold.go). It is not a
	// lane wait and not in the accounting below; it records its own releases.
	d.sweepVacateWaiters()
	// So does PopTurnHeld's (table_turn_hold.go), and it is the table turn's
	// restart hook: the population is read from the plans.
	d.sweepTurnWaiters()
	// And PopReleaseUnsettled's and PopRedirectHeld's: a station release or a
	// redirect Core holds while it settles is asked again (settle_hold.go,
	// redirect_home.go), the population read from the plans.
	d.sweepSettleWaiters()
	// And the carrier keys' floor: a family key written around the Bins page's
	// save is picked up within a tick (carrier_keys.go).
	d.reloadCarrierKeysOnFloor()

	before, err := d.laneWaiters()
	if err != nil {
		log.Printf("lane floor: could not read the waiting set: %v (skipping this pass; the next one retries)", err)
		return 0
	}
	if len(before) == 0 {
		d.floorSeenMu.Lock()
		d.floorSeen = nil // nothing waits, so nothing waited across this pass
		d.floorSeenMu.Unlock()
		return 0
	}

	// Distinct lanes, so a lane holding six dwellers is evaluated once. The
	// floor takes no lock of its own: the evaluator's mutex serializes it
	// against a concurrent event.
	lanes := make(map[int64]bool, len(before))
	for _, w := range before {
		lanes[w.laneID] = true
	}
	if d.floorPassHook != nil {
		d.floorPassHook()
	}
	// What this call released, and nothing else: the floor records a waiter
	// only when its own evaluation released it, or its own re-drive advanced
	// the compound a held leg belongs to.
	mine := map[int64]bool{}
	redriven := map[int64]bool{}
	// One group pass per group (a waiter is keyed by its group); the held
	// legs stay per lane.
	passed := map[int64]bool{}
	groupOf := make(map[int64]int64, len(lanes))
	for laneID := range lanes {
		groupOf[laneID] = d.groupOfLane(laneID)
	}
	for laneID := range lanes {
		// Re-read the cause here, just before the re-drive: the opening
		// snapshot is older than the re-drives that ran since, and after a
		// release the cause is cleared.
		if g := groupOf[laneID]; g != 0 && !passed[g] {
			passed[g] = true
			for other, og := range groupOf {
				if og == g {
					d.refreshWaiterCauses(before, other)
				}
			}
			for _, id := range d.evaluateGroupReleases(g) {
				mine[id] = true
			}
		}
		for _, id := range d.redriveHeldCompoundLegs(laneID) {
			redriven[id] = true
		}
	}

	// A waiter born since the previous pass is not a missed event: the floor
	// still frees every waiter it finds, and writes the defect row only for one
	// whose same waiting state (order, status|wait index|vendor tuple, cause)
	// the previous pass also left waiting. +0 statements.
	// PIN: TestR1Pin_AWaiterBornSinceThePreviousPassIsNotAMissedEvent
	d.floorSeenMu.Lock()
	seen := d.floorSeen
	d.floorSeenMu.Unlock()
	still := make(map[floorKey]bool, len(before))

	freed := 0
	for _, w := range before {
		after, gErr := d.db.GetOrder(w.orderID)
		if gErr != nil || after == nil {
			// Unreadable now: it may well have been freed, but "may well" is not
			// what a defect record asserts. Skipping is the quiet direction, and a
			// record that over-reports is the failure this whole shape is avoiding.
			continue
		}
		if waiterState(after) == w.state {
			// still waiting — the ordinary case, and it is silent. Remembered under
			// the cause it carries now, the one the next pass's snapshot reads.
			still[floorKey{w.orderID, w.state, QueueCause(after.QueueCause)}] = true
			continue
		}
		owned := mine[w.orderID]
		if w.pop == PopCompoundLeg && after.ParentOrderID != nil {
			owned = owned || redriven[*after.ParentOrderID]
		}
		if !owned {
			continue // an event released it while this pass ran: not the floor's
		}
		if !seen[w.key] {
			continue // born since the previous pass: its event was in flight (R1)
		}
		d.recordFloorRelease(w)
		freed++
	}
	d.floorSeenMu.Lock()
	d.floorSeen = still
	d.floorSeenMu.Unlock()
	return freed
}

// floorKey is one waiter's waiting state as a floor pass saw it (R1): the
// order, its waiterState tuple (status, wait index, vendor order) and its
// cause.
type floorKey struct {
	orderID int64
	state   string
	cause   QueueCause
}

// sweepLaneRows is the floor's two sweeps over mouth rows: the dig rows
// (sweepDigRows) and a pull's shared source rows (sweepSourceRows).
func (d *Dispatcher) sweepLaneRows() {
	d.sweepDigRows()
	d.sweepSourceRows()
}

// sweepDigRows gives maybeReleaseDigOnLastBlockerOut a level-triggered door
// over every dig row (reservations.ListDigHolds): the row is the order's until
// its bin leaves the lane, and an order that resolved onto a bin elsewhere, or
// whose exit event was missed, sends nothing to the lane. It calls the function
// the exit event calls, so it keeps exactly what that keeps.
// PIN: TestDugLane_AnOrderThatResolvedElsewhereLetsGoOnTheFloor
func (d *Dispatcher) sweepDigRows() {
	holds, err := reservations.ListDigHolds(d.db.DB)
	if err != nil {
		log.Printf("lane floor: could not read the dig rows: %v (skipping this pass; the next one retries)", err)
		return
	}
	seen := map[int64]bool{}
	for _, h := range holds {
		if !seen[h.LaneID] {
			seen[h.LaneID] = true
			d.maybeReleaseDigOnLastBlockerOut(h.LaneID)
		}
	}
}

// sweepSourceRows is sweepDigRows for a pull's shared source hold
// (reservations.ListOutboundHolds). The row is the pull's until its bin leaves
// the lane, which the exit event answers at the lift (HandleTransitForLaneGate);
// a pull whose bin left unseen, or that resolved onto a bin elsewhere, sends
// nothing to the lane, and its row would keep every dig out until the order
// ends. It asks the holder what the dig release asks (ownerStillWorksLane),
// so it keeps exactly what that keeps, and drops the row the lift drops
// (ReleaseLaneHandoff). Statements: one read, then ownerStillWorksLane's per
// row held.
// PIN: TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor
func (d *Dispatcher) sweepSourceRows() {
	holds, err := reservations.ListOutboundHolds(d.db.DB)
	if err != nil {
		log.Printf("lane floor: could not read the source rows: %v (skipping this pass; the next one retries)", err)
		return
	}
	for _, h := range holds {
		keeps, _, ok := d.ownerStillWorksLane(h.OrderID, h.LaneID, "lane floor")
		if !ok || keeps {
			continue
		}
		if err := reservations.ReleaseLaneHandoff(d.db.DB, h.OrderID, h.LaneID); err != nil {
			log.Printf("lane floor: release order %d's source hold on lane %d: %v", h.OrderID, h.LaneID, err)
			continue
		}
		log.Printf("lane floor: order %d released its source hold on lane %d — no bin it claims, carries or "+
			"is coming for is in the lane, and it owes the lane no drop", h.OrderID, h.LaneID)
		d.EvaluateLaneReleases(h.LaneID)
		d.RedriveHeldCompoundLegs(h.LaneID)
	}
}

// laneWaiters is the floor's candidate derivation: every order waiting on a lane
// that the event path would have released, with the lane it waits on.
//
// IT DERIVES THE SAME SETS THE EVENT PATH DOES, from durable order state and
// nothing else — gate-staged is waitingAtLane, the one predicate
// gateStagedForGroup reads too; the leg set is orders.AwaitingFleetSQL, exactly
// as ListHeldLegParentsInLane reads it. A floor with its own idea of who is
// waiting would find a different population from the one it re-drives, which is
// how a backstop becomes a second mechanism.
func (d *Dispatcher) laneWaiters() ([]floorWaiter, error) {
	var out []floorWaiter

	// ── gate-staged dwellers ──────────────────────────────────────────────
	candidates, err := d.db.ActiveGateCandidates()
	if err != nil {
		return nil, fmt.Errorf("list gate candidates: %w", err)
	}
	for _, c := range candidates {
		_, w, ok := waitingAtLane(c)
		if !ok {
			continue
		}
		out = append(out, floorWaiter{
			orderID: c.ID, laneID: w.WaitLane, pop: PopGateStaged,
			cause: QueueCause(c.QueueCause), state: waiterState(c.Order),
			key: floorKey{c.ID, waiterState(c.Order), QueueCause(c.QueueCause)},
		})
	}

	// ── held compound legs ────────────────────────────────────────────────
	legs, err := d.db.ListLaneHeldLegs()
	if err != nil {
		return nil, fmt.Errorf("list held legs: %w", err)
	}
	for _, l := range legs {
		out = append(out, floorWaiter{
			orderID: l.OrderID, laneID: l.LaneID, pop: PopCompoundLeg,
			cause: QueueCause(l.QueueCause), state: l.State,
			key: floorKey{l.OrderID, l.State, QueueCause(l.QueueCause)},
		})
	}
	return out, nil
}

// MarkStationWaitIfOwned writes CauseStationWait on an order that has just
// staged at a wait the station owns, and does nothing otherwise: a lane wait's
// cause is the evaluator's, and more specific. Without it the row is blank,
// permanently, since Core does not floor a station wait (PopStationWait).
// Best-effort. It returns the wait's point for the OrderStaged push: its
// ordinal among the order's station waits (nil at a lane wait) and its kind;
// an unreadable order or plan returns nil and "".
func (d *Dispatcher) MarkStationWaitIfOwned(orderID int64) (stationWait *int, waitKind string) {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return nil, ""
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(order.StepsJSON), &steps) != nil {
		return nil, ""
	}
	stationWait, waitKind, ok := stationPoint(steps, order.WaitIndex)
	if !ok || stationWait == nil {
		return nil, waitKind
	}
	w, _ := waitAt(steps, order.WaitIndex)
	cause := CauseStationWait
	if d.swapPartnerAlreadyFinished(order) {
		cause = CauseSwapPartnerFinished
	}
	d.setQueueReason(order, protocol.QueueWaitingForPartner, cause,
		QueueParams{Destination: w.Node})
	return stationWait, waitKind
}

// stationPoint numbers the wait at waitIndex for the wire: its ordinal among
// the plan's station waits (nil when Core owns it) and its kind, a station
// wait's untagged drain-window form reported as WaitKindStation. ok is false
// when waitIndex names no wait.
//
// The owner is coreOwnsWait's answer, so a station wait Core holds on a vacate
// stamp reports nil and WaitKindVacate: the station has released it and must
// not be offered it again. The ordinal still counts stored station waits,
// which is how the Edge numbers its own copy of the plan.
func stationPoint(steps []resolvedStep, waitIndex int) (stationWait *int, waitKind string, ok bool) {
	seen, station := 0, 0
	for _, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		isStation := protocol.IsStationWaitKind(s.WaitKind)
		if seen == waitIndex {
			// An unrecognised kind is Core's (protocol.IsCoreWaitKind): refused
			// at splice, and reported as written.
			if coreOwnsWait(steps, waitIndex) {
				return nil, coreWaitKind(s), true
			}
			n := station
			return &n, protocol.WaitKindStation, true
		}
		if isStation {
			station++
		}
		seen++
	}
	return nil, "", false
}

// swapPartnerAlreadyFinished reports whether this leg is the survivor of a
// swap whose other half already confirmed, which narrows CauseStationWait to
// CauseSwapPartnerFinished. Success only: a failed, cancelled or skipped
// partner is HandleSwapPeerTerminal's, which unwinds the survivor.
// Best-effort; it chooses a sentence and releases nothing.
func (d *Dispatcher) swapPartnerAlreadyFinished(order *orders.Order) bool {
	sibUUID, err := d.db.OrderSiblingUUID(order.ID)
	if err != nil || sibUUID == "" {
		return false
	}
	peer, err := d.db.GetOrderByUUID(sibUUID)
	if err != nil || peer == nil {
		return false
	}
	return peer.Status == protocol.StatusConfirmed
}

// laneOfGateWait returns the lane an order is parked at, or 0.
//
// Same walk IsGateStaged just did, and that duplication is deliberate: making
// IsGateStaged return the lane would give a widely-used predicate a second
// return value that almost every caller discards, and the parse is over a string
// already in memory.
func laneOfGateWait(o *orders.Order) int64 {
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(o.StepsJSON), &steps); err != nil {
		return 0
	}
	w, ok := waitAt(steps, o.WaitIndex)
	if !ok || w.WaitKind != WaitKindLane {
		return 0
	}
	return w.WaitLane
}

// floorReleaseAction is the recovery_actions verb: one string, because the
// histogram of floor releases is a GROUP BY over these rows.
const floorReleaseAction = "lane_floor_release"

// recordFloorRelease writes the defect record for one order the floor freed: a
// recovery_actions row, so floor releases can be grouped by cause into a
// ranked worklist of missing emitters. The cause is the payload, and
// causeReleasers turns it into the sentence naming what should have ended the
// wait. It is written only when the pass freed something. A fleet-refusal
// release is expected, not a missing emitter; it is recorded the same way and
// separated by cause at read time.
// PIN: TestFloor_IsSilentWhenItFreesNobody
func (d *Dispatcher) recordFloorRelease(w floorWaiter) {
	// THREE CASES, AND THEY ARE DIFFERENT DEFECTS. Collapsing them was wrong on
	// the first live run: an order parked before its refusal arm wrote a cause
	// was reported as "causeReleasers has no row", which accuses the inventory of
	// a gap it does not have and sends the reader to the wrong file.
	cause := w.cause
	var should string
	switch r, ok := releaserFor(w.cause); {
	case w.cause == "":
		// A blank cause is two defects: an arm that refused without
		// setQueueReason, or an order nothing ever evaluated. The record names
		// both and how to tell them apart; the row carries no "evaluated" bit.
		cause = "(none)"
		should = "THE ROW CARRIED NO CAUSE, and that is TWO possible defects. Either (a) something " +
			"refused this order without recording a reason — the log will show a refusal for it; " +
			"or (b) NOTHING EVER EVALUATED IT, in which case there is no refusal to find and the " +
			"defect is the missing event that should have triggered an evaluation before the " +
			"floor's tick. Check the log for a refusal naming this order: if there is none, it is " +
			"(b). This is not an inventory gap either way"
	case !ok:
		should = "no releaser is on file for this cause — the releaser inventory has no row for it, " +
			"which is itself the defect"
	case !slices.Contains(r.populations, w.pop):
		// A cause from another population is a stale label, not this wait's
		// reason: the floor reaches only lane waits.
		should = fmt.Sprintf("the row carried a cause from another population (%q is a wait of %v, "+
			"this waiter is %s): a stale label left by the wait before this one, not why this one "+
			"waited. Read it as a blank cause", w.cause, r.populations, w.pop)
	case r.finding != "":
		should = r.finding
	case r.what != "":
		should = "the event that should have ended it: " + r.what
	}

	detail := fmt.Sprintf("freed by the lane liveness floor, not by an event (%s, lane %d, cause %q). %s",
		w.pop, w.laneID, cause, should)

	if err := d.db.RecordRecoveryAction(floorReleaseAction, "order", w.orderID, detail, "system"); err != nil {
		log.Printf("lane floor: could not record the release of order %d: %v", w.orderID, err)
	}

	// The one loud case: a floor release of a gate-staged order means no
	// event released a committed robot's lane wait. It does not mean the robot
	// waited: it is usually still driving its earlier steps (a dig leg sent
	// in to lift counts only once its blocker is up, digLegNotYetLifted).
	if w.pop == PopGateStaged {
		log.Printf("LANE FLOOR: order %d was waiting at lane %d under %q and only the periodic floor "+
			"freed it — no event released its wait. Its robot may still have been driving to the mark; "+
			"it stood only if it reached the mark first, for up to one interval. %s",
			w.orderID, w.laneID, cause, should)
		return
	}
	log.Printf("lane floor: released order %d (%s, lane %d, cause %q)", w.orderID, w.pop, w.laneID, cause)
}
