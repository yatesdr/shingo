package dispatch

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// Admission answers lane safety for one move: is a foreign dig holding the
// lane, is another order inside it, can the slot the move picks from be
// reached. It does not answer ordering (laneEntryCause), the mouth acquire
// (admitMouth, under its advisory lock in the acquire transaction) or source
// resolution (the finder and the placer). Who asks it and who must not:
// docs/lanes.md, "Who asks admission, and who must not". The maintenance
// call-over (engine/maintenance.go dispatchMaintenance) is a must-not by
// construction: its move point is refused at save and before the send when it
// names a lane slot (engine.MaintenancePointProblems), so it can never put an
// unrecorded robot in a lane.

// GateVerdict is a lane-gate decision: admitted, or refused with a cause, the
// lane that refused and the order it waits behind. The zero value is a refusal,
// and every arm that cannot decide returns it beside its error, so a caller
// that drops the error still refuses. admit and laneEntryCause both return it;
// classifyLaneEntry returns a bare QueueCause because it cannot fail.
// PIN: TestAdmit_UndeterminedIsNeverAdmitted
type GateVerdict struct {
	admitted bool
	cause    QueueCause
	lane     string
	blocker  int64
	inside   int64
}

// Admitted reports whether the move may proceed. False on the zero value.
func (v GateVerdict) Admitted() bool { return v.admitted }

// Cause is the engineer-facing tag for a refusal, and "" when admitted.
func (v GateVerdict) Cause() QueueCause { return v.cause }

// Lane names the lane that refused, for the wait's sentence: a rearranging or
// buried-cart wait names it, "Waiting for a slot" does not. "" when admitted,
// and "" on a refusal whose decider has no single lane to name (the ordering
// gate).
func (v GateVerdict) Lane() string { return v.lane }

// Admitted is the verdict that admits. It, RefusedAt, RefusedBy and
// RefusedHeldBy build a verdict, so no call site spells "admitted" as a struct
// literal that a future field would silently default. The zero value is a
// refusal without a cause.
func Admitted() GateVerdict { return GateVerdict{admitted: true} }

// RefusedAt is a refusal with its cause and the lane that did the refusing.
func RefusedAt(c QueueCause, laneName string) GateVerdict {
	return GateVerdict{cause: c, lane: laneName}
}

// RefusedBy is a refusal with its cause and the order it waits behind: the one
// whose own event releases it.
func RefusedBy(c QueueCause, blocker int64) GateVerdict {
	return GateVerdict{cause: c, blocker: blocker}
}

// RefusedHeldBy is RefusedAt naming the order that holds the lane: the wait
// ends at that order's own event (its pickup, its end).
func RefusedHeldBy(c QueueCause, laneName string, holder int64) GateVerdict {
	return GateVerdict{cause: c, lane: laneName, blocker: holder}
}

// Blocker is the order a refusal waits behind, 0 when none is named.
func (v GateVerdict) Blocker() int64 { return v.blocker }

// RefusedInside is RefusedAt naming an order inside the lane. It is named for
// the engineer's answer (waitReason), not as the order the row waits behind,
// so the row's sentence stays RefusedAt's.
func RefusedInside(c QueueCause, laneName string, inside int64) GateVerdict {
	return GateVerdict{cause: c, lane: laneName, inside: inside}
}

// Inside is the order inside the lane a refusal names, 0 when none is named.
func (v GateVerdict) Inside() int64 { return v.inside }

// admissionSituation is what admission is asked about. A nil source or
// destination means the move does not touch one (a retrieve to a line node has
// no destination lane), never "unknown": a caller that could not resolve a node
// must not reach here.
type admissionSituation struct {
	// order is the order that wants to move. The dig exemption reads its
	// parent (ownsDig), so a compound child asks as its parent.
	order *orders.Order
	// sourceNode is where the move picks, nil when it picks nowhere.
	sourceNode *nodes.Node
	// destNode is where the move places, nil when it places nowhere.
	destNode *nodes.Node
	// skip names the questions this caller does not ask. The zero value skips
	// nothing.
	skip admissionSkips
	// reads answers the lane question for a caller that holds a complex
	// attempt's read of its plan (admitPlan: attemptNodes); nil asks the store.
	reads nodeReads
}

// admissionSkips names the physical questions a caller does not ask. The zero
// value asks everything, so a caller that forgets the field gets the
// conservative answer.
// PIN: TestAdmissionSkips_OnlyConditionalSkipIsOccupancyWhenGated
//
// A caller may skip a question only when its path answers it elsewhere, at a
// symbol its skip set's doc names, and only when the refusal it would
// otherwise make has a named releaser.
// PIN: TestAdmissionSkips_EverySetHasItsJustification
// The dig question has no field: only entryWhenGated, which defers every
// question to the gate, passes it by.
type admissionSkips struct {
	reachability bool
	// entryWhenGated defers every in-lane question (dig, occupancy,
	// reachability) to the gate. A caller sets it when its create stops at the
	// lane's wait point, outside the corridor: gateEntryVerdict and
	// laneGateRetrieveCause ask everything at the tail append, so the robot
	// does its pre-lane work first. Every lane is marked (store/nodes/marks.go:
	// the store refuses an unmarked lane, boot refuses a database with one), so a
	// declaring caller is admitted on every lane.
	// PIN: TestGatePair_NeitherPartnerIsHeldBeforeTheFleetCreate
	entryWhenGated bool
}

// skipsForPlainEntry is the fresh-bin plain caller's skip set
// (AdmitLanesForOrder with EntryFreshBin).
//
// reachability: the finder answered it this tick, by the post-find
// accessibility check of plan.Finder.Pick for an empty intent and by the NGRP
// resolver's BuriedError (GroupResolver.scanChildren,
// binresolver/group_resolver.go) for a full retrieve; both route to a reshuffle.
// entryWhenGated: the create stops at the wait point; gateEntryVerdict and
// laneGateRetrieveCause (lane_gate_release.go) ask every question at the tail
// append, with nothing skipped.
var skipsForPlainEntry = admissionSkips{reachability: true, entryWhenGated: true}

// EntryKind names which plain-entry caller asks, because only the fresh-bin
// caller has had reachability answered, by the finder.
type EntryKind int

const (
	// EntryFreshBin is the caller that resolved its source through the finder
	// this tick (Scanner.admitLanes), which answers reachability: see
	// skipsForPlainEntry.
	EntryFreshBin EntryKind = iota
	// EntryHeldBin is the caller that reuses a bin claimed on an earlier tick
	// and never calls the finder (HandHeld, from the scanner's held-bin arm),
	// so a store may have buried the bin in between: it asks reachability.
	EntryHeldBin
)

// skipsForEntry returns the skip set for a plain-entry caller.
func skipsForEntry(kind EntryKind) admissionSkips {
	if kind == EntryHeldBin {
		// The held-bin caller asks reachability, which the fresh caller's
		// finder answered. It shares entryWhenGated: that flag says where the
		// dispatch ends, not what the caller knows.
		// Scar: dispatch-held-bin-asks-reachability
		return admissionSkips{entryWhenGated: true}
	}
	return skipsForPlainEntry
}

// skipsForGatedStoreEntry is what the group's pass asks before letting a
// gate-staged store into its lane (gateEntryVerdict): everything.
// The dig is asked because a coordinated order does not pass the scanner's
// admit. Occupancy is asked so the lane is single file: the first partner of a
// same-origin pair takes its occupancy row at the tail append (appendGateTail),
// and the second is refused with lane-occupied and stays a candidate until the
// next lane-clearing event re-runs the evaluator (engine/wiring_lane_gate.go).
// The wait lands on a robot at the gate point, never on the press.
// PIN: TestGatePair_SameOriginPairSerializesAtTheMouth
var skipsForGatedStoreEntry = admissionSkips{}

// skipsForGateStagedRetrieve is deleted: laneGateRetrieveCause asks everything.

// skipsForComplexEntry is what a coordinated order asks before its fleet
// create (admitComplexLanesVerdict, through admitPlan). Like the plain
// callers it sets entryWhenGated: its create stops at the wait point, so every
// in-lane question, reachability included, is asked at the tail append by
// gateEntryVerdict (lane_gate_release.go), which skips nothing. The order
// takes occupancy at the hand on the nodes it enters before its first wait
// (planNodes).
var skipsForComplexEntry = admissionSkips{entryWhenGated: true}

// planNodes returns the nodes a plan's pickup and dropoff steps name,
// skipping what admitPlan skips. It is the same walk, so an order takes
// occupancy on exactly the lanes it was admitted to.
func (d *Dispatcher) planNodes(r nodeReads, steps []resolvedStep) []*nodes.Node {
	var out []*nodes.Node
	for _, step := range steps {
		if step.Action != protocol.ActionPickup && step.Action != protocol.ActionDropoff {
			continue
		}
		if step.Node == "" {
			continue
		}
		node, err := r.GetNodeByDotName(step.Node)
		if err != nil || node == nil {
			continue
		}
		out = append(out, node)
	}
	return out
}

// admitPlan asks admission of every pickup and dropoff step of a resolved
// plan, through admitLane, and returns the first refusal. A step with no node,
// or a node that does not resolve, is skipped; a lane that resolves but cannot
// be read still returns admitLane's error.
func (d *Dispatcher) admitPlan(order *orders.Order, steps []resolvedStep, skip admissionSkips, reads nodeReads) (GateVerdict, error) {
	if reads == nil {
		reads = d.db
	}
	s := admissionSituation{order: order, skip: skip, reads: reads}
	for _, step := range steps {
		isSource := step.Action == protocol.ActionPickup
		if !isSource && step.Action != protocol.ActionDropoff {
			continue
		}
		if step.Node == "" {
			continue
		}
		node, err := reads.GetNodeByDotName(step.Node)
		if err != nil || node == nil {
			continue
		}
		v, err := d.admitLane(s, node, isSource)
		if err != nil || !v.Admitted() {
			return v, err
		}
	}
	return Admitted(), nil
}

// admit answers whether this move may happen now. It asks the source lane,
// then the destination, and returns the first refusal: for an engineer reading
// why an order waited, the first thing in the way is the useful answer. On one
// lane the questions run most decisive first: a foreign dig, then another
// order inside, then reachability. A node that is not a lane slot contributes
// nothing.
func (d *Dispatcher) admit(s admissionSituation) (GateVerdict, error) {
	if s.order == nil {
		// Not a refusal with a cause — a caller bug. There is no order to park
		// and no queue row to write a cause onto.
		return GateVerdict{}, fmt.Errorf("admission: no order in situation")
	}

	// Source first: a move that cannot pick has nothing to place.
	if v, err := d.admitLane(s, s.sourceNode, true); err != nil || !v.Admitted() {
		return v, err
	}
	return d.admitLane(s, s.destNode, false)
}

// sourceHolder is the lowest-numbered other order holding a pull's source
// hold on the lane (outbound, the gate's tag), 0 when none does. The pulls
// sourcing from a lane share it, and a store is kept out until the last has
// lifted its cart, as one pull's whole-lane hold kept it out before they
// shared; the burial guard keeps a store's slot choice off a cart still to be
// collected. The lowest id makes the named holder deterministic. It is one
// read, and its error is the caller's.
func sourceHolder(q reservations.Queryer, order *orders.Order, laneID int64) (int64, error) {
	rows, err := reservations.ActiveMouthRows(q, laneID)
	if err != nil {
		return 0, err
	}
	asker := digAskerFor(order)
	for _, r := range rows { // ordered by order id
		if r.Mode == reservations.ModeOutbound && r.ReservedBy == laneGateReservedBy && asker.ExcludedBy(r.OrderID) {
			return r.OrderID, nil
		}
	}
	return 0, nil
}

// lanesFrom is where admitLane asks a node's lane: the situation's read, or the
// store.
func (d *Dispatcher) lanesFrom(s admissionSituation) nodeReads {
	if s.reads != nil {
		return s.reads
	}
	return d.db
}

// admitLane answers one lane at one end of the move. isSource selects the
// reachability question, which only means anything at the pickup end. A
// skipped question is not asked and its read is not issued.
func (d *Dispatcher) admitLane(s admissionSituation, node *nodes.Node, isSource bool) (GateVerdict, error) {
	if node == nil {
		return Admitted(), nil // this move does not touch a lane here
	}

	// RESOLVED, NOT SKIPPED. lanesFor logs a lane-read failure and continues,
	// which means an unresolvable lane contributes no checks and the move is
	// admitted — the exact fail-open shape this type exists to make unreachable.
	// Admission resolves it itself and propagates.
	lane, err := d.lanesFrom(s).LaneOf(node)
	if err != nil {
		return GateVerdict{}, fmt.Errorf("admission: resolve lane for node %d: %w", node.ID, err)
	}
	if lane == nil {
		return Admitted(), nil // not a lane slot — nothing here to arbitrate
	}
	// No mode gates these questions: they are physical, and the occupancy row
	// and the dig lock are written on every lane whatever its mode. Mouth mode
	// sharing is AcquireLanesForOrder's. A lane with no group is still a lane.
	// PIN: TestAdmit_PhysicalChecksIgnoreTheEnforcementMode

	// 0. A caller whose create stops at the wait point is not entering the
	// lane: every question waits for the tail append. Before the dig arm, so a
	// dug lane does not park the order before its pre-lane work.
	// PIN: TestAdmit_GatedCallerIsAdmittedPastAForeignDig
	if s.skip.entryWhenGated {
		return Admitted(), nil
	}

	// 1. A foreign dig excludes everything; ownsDig admits the dig's own legs.
	// DigOwner, not IsLocked: IsLocked reads an unreadable row as held, and
	// this arm can return the error instead.
	// PIN: TestAdmit_ForeignDigRefusesAndOwnDigDoesNot
	digOwner, err := d.laneLock.DigOwner(lane.ID)
	if err != nil {
		return GateVerdict{}, fmt.Errorf("admission: dig owner for lane %d: %w", lane.ID, err)
	}
	if digOwner != 0 && !d.ownsDig(s.order.ID, digOwner) {
		// A dig row is an excavation's: an order's own source hold is the
		// shared outbound row (resolveOrderLaneHolds), which arm 1b reads.
		// PIN: TestAdmit_AForeignDigRowRefusesAsADigWhateverItsTag
		// PIN: TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin (names the holder)
		return RefusedHeldBy(CauseLaneDigActive, lane.Name, digOwner), nil
	}

	// 1b. A store waits while pulls are sourcing from the lane (sourceHolder).
	// PIN: TestAdmit_AStoreWaitsBehindAPullsSourceHold
	if !isSource {
		holder, err := sourceHolder(d.db.DB, s.order, lane.ID)
		if err != nil {
			return GateVerdict{}, fmt.Errorf("admission: source holds on lane %d: %w", lane.ID, err)
		}
		if holder != 0 {
			return RefusedHeldBy(CauseLaneHeldSource, lane.Name, holder), nil
		}
	}

	// 2. Another order is inside (its occupancy row). The asker's own row does
	// not refuse it.
	// PIN: TestAdmit_OccupantRefusesAndSelfDoesNot
	occupants, err := reservations.OccupantsOf(d.db.DB, lane.ID)
	if err != nil {
		return GateVerdict{}, fmt.Errorf("admission: occupants of lane %d: %w", lane.ID, err)
	}
	for _, occ := range occupants {
		if occ != s.order.ID {
			return RefusedInside(CauseLaneOccupied, lane.Name, occ), nil
		}
	}

	// 3. IS WHAT WE WANT ACTUALLY REACHABLE. Pickup end only.
	if !isSource || s.skip.reachability {
		return Admitted(), nil
	}
	target, _, err := d.pickupSlotNow(s.order, lane)
	switch {
	case errors.Is(err, ErrPickupNotInLane):
		// The bin is definitely elsewhere: a refusal with a cause, not an
		// error, which the evaluator would only log and skip.
		// PIN: TestAdmit_PickupElsewhereIsARefusalNotAnError
		return RefusedAt(CauseGatePickupElsewhere, lane.Name), nil
	case err != nil:
		return GateVerdict{}, fmt.Errorf("admission: pickup slot for order %d in lane %d: %w",
			s.order.ID, lane.ID, err)
	}
	blockers, err := findBuriedBlockers(d.db, target.ID)
	if err != nil {
		return GateVerdict{}, fmt.Errorf("admission: blockers in front of slot %d: %w", target.ID, err)
	}
	if len(blockers) > 0 {
		return RefusedAt(CauseLaneTargetBuried, lane.Name), nil
	}
	return Admitted(), nil
}
