package dispatch

import (
	"log"

	"shingo/protocol"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// digHandoffReservedBy tags the mouth row a finished dig hands to the order
// collecting its bin, so a reader looking at a lane's holders can tell an
// ordinary outbound hold from one that came out of an excavation.
const digHandoffReservedBy = reservations.ByDigHandoff

// Flip 2: a dug lane's dig claim drops when the last blocker leaves the lane,
// not when the compound terminates, and a corridor that exposed a bin is
// handed to the order coming for it (docs/lanes.md, "When the dig's lane claim
// drops"). The dig still needs the lane while any open leg has a bin still in
// it or is dwelling in it holding one: a dweller's bin is off the floor and its
// robot is not. Every read here fails towards keeping the claim, except
// handOffDugLane's: a lane held a pass too long costs a wait, one released
// early sends an order into a working excavation.
// PIN: TestFlip2_TheDigKeepsItsLaneWhileALegDwellsInIt

// maybeReleaseDigOnLastBlockerOut releases laneID's dig claim if the dig holding
// it has nothing left to do in that lane.
//
// Called from the two places a robot actually leaves a lane: the ordinary exit
// (a bin entering transit, for a leg that drives straight out) and the dwell's
// release (the tail append, which is when a dweller starts driving). Both are
// outside the lane's evaluator mutex — waking a lane from inside it is a
// self-deadlock, which is why the dwell path defers this to after its pass.
func (d *Dispatcher) maybeReleaseDigOnLastBlockerOut(laneID int64) {
	if d.laneLock == nil || laneID == 0 {
		return
	}
	digOwner, err := d.laneLock.DigOwner(laneID)
	if err != nil {
		return // the row could not be read: keep whatever is there
	}
	if digOwner == 0 {
		// NO DIG — but there may be a converted handoff row that nothing else
		// will ever look at again. This is the only walk that visits a lane on
		// an ordinary exit event, so it is the only place that can notice.
		d.maybeReleaseStrandedHandoff(laneID)
		return
	}
	children, err := d.db.ListChildOrders(digOwner)
	if err != nil {
		log.Printf("dig lock: could not list compound %d's legs while deciding whether lane %d is "+
			"finished with (%v) — keeping the claim", digOwner, laneID, err)
		return
	}
	open, _ := compoundGenerations(children)

	// The holder is in the population: a demand that resolves onto a bin holds
	// its lane, often with no legs at all, so its own row asks the two questions
	// a leg's does (its bin still in the lane, or dwelling in it). Unreadable
	// keeps the lane. PIN: TestSelfHandoff_ADispatchedHolderWithItsBinStillInTheLaneKeepsIt
	holder, hErr := d.db.GetOrder(digOwner)
	if hErr != nil {
		log.Printf("dig lock: could not read lane %d's holder %d while deciding whether it is finished "+
			"with (%v) — keeping the claim", laneID, digOwner, hErr)
		return
	}
	population := open
	if holder != nil && !protocol.IsTerminal(holder.Status) {
		population = append([]*orders.Order{holder}, open...)
	}
	for _, leg := range population {
		if protocol.IsTerminal(leg.Status) {
			continue
		}
		needs, why := d.legStillNeedsLane(leg, laneID)
		if !needs && holder != nil && leg.ID == holder.ID {
			// The holder gets the second question too — see holderStillOwesTheLane.
			needs, why = d.holderStillOwesTheLane(leg, laneID)
		}
		if needs {
			d.dbg("dig lock: order %d keeps lane %d — %d %s", digOwner, laneID, leg.ID, why)
			return
		}
	}

	// Nothing of this dig's own work is in the lane: a corridor that uncovered a
	// bin changes hands here, else it opens. An unreadable parent keeps the lane;
	// the compound's teardown (unlockLaneForCompound) is the backstop.
	if holder == nil {
		log.Printf("dig lock: lane %d is held by order %d, which does not exist — releasing", laneID, digOwner)
		d.laneLock.Unlock(laneID, digOwner)
		d.EvaluateLaneReleases(laneID)
		return
	}
	parent := holder
	if d.handOffDugLane(parent, laneID) {
		return // the corridor now belongs to the order collecting the bin
	}

	// Release and wake: a corridor that just became enterable is exactly the
	// condition a parked order or a dwelling robot is waiting on, and the release
	// is the last thing that happens — every event that could have re-asked has
	// already fired while it was held.
	d.laneLock.Unlock(laneID, digOwner)
	log.Printf("dig lock: compound %d released lane %d — its last blocker is out of the lane, and what "+
		"remains is transport", digOwner, laneID)
	d.EvaluateLaneReleases(laneID)
	d.RedriveHeldCompoundLegs(laneID)
	// AND THE DWELLERS IN THE REST OF THE GROUP, because this release is THEIR
	// releaser. A leg parked under `dig-holds-parking` is standing in a different
	// lane naming THIS one, so evaluating only the lane that just freed re-asks
	// everyone except the population the cause was invented for.
	d.EvaluateDwellersSharingGroupWith(laneID)
}

// maybeReleaseStrandedHandoff is the releaser of a converted dighandoff row.
// handOffDugLane converts the dig row to the holder's outbound row, which takes
// it out of the dig walk (DigOwner reads mode='dig'); its other releasers are
// the owner's block progress at a node in this lane (releaseOrderLaneFor) and
// its terminalization, so an owner that re-resolved elsewhere, or collected
// and left, would hold the corridor for life:
//
//	RESHUFFLING           the dig is still finishing and the demand has not been
//	                      handed back to the scanner. KEEP.
//	A BIN OF ITS OWN      legStillNeedsLane: it is coming for something still in
//	  STILL IN THE LANE   here, or dwelling in it. KEEP.
//	STILL OWES THIS       holderStillOwesTheLane: its bin is in the gripper and
//	  LANE A DROP         its destination is in this corridor. KEEP.
//	PRE-DISPATCH WITH     it has not re-resolved and has not chosen: a naked
//	  NO CLAIM ANYWHERE   target holds no claim by definition. KEEP.
//	FAULTED               post-dispatch by construction, its bin out of the lane.
//	                      RELEASE (asked here, not in swapLegCommittedToFleet).
//	ANYTHING ELSE         re-resolved onto a bin elsewhere, or collected and no
//	                      longer coming for what this corridor held. RELEASE.
//
// No step list is read: later visits are the lane's own state. Every read
// fails closed. PIN: TestStrandedHandoff_ACollectedOwnerReleases
func (d *Dispatcher) maybeReleaseStrandedHandoff(laneID int64) {
	rows, err := reservations.ActiveMouthRows(d.db.DB, laneID)
	if err != nil {
		return
	}
	for _, h := range rows {
		if h.ReservedBy != digHandoffReservedBy {
			continue
		}
		holder, hErr := d.db.GetOrder(h.OrderID)
		if hErr != nil {
			// Fail closed for the row, not the lane: keep this row, walk the rest.
			continue
		}
		if holder == nil {
			d.releaseStrandedHandoff(laneID, h.OrderID, "its owner no longer exists")
			continue
		}
		if holder.Status == StatusReshuffling {
			continue // the gap the row exists for: the dig is still finishing
		}
		if needs, _ := d.legStillNeedsLane(holder, laneID); needs {
			continue // a bin of its own is still in here, or it is dwelling in it
		}
		// The second question (holderStillOwesTheLane): legStillNeedsLane is blind
		// to a holder driving in to drop, its bin in the gripper, which would read as
		// collected and open the lane just before its own drop.
		// PIN: TestStrandedHandoff_AnOwnerStillOwingThisLaneADropKeepsIt
		if owes, _ := d.holderStillOwesTheLane(holder, laneID); owes {
			continue // its bin is in the gripper and its destination is in here
		}
		claimed, cErr := d.db.ListBinsByClaim(h.OrderID)
		if cErr != nil {
			continue // unreadable claims keep THIS row; the rest of the lane is still walked
		}
		// Faulted is released here, not in swapLegCommittedToFleet: post-dispatch by
		// construction, its bin out of this lane; the shared predicate rules it
		// not-committed for its other reader.
		// PIN: TestStrandedHandoff_AFaultedOwnerReleases
		if len(claimed) == 0 && !swapLegCommittedToFleet(holder) && holder.Status != StatusFaulted {
			continue // pre-dispatch and undecided: it has not chosen yet
		}
		d.releaseStrandedHandoff(laneID, h.OrderID, strandedWhy(holder))
	}
}

// strandedWhy names which stranded shape this is, so the log says what happened
// rather than that something did.
//
// THREE SENTENCES, NOT TWO, and `staged` is why the middle one is worded the way
// it is. swapLegCommittedToFleet is true of a holder parked at a mark holding its
// bin as well as of one halfway across the plant, and telling a reader that a
// staged order "drove off" sends him looking for a robot that is standing still.
// What is true of the whole committed set is that the bin is out of this corridor
// and nothing is coming back for what the row was protecting.
func strandedWhy(holder *orders.Order) string {
	switch {
	case holder.Status == StatusFaulted:
		return "its owner is FAULTED — post-dispatch by construction, and past the claim walk, so " +
			"its bin is already out of this corridor. What jams an aisle here is the robot, not " +
			"this row (gate 3's rule, asked a second time)"
	case swapLegCommittedToFleet(holder):
		return "its owner has already collected: the fleet has the order and the bin is out of this " +
			"corridor, so nothing is coming for what it was protecting (gate 3's rule, asked a " +
			"second time)"
	default:
		return "its owner went back through the scanner and resolved onto a bin somewhere else"
	}
}

// releaseStrandedHandoff drops one stranded handoff row and wakes the lane, the
// same three wakes the ordinary release arm performs.
func (d *Dispatcher) releaseStrandedHandoff(laneID, owner int64, why string) {
	if err := reservations.ReleaseLaneHandoff(d.db.DB, owner, laneID); err != nil {
		log.Printf("dig lock: could not release order %d's stranded handoff row on lane %d: %v",
			owner, laneID, err)
		return
	}
	log.Printf("dig lock: released order %d's stranded handoff hold on lane %d — %s",
		owner, laneID, why)
	d.EvaluateLaneReleases(laneID)
	d.RedriveHeldCompoundLegs(laneID)
	d.EvaluateDwellersSharingGroupWith(laneID)
}

// handOffDugLane keeps the corridor a demand just excavated as that demand's
// own outbound hold, and reports whether it did; false means the lane is the
// caller's to release (the fetch was one of the demand's own legs). It
// protects the naked-target window: the excavation ends with the demand's bin
// at an open mouth and the demand not yet dispatched, beside the cheapest
// shuffle slots in the group. Its doubt falls towards releasing, the opposite
// of the rest of this file: a missed handoff costs an exposure window, a wrong
// hold costs the lane.
// PIN: TestSelfHandoff_ACoordinatedDemandKeepsItsOwnCorridorAsOutbound
func (d *Dispatcher) handOffDugLane(parent *orders.Order, laneID int64) bool {
	if parent == nil {
		return false
	}

	// Gate 2, the self-handoff: a re-parented coordinated demand is its own
	// collector. Outbound excludes a drop into the lane and shares with other
	// outbound holders, and the demand's own dispatch finds its own row
	// (idempotent). A plain retrieve's fetch is one of its own legs: nothing to
	// protect. Whether the holder still owes the lane is gate 3.
	if !IsCoordinated(parent) {
		return false // its fetch was one of its own legs; nothing is left standing
	}

	// Gate 3, the holder has already collected: its bin is on a robot, so a
	// converted row would shut the corridor to every inbound comer for the whole
	// transport, and for good when the holder waits on a partner that must drop
	// here. legStillNeedsLane cannot tell this from a naked target; dispatch state
	// can (swapLegCommittedToFleet, plus faulted, decided here).
	// PIN: TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting
	if swapLegCommittedToFleet(parent) || parent.Status == StatusFaulted {
		log.Printf("dig lock: demand %d has already collected from lane %d (status %s) — releasing the "+
			"corridor rather than converting its dig row. Nothing is standing at the mouth to protect, "+
			"and a hold taken here would outlast the demand's own visit",
			parent.ID, laneID, parent.Status)
		return false
	}

	// Gate 4: a demand not yet sent holds nothing, since a wait keeps soft holds
	// only; its soft hold on the uncovered bin, which both burial guards read
	// (helpers.ComingForBinSQL), protects it. What still converts is a gate-staged
	// picker gate 3 has not released: a robot at the mark, sent, not yet in the
	// committed set.
	if !IsGateStaged(parent) {
		log.Printf("dig lock: demand %d has not been sent (status %s) — releasing lane %d rather than "+
			"converting its dig row. Its soft hold on the bin it dug for keeps stores and shuffles out "+
			"of the slots in front of it, and it takes the lane in its own hand when it dispatches",
			parent.ID, parent.Status, laneID)
		return false
	}

	outcome, hErr := reservations.HandOffLaneToPicker(
		d.db.DB, laneID, parent.ID, parent.ID, digHandoffReservedBy)
	if hErr != nil {
		log.Printf("dig lock: could not convert dig %d's own claim on lane %d to its outbound "+
			"hold (%v) — leaving the claim in place; the compound's own teardown releases it",
			parent.ID, laneID, hErr)
		return true // the row may or may not have moved: do not release on top of a failed write
	}

	// Past this point the lane is not the caller's to release: all three outcomes
	// report true, since a false here was read as permission and the caller's
	// mode-blind release deleted a row a concurrent pass had just made
	// (reservations.HandOff).
	// PIN: TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated
	switch outcome {
	case reservations.HandOffConverted:
		log.Printf("dig lock: demand %d finished its own excavation of lane %d and kept the corridor "+
			"as an OUTBOUND hold. Nothing may drop into it until the demand has its bin, and the "+
			"hold ends with the demand however it ends", parent.ID, laneID)
	case reservations.HandOffNoDigRow:
		log.Printf("dig lock: lane %d had no dig row left for demand %d when the handoff ran — a "+
			"concurrent pass already converted or released it, under the same lane lock. Standing "+
			"down: releasing on top of that would delete whatever it just put there", laneID, parent.ID)
	case reservations.HandOffPickerNotCollector:
		log.Printf("dig lock: demand %d holds lane %d INBOUND, so it is dropping into the lane rather "+
			"than collecting from it and the corridor is not its hold to take. The dig row is gone; "+
			"its own inbound row stays", parent.ID, laneID)
	}
	return true
}

// holderStillOwesTheLane is the holder's half of the question legStillNeedsLane
// asks for retrieves: an order that dug a lane open to drop into it carries
// its bin in the gripper, so no bin of its is in the lane, and it needs the
// corridor most (a staged store appended into its destination lane as its
// chapter closes). Asked only of the holder. It reads lane state, not the
// route: an in-lane move names the lane in DeliveryNode, a relay parks its bin
// in the lane, a pick-only visit ends at the lift, and the one shape that
// would need the route (pick, leave, come back) is refused at plan time
// (LaneRevisitError). Fails closed.
// PIN: TestSelfHandoff_AHolderMovingWithinTheLaneKeepsIt
func (d *Dispatcher) holderStillOwesTheLane(holder *orders.Order, laneID int64) (bool, string) {
	if holder.DeliveryNode == "" {
		return false, ""
	}
	dest, err := d.db.GetNodeByDotName(holder.DeliveryNode)
	if err != nil {
		return true, "has a destination that could not be resolved"
	}
	if dest == nil {
		return false, ""
	}
	lane, err := d.db.LaneOf(dest)
	if err != nil {
		return true, "has a destination whose lane could not be resolved"
	}
	if lane != nil && lane.ID == laneID {
		return true, "still owes this lane a drop — its bin is in the gripper, not in the corridor"
	}
	return false, ""
}

// legStillNeedsLane reports whether one open leg (or a holding demand) still
// has business inside laneID, and which reason, for the log:
//
//	the leg's BIN is still in the lane — it has not been lifted yet, so the leg
//	has not done its work at all. Covers a pending leg, a dispatched one still
//	driving in, and the retrieve tail whose target is sitting there waiting to be
//	picked.
//
//	the leg is DWELLING in the lane — it has lifted, so its bin is nowhere on the
//	floor, and its robot is standing in the corridor holding it while Core chooses
//	a destination.
//
// A bin that cannot be read counts as still needing the lane. A demand may
// carry several carts, so the claim is the key, with the order's own rows
// beside it for the stretches between holds.
// PIN: TestDwell_HoldsItsLaneUntilItDrivesOut
func (d *Dispatcher) legStillNeedsLane(leg *orders.Order, laneID int64) (bool, string) {
	if d.holdsOccupancyThroughDwell(leg.ID, laneID) {
		return true, "is dwelling in it, holding a blocker that has not left"
	}
	claimed, err := d.db.ListBinsByClaim(leg.ID)
	if err != nil {
		return true, "holds bins whose positions could not be read"
	}
	if len(leg.Carts) > 0 {
		// Its carts name what it carries between holds, when its claims are
		// released (a hold is taken and released around each movement), so both
		// are consulted. Fail closed on a read that does not answer.
		carts, cErr := d.db.CartsOfOrder(leg.ID)
		if cErr != nil {
			return true, "carries a bin whose position could not be read"
		}
		claimed = append(claimed, carts...)
	}
	for _, bin := range claimed {
		if bin == nil || bin.NodeID == nil {
			continue // in transit and not dwelling: the robot is driving out
		}
		lane, lErr := d.db.LaneForNode(*bin.NodeID)
		if lErr != nil {
			return true, "carries a bin whose lane could not be resolved"
		}
		if lane != nil && lane.ID == laneID {
			return true, "has a bin still sitting in it"
		}
	}
	return false, ""
}

// swapLegCommittedToFleet reports whether an order has committed to the fleet:
// it holds a vendor order and is en route or done, or Core holds an open ask
// for it. It reads dispatch state, not a live claim, which can drop while the
// order is still doing its part. The acquiring and failure states, and
// `reshuffling` (mid-dig: no vendor order, not en route), read not-committed.
// Its callers are gate 3 and the stranded-handoff walk, where not-committed
// keeps the corridor, so a status moved into or out of the committed set is a
// lane-lock change; `faulted` is decided at those callers. The swapLeg prefix
// is the name it kept from its first caller.
// PIN: TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately
func swapLegCommittedToFleet(sib *orders.Order) bool {
	if sib.AskOpen() {
		return true
	}
	switch sib.Status {
	case StatusDispatched, StatusInTransit, StatusStaged, StatusDelivered, StatusConfirmed:
		return true
	case StatusReshuffling:
		// Mid-dig: no vendor order, not en route.
		return false
	default:
		return false
	}
}
