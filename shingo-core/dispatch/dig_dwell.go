package dispatch

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The outbound dwell: a dig leg ships with no destination, waits in the
// shallowest slot of the lane it is digging, and Core chooses where the blocker
// goes at release and appends the tail. The shape, why the slot is empty by
// construction, and what choosing at release buys: docs/lanes.md, "The
// outbound dwell".

// ErrNoDwellSlot is a lane a dig cannot stand in: no enabled, non-synthetic
// slot to hold the blocker at while Core decides where it goes. Geometry, not
// congestion, and a sentinel for the reason ErrSlotNotInLane is: every other
// dwell failure is a read, which waits, and a lane will not grow a slot by
// waiting.
var ErrNoDwellSlot = errors.New("lane has no slot for a dig leg to dwell in")

// awaitsReleaseTimeDestination reports whether this order's destination is
// chosen at release rather than at planning: a compound child carrying no
// delivery node. One writer makes that population on purpose:
// writeCompoundChildren writes a delivery node for every step but an unbury,
// whose ToNode planUnbury leaves nil (a home clear's legs always name theirs,
// clearLeg). A destination-deferred leg must resolve to a lane with a slot to
// stand in, or it fails as a config fault (AdvanceCompoundOrder).
func awaitsReleaseTimeDestination(o *orders.Order) bool {
	return o != nil && o.ParentOrderID != nil && o.DeliveryNode == ""
}

// dwellsInItsLane reports whether the lane wait at waitIndex is a dwell, and
// the slot it stands at: the wait stands inside the lane it names (digDwellPlan
// puts it at the dug lane's shallowest slot), where an inbound wait stands at a
// mark outside its lane, often a fleet point with no node at all. It reads the
// wait, never what follows it, so it stays true once bindDwellTail has bound
// the tail ahead of an append the fleet may refuse, and goes false when an
// append moves the row past the wait. err is a read that did not answer.
// PIN: TestDwell_ARefusedAppendIsRetriedOnTheNextPass
func (d *Dispatcher) dwellsInItsLane(steps []resolvedStep, waitIndex int) (*nodes.Node, bool, error) {
	w, ok := waitAt(steps, waitIndex)
	if !ok || w.WaitKind != WaitKindLane || w.WaitLane == 0 {
		return nil, false, nil
	}
	at, err := d.db.GetNodeByDotName(w.Node)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && at == nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read lane wait %q: %w", w.Node, err)
	}
	return at, at.ParentID != nil && *at.ParentID == w.WaitLane, nil
}

// dwellSlotFor returns the slot a dig leg waits in: the shallowest enabled,
// non-synthetic slot of the lane being dug (ListLaneSlots orders by depth ASC).
// No emptiness check: the slot is empty by construction (docs/lanes.md, "The
// outbound dwell"), and a bin found there means something placed into a lane
// the dig holds exclusively.
func (d *Dispatcher) dwellSlotFor(lane *nodes.Node) (*nodes.Node, error) {
	slots, err := d.db.ListLaneSlots(lane.ID)
	if err != nil {
		return nil, fmt.Errorf("dwell slot for lane %s: %w", lane.Name, err)
	}
	for _, s := range slots {
		if s.Enabled && !s.IsSynthetic {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNoDwellSlot, lane.Name)
}

// digDwellPlan builds the unsealed waybill for a destination-deferred dig leg:
// pick the blocker up, come to the shallowest slot, wait for Core. It returns
// the lane target the valve ships against: the dug lane, with the dwell slot as
// its wait point. The create is unsealed whatever the lane's mark, because the
// tail does not exist yet. ok=false for every order that is not a
// destination-deferred leg.
func (d *Dispatcher) digDwellPlan(order *orders.Order, sourceNode *nodes.Node) ([]resolvedStep, laneGateTarget, bool, error) {
	if !awaitsReleaseTimeDestination(order) || sourceNode == nil {
		return nil, laneGateTarget{}, false, nil
	}
	lane, err := d.db.LaneOf(sourceNode)
	if err != nil {
		return nil, laneGateTarget{}, false, fmt.Errorf("dwell plan: resolve lane for %s: %w", sourceNode.Name, err)
	}
	if lane == nil {
		// A leg with no destination whose pickup is not in a lane is not a dig leg
		// at all — there is no corridor to dig and no slot to stand in. Same
		// sentinel as an empty lane so the caller's one geometry arm covers both.
		return nil, laneGateTarget{}, false, fmt.Errorf("%w: %s is not a lane slot", ErrNoDwellSlot, sourceNode.Name)
	}
	dwellSlot, err := d.dwellSlotFor(lane)
	if err != nil {
		return nil, laneGateTarget{}, false, err
	}
	plan := []resolvedStep{
		{Action: protocol.ActionPickup, Node: sourceNode.Name},
		{
			Action:   protocol.ActionWait,
			Node:     dwellSlot.Name,
			WaitKind: WaitKindLane,
			WaitLane: lane.ID,
		},
	}
	return plan, laneGateTarget{lane: lane, gatePoint: dwellSlot.Name}, true, nil
}

// releaseDwellingDigLeg is the release-time resolver: it chooses where a
// dwelling leg's blocker goes, binds it, and appends the tail. It asks the one
// parking walk (findShuffleSlots, through dwellDestination), walks its
// candidates until one's admission lets it go, and
// claims the chosen slot at once (bindChosenDestination). It chooses once: a
// leg that already has a destination goes straight to the append, since its
// own claim would otherwise exclude that destination on a retry. A refusal is
// a wait with a cause and the robot stays where it dwells; an error is a read
// or a write that did not answer.
// PIN: TestDwell_WalksPastASlotAdmissionRefuses
// PIN: TestDwell_ARefusedAppendIsRetriedOnTheNextPass
func (d *Dispatcher) releaseDwellingDigLeg(claim *waitClaim, lane *nodes.Node) (GateVerdict, int64, error) {
	// The caller's claim (waitClaim) read the row once; a leg no longer at a
	// lane wait under it is not owed.
	fresh := claim.order
	if !IsGateStaged(fresh) {
		d.dbg("dig dwell: leg %d is no longer awaiting a tail", fresh.ID)
		return GateVerdict{}, 0, ErrAppendNotOwed
	}

	dest, v, err := d.dwellDestination(fresh, lane)
	if err != nil || !v.Admitted() {
		return v, 0, err
	}

	// Hold B for the destination lane, here: a dwelling leg's second endpoint
	// is not known until now. A destination that is not a lane slot takes no
	// row.
	if err := d.TakeLaneOccupancy(fresh.ID, dest); err != nil {
		return GateVerdict{}, 0, err
	}
	if err := d.appendGateTail(claim, "dig dwell release"); err != nil {
		// The robot never got the tail, so it is still in the dug lane: drop only
		// the row this call took. Not when the append may have landed (the robot
		// may be driving to dest; the row declares it). The error goes up either way.
		// PIN: TestAppendRollback_DwellerKeepsItsSourceLaneRow
		if !appendMayHaveLanded(err) {
			d.releaseOccupancyForLaneOf(fresh.ID, dest)
		}
		return GateVerdict{}, 0, err
	}

	// Now it is leaving: the tail is on the waybill, so the dug lane's row
	// drops, and the next leg enters during the drive-out. No wake here: this
	// runs inside the pass, under the group's mutex; the caller wakes the lane
	// once out of it (evaluateGroupReleasesPass reports what it freed).
	if err := reservations.ReleaseOccupancyForLane(d.db.DB, fresh.ID, lane.ID); err != nil {
		// The append has landed and the robot is driving out, so this is a stale row
		// rather than a failed release: loud, and left to the floor, because
		// returning an error here would report a successful release as a failure and
		// the next pass would try to append a tail the fleet already has.
		log.Printf("dig dwell: leg %d was released out of lane %d but its occupancy row could not be "+
			"dropped: %v — the lane will read busy until the row is reaped", fresh.ID, lane.ID, err)
	}
	d.dbg("dig dwell: leg %d released from %s to %s", fresh.ID, lane.Name, dest.Name)
	return Admitted(), laneWaitAfterAppend(fresh), nil
}

// dwellDestination answers where this leg's blocker goes, binding the answer as
// it makes it. Returns the destination node, or a refusal that leaves the robot
// dwelling. Each candidate goes on its admission.
func (d *Dispatcher) dwellDestination(leg *orders.Order, lane *nodes.Node) (*nodes.Node, GateVerdict, error) {
	if leg.DeliveryNode != "" {
		// Already chosen on an earlier pass whose append failed — see the doc above
		// on why this must not re-choose.
		dest, err := d.db.GetNodeByDotName(leg.DeliveryNode)
		if err != nil || dest == nil {
			return nil, GateVerdict{}, fmt.Errorf("dwelling leg %d: destination %q no longer resolves: %v",
				leg.ID, leg.DeliveryNode, err)
		}
		return dest, Admitted(), nil
	}
	if lane.ParentID == nil {
		// Shuffle slots are a GROUP-scoped resource; a lane with no group has no
		// pool to draw from. Geometry, and it fails the leg rather than parking it
		// under a cause nothing can clear.
		return nil, GateVerdict{}, fmt.Errorf("%w: lane %s has no group", ErrNoShuffleSlot, lane.Name)
	}

	// Choosing means walking the candidates: findShuffleSlots is
	// deterministic, so a caller that takes one answer and gives up on a
	// refusal gets the same refusal on every pass. Each refusal excludes that
	// slot from the next ask. The destination faces admission as a sealed
	// leg's did at dispatch.
	// PIN: TestDwell_WalksPastASlotAdmissionRefuses
	var (
		excluded = map[int64]bool{}
		refused  GateVerdict
	)
	for {
		byRank := map[int64]bool{}
		asker := digAskerFor(leg)
		slots, err := findShuffleSlotsFor(d.db, lane.ID, *lane.ParentID, 1, asker, asker.OrderID, leg.ID, excluded, byRank)
		if err != nil {
			// RIGHT OF WAY ANSWERS FIRST, because it names an order and the other two
			// name a shortage. Asked before ErrNoShuffleSlot deliberately: this error
			// does not wrap that one, and if it ever does, this arm still has to run
			// first or the specific cause is swallowed by the general one.
			var held *DigParkingHeldError
			if errors.As(err, &held) {
				// The holder is a reshuffle or a dig row that is not an excavation's,
				// and they clear on different events (CauseDemandHoldsParking).
				if !held.HolderIsExcavation {
					return nil, RefusedAt(CauseDemandHoldsParking, held.Lane), nil
				}
				return nil, RefusedAt(CauseDigHoldsParking, held.Lane), nil
			}
			// Hold B's version of the same courtesy: name the lane whose robot has
			// to leave, rather than reporting a full group.
			var busy *LaneOccupiedParkingError
			if errors.As(err, &busy) {
				return nil, RefusedAt(CauseLaneOccupied, busy.Lane), nil
			}
			// The mouth's two, kept apart: a lane somebody owns names its
			// releaser; a lane nobody could read names the absence of an answer.
			var mouthHeld *LaneMouthHeldParkingError
			if errors.As(err, &mouthHeld) {
				return nil, RefusedAt(CauseLaneHeldTraffic, mouthHeld.Lane), nil
			}
			var unseen *MouthUnreadableError
			if errors.As(err, &unseen) {
				return nil, RefusedAt(CauseLaneHeldUnreadable, lane.Name), nil
			}
			if !errors.Is(err, ErrNoShuffleSlot) {
				return nil, GateVerdict{}, err
			}
			// Nothing left to offer. If admission turned candidates down along the
			// way, ITS cause is the true one and the more useful one: "every slot I
			// could reach is in a lane somebody else is digging" is a different
			// investigation from "the group is full", and they clear on different
			// events. Only an untouched pool reports no-shuffle-slot.
			if refused.Cause() != "" {
				return nil, refused, nil
			}
			return nil, RefusedAt(CauseNoShuffleSlot, lane.Name), nil
		}
		dest := slots[0]

		v, aErr := d.admit(admissionSituation{order: leg, destNode: dest})
		if aErr != nil {
			return nil, GateVerdict{}, aErr
		}
		if v.Admitted() {
			bound, bv, bErr := d.bindChosenDestination(leg, lane, dest, byRank[dest.ID])
			if !errors.Is(bErr, ErrSlotContended) {
				return bound, bv, bErr
			}
			// LOST IN A TRUE RACE: another order claimed the slot between this
			// walk's read and this claim. That slot is taken, not the pool, so it
			// is excluded and the walk goes on in this same pass. Only an exhausted
			// pool reports no-shuffle-slot.
			excluded[dest.ID] = true
			d.dbg("dig dwell: leg %d lost %s between choosing it and claiming it (%v) — walking on",
				leg.ID, dest.Name, bErr)
			continue
		}
		refused = v
		excluded[dest.ID] = true
		d.dbg("dig dwell: leg %d cannot place at %s (%s) — asking for another candidate",
			leg.ID, dest.Name, v.Cause())
	}
}

// bindChosenDestination is the second half of the choice: claim the slot, write it
// onto the leg, and hand it back. Split out so the candidate walk above reads as a
// walk rather than as a walk with a commit buried in it.
//
// takeByRank is the walk's word that dest is a stranger's promise the leg's
// demand outranks: its claim takes it explicitly (takeSlotByRank). Any other
// slot that turns out held at the claim is a race the walk lost, and walks on.
func (d *Dispatcher) bindChosenDestination(leg *orders.Order, lane, dest *nodes.Node, takeByRank bool) (*nodes.Node, GateVerdict, error) {

	// No bin returns to a dug lane: an assertion, not a filter (the filter
	// is shuffleSlotsFrom's skip of the dug lane). A blocker put back re-buries
	// the bin the dig uncovers, so this is a hard error, owner-blind.
	// PIN: TestNoReturnToADugLane_TheAssertionFires
	if dest.ID == lane.ID || (dest.ParentID != nil && *dest.ParentID == lane.ID) {
		return nil, GateVerdict{}, fmt.Errorf(
			"leg %d: refusing to place blocker at %s, which is inside %s — the lane this dig is "+
				"emptying. No bin ever returns to a dug lane (§R.76): a blocker is what stands between "+
				"the mouth and the target bin, so putting it back undoes the dig and re-buries the bin "+
				"this excavation was raised to uncover. Whatever chose this destination is the defect",
			leg.ID, dest.Name, lane.Name)
	}

	// Claim at the moment of choice (claimStoreSlot, reserve-only, exclusive
	// per node, owner-idempotent): two dwellers released under different
	// mutexes must not take one slot. The loser gets ErrSlotContended and walks
	// on to the next candidate in the same pass.
	// PIN: TestDwell_ClaimsItsSlotAtTheMomentItChoosesIt
	if d.dwellChoiceHook != nil {
		d.dwellChoiceHook(leg.ID, dest)
	}
	if err := claimStoreSlot(d.db, leg, dest); err != nil {
		// A SLOT THE WALK OFFERED BY RANK IS TAKEN, explicitly (takeSlotByRank).
		// Otherwise ErrSlotContended goes back to the walk, which excludes this
		// slot and carries on, and anything else is a read or write that did not
		// answer.
		if !takeByRank || !errors.Is(err, ErrSlotContended) || !d.takeSlotByRank(leg, dest) {
			return nil, GateVerdict{}, fmt.Errorf("dig dwell: leg %d claim %s: %w", leg.ID, dest.Name, err)
		}
	}
	// THE PENCIL MOVES WITH THE LEG. The leg pencilled a parking slot at its
	// dig's birth; the walk offers that slot to the leg as its own, or a better
	// free one first. Whatever it bound, any other pending slot it holds is a
	// pencil it did not use, and is given back now so no chooser passes it by.
	// +1 DELETE per leg release.
	if err := reservations.ReleaseOtherPendingSlots(d.db.DB, leg.ID, dest.ID); err != nil {
		log.Printf("dig dwell: leg %d bound %s but could not release its other pencilled parking: %v",
			leg.ID, dest.Name, err)
	}
	if err := bindDwellTail(d.db, leg, dest); err != nil {
		return nil, GateVerdict{}, err
	}
	return dest, Admitted(), nil
}

// bindDwellTail writes the chosen destination onto the leg: the dropoff step
// the append is about to emit, the open lift's set-down at that step (the
// blocker was lifted with no drop yet), and the delivery_node column. They
// are three copies of one fact, written in one transaction (storePlan): a
// write that fails leaves the leg unbound, and the next pass, which reads the
// column (dwellDestination), chooses from the start and binds one drop. A leg
// that ended, or whose plan or wait moved, since the pass read it is refused
// and nothing is written. The plan ends at the dwell wait, so the appended
// step is the first actionable one after it, which is what splitSegment hands
// the fleet. No splice runs: the drop is in the slot the walk claimed.
// PIN: TestDwell_ABindThatFailsHalfwayLeavesOneDrop
// PIN: TestDwell_AnEndedLegsTailIsNotBound
func bindDwellTail(db *store.DB, leg *orders.Order, dest *nodes.Node) error {
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(leg.StepsJSON), &steps); err != nil {
		return fmt.Errorf("dwelling leg %d: parse plan before binding its tail: %w", leg.ID, err)
	}
	steps = append(steps, resolvedStep{Action: protocol.ActionDropoff, Node: dest.Name})
	drop := len(steps) - 1
	if err := storePlan(db, leg, steps, planWrite{delivery: &dest.Name, bins: orders.BinRows{OpenDropAt: &drop}}); err != nil {
		return fmt.Errorf("dwelling leg %d: bind its tail at %s: %w", leg.ID, dest.Name, err)
	}
	log.Printf("dig dwell: leg %d bound at release to %s", leg.ID, dest.Name)
	return nil
}

// EvaluateDwellersSharingGroupWith re-asks every dweller whose group contains
// nodeID: the group's pass (EvaluateGroupReleases). A dweller waits for a slot
// anywhere in its group, and its own lane is the one that will not clear, so
// the bin, terminal and dig-lock-release events that free a sibling slot call
// this one function.
func (d *Dispatcher) EvaluateDwellersSharingGroupWith(nodeID int64) {
	d.EvaluateGroupReleases(d.groupOfNode(nodeID))
}

// DwellerLanesSharingGroupWith returns the lanes holding a dweller in the same
// group as nodeID: the widened trigger set. The floor is the backstop, so an
// incomplete trigger set is slow rather than wrong.
func (d *Dispatcher) DwellerLanesSharingGroupWith(nodeID int64) []int64 {
	groupID := d.groupOfNode(nodeID)
	if groupID == 0 {
		return nil
	}
	candidates, err := d.db.ActiveGateCandidates()
	if err != nil {
		log.Printf("dig dwell: list gate candidates while widening the trigger for node %d: %v", nodeID, err)
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	for _, c := range candidates {
		_, w, ok := waitingAtLane(c)
		if !ok || seen[w.WaitLane] {
			continue
		}
		// Every dweller, inbound as well as outbound: an inbound dweller's
		// answer changes when a sibling lane frees. Re-asking admits nobody new;
		// every refusal still applies.
		lane, lErr := d.db.GetNode(w.WaitLane)
		if lErr != nil || lane == nil || lane.ParentID == nil || *lane.ParentID != groupID {
			continue
		}
		seen[w.WaitLane] = true
		out = append(out, w.WaitLane)
	}
	return out
}

// groupOfNode resolves the group a node's shuffle pool is drawn from: the lane's
// parent for a lane slot, the node's own parent for a direct child of the group.
//
// It is the same walk findShuffleSlots' two passes make from the other side —
// pass 1 over the group's direct children, pass 2 over its lanes — so a node this
// returns a group for is a node whose freeing can change a dweller's answer.
func (d *Dispatcher) groupOfNode(nodeID int64) int64 {
	if nodeID == 0 {
		return 0
	}
	node, err := d.db.GetNode(nodeID)
	if err != nil || node == nil {
		return 0
	}
	_, group := d.gateKeysOf(node)
	return group
}

// releaseOccupancyForLaneOf drops one order's occupancy on the lane containing
// node, without re-evaluating it.
//
// The re-evaluating form (releaseOccupancyOnExit) is for a robot that has LEFT a
// corridor, where waking whoever queued behind it is the point. This one is a
// rollback of a row taken moments ago for an entry that did not happen: nobody
// was ever refused because of it, so there is nobody to wake.
func (d *Dispatcher) releaseOccupancyForLaneOf(orderID int64, node *nodes.Node) {
	if node == nil {
		return
	}
	lane, err := d.db.LaneOf(node)
	if err != nil || lane == nil {
		return
	}
	if err := reservations.ReleaseOccupancyForLane(d.db.DB, orderID, lane.ID); err != nil {
		log.Printf("dig dwell: roll back occupancy for order %d on lane %d: %v", orderID, lane.ID, err)
	}
}

// takeSlotByRank takes dest for leg when a stranger holds it by a pending
// reservation and the leg's demand outranks that holder (store.TakeSlotByRank:
// the rank re-checked under lock, the holder's row deleted, its wait written
// naming the dig's demand, the slot reserved for the leg, one transaction). The
// walk offers such a slot only to a dig that outranks its holder
// (shuffleSlotsFrom); a slot that went to anyone else meanwhile is declined and
// the walk goes on. Reports whether the slot is now the leg's.
func (d *Dispatcher) takeSlotByRank(leg *orders.Order, dest *nodes.Node) bool {
	named := leg.ID
	if leg.ParentOrderID != nil {
		named = *leg.ParentOrderID
	}
	note := store.HolderNote{
		Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: named}),
		Code:   protocol.QueueWaitingForSlot,
		Cause:  string(CauseSlotTaken),
		Actor:  "dispatcher",
	}
	holder, err := d.db.TakeSlotByRank(dest.ID, leg.ID, named, note)
	if err != nil {
		if !errors.Is(err, store.ErrNoSlotTake) {
			log.Printf("dig dwell: leg %d could not take %s by rank: %v", leg.ID, dest.Name, err)
		}
		return false
	}
	log.Printf("dig dwell: leg %d (dig %d) took %s from order %d — the dig's demand outranks the "+
		"holder's promise; order %d is told and re-resolves its destination",
		leg.ID, named, dest.Name, holder, holder)
	return true
}
