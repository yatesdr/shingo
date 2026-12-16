package dispatch

import (
	"log"

	"shingo/protocol"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// A dug lane's dig row is its order's from the dig's first move until that
// order's bin has left the lane (docs/lanes.md, "When the dig's lane claim
// drops"). It drops when no open leg has a bin still in the lane or dwells in
// it holding one (a dweller's bin is off the floor and its robot is not), and
// the holder owes the lane no drop and is coming for no bin in it. Every read
// here fails towards keeping the row: a lane held a pass too long costs a wait,
// one released early sends an order into a working excavation or re-buries the
// bin it uncovered.
// PIN: TestFlip2_TheDigKeepsItsLaneWhileALegDwellsInIt
// PIN: TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin

// maybeReleaseDigOnLastBlockerOut releases laneID's dig row if the order holding
// it has nothing left in that lane, and wakes what the release frees.
//
// Called where a robot leaves the lane (a bin entering transit; a dweller's
// drive-out, afterDwellerOut), where a dig's chapter closes or a staged
// parent's leg fails (compound.go), and from the floor's sweep over dig rows
// (sweepDigRows), which catches an order that resolved elsewhere. Each should
// run outside the group's gate lock (laneGateSerializer), which the wake
// takes: the dwell path defers this to after its pass, and under the lockcheck
// build a gate lock taken under itself fails the docker suites.
// PIN: TestOwnDigClose_NoDoorHoldsTheGateLock (the chapter close's doors)
func (d *Dispatcher) maybeReleaseDigOnLastBlockerOut(laneID int64) {
	if d.laneLock == nil || laneID == 0 {
		return
	}
	digOwner, err := d.laneLock.DigOwner(laneID)
	if err != nil {
		return // the row could not be read: keep whatever is there
	}
	if digOwner == 0 {
		return
	}
	keeps, holder, ok := d.ownerStillWorksLane(digOwner, laneID, "dig lock")
	if !ok {
		return
	}
	if keeps {
		if holder != nil && holder.AwaitingFleet() {
			d.showDugLaneHeld(holder, laneID)
		}
		return
	}

	// Nothing of this dig's own work and no bin its order is coming for is in
	// the lane. An unreadable parent keeps the lane; the compound's teardown
	// (unlockLaneForCompound) is the backstop.
	if holder == nil {
		log.Printf("dig lock: lane %d is held by order %d, which does not exist — releasing", laneID, digOwner)
		d.laneLock.Unlock(laneID, digOwner)
		d.EvaluateLaneReleases(laneID)
		return
	}

	// Release and wake: a corridor that just became enterable is exactly the
	// condition a parked order or a dwelling robot is waiting on, and the release
	// is the last thing that happens — every event that could have re-asked has
	// already fired while it was held.
	d.laneLock.Unlock(laneID, digOwner)
	log.Printf("dig lock: order %d released lane %d — no bin it claims, carries or is coming for, and no "+
		"bin an open leg of it claims or carries, is in the lane; none of them dwells in it, and it owes "+
		"the lane no drop", digOwner, laneID)
	d.EvaluateLaneReleases(laneID)
	d.RedriveHeldCompoundLegs(laneID)
	// AND THE DWELLERS IN THE REST OF THE GROUP, because this release is THEIR
	// releaser. A leg parked under `dig-holds-parking` is standing in a different
	// lane naming THIS one, so evaluating only the lane that just freed re-asks
	// everyone except the population the cause was invented for.
	d.EvaluateDwellersSharingGroupWith(laneID)
}

// ownerStillWorksLane asks whether the order holding a mouth row on laneID, or
// an open leg of it, still has business in that lane: the holder is in the
// population, since a demand that resolves onto a bin holds its lane, often
// with no legs at all, so its own row asks the two questions a leg's does (its
// bin still in the lane, or dwelling in it), and as the holder two more (a drop
// it still owes the lane, a bin it is coming for there). holder is nil when the
// row's order does not exist. ok=false when a read failed: the caller keeps the
// row. Logged under who, the caller's name for the row.
// PIN: TestSelfHandoff_ADispatchedHolderWithItsBinStillInTheLaneKeepsIt
// PIN: TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor
func (d *Dispatcher) ownerStillWorksLane(owner, laneID int64, who string) (keeps bool, holder *orders.Order, ok bool) {
	children, err := d.db.ListChildOrders(owner)
	if err != nil {
		log.Printf("%s: could not list order %d's legs while deciding whether lane %d is "+
			"finished with (%v) — keeping the claim", who, owner, laneID, err)
		return true, nil, false
	}
	open, _ := compoundGenerations(children)
	holder, hErr := d.db.GetOrder(owner)
	if hErr != nil {
		log.Printf("%s: could not read lane %d's holder %d while deciding whether it is finished "+
			"with (%v) — keeping the claim", who, laneID, owner, hErr)
		return true, nil, false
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
			// The holder gets two more questions: a drop it still owes the lane
			// (holderStillOwesTheLane), and a bin it is coming for here, which
			// a plan holds by its soft hold alone (holderComingForABinIn).
			if needs, why = d.holderStillOwesTheLane(leg, laneID); !needs {
				needs, why = d.holderComingForABinIn(leg, laneID)
			}
		}
		if needs {
			d.dbg("%s: order %d keeps lane %d — %d %s", who, owner, laneID, leg.ID, why)
			return true, holder, true
		}
	}
	return false, holder, true
}

// holderStillOwesTheLane is the holder's half of the question legStillNeedsLane
// asks for retrieves: an order that dug a lane open to drop into it carries
// its bin in the gripper, so no bin of its is in the lane, and it needs the
// corridor most. Asked only of the holder. It reads the plan (owedDrops): a
// drop into this lane among the steps after its wait, interior or last. A
// pickup is the bin's position, which legStillNeedsLane reads. Fails closed.
// PIN: TestSelfHandoff_ARelayHolderKeepsItsDugLaneUntilItsDrop
// PIN: TestSelfHandoff_AHolderMovingWithinTheLaneKeepsIt
func (d *Dispatcher) holderStillOwesTheLane(holder *orders.Order, laneID int64) (bool, string) {
	for _, name := range owedDrops(holder) {
		dest, err := d.db.GetNodeByDotName(name)
		if err != nil {
			return true, "has a drop whose node could not be resolved"
		}
		if dest == nil {
			continue
		}
		lane, err := d.db.LaneOf(dest)
		if err != nil {
			return true, "has a drop whose lane could not be resolved"
		}
		if lane != nil && lane.ID == laneID {
			return true, "still owes this lane a drop — its bin is in the gripper, not in the corridor"
		}
	}
	return false, ""
}

// holderComingForABinIn is the holder's third question: a bin it holds, hard
// or soft, still stands in this lane. The dig row is the order's from the dig's
// first move until its bin has left the lane, and an order still a plan holds
// the bin its dig uncovered only by a pending reservation (the dig's aim). A
// hold it moved to a bin elsewhere answers no. Fails closed.
// PIN: TestDugLane_ASentRobotIsRefusedUntilThePlanHasItsBin
func (d *Dispatcher) holderComingForABinIn(holder *orders.Order, laneID int64) (bool, string) {
	rows, err := d.db.ListReservationsByOrder(holder.ID)
	if err != nil {
		return true, "holds bins whose reservations could not be read"
	}
	for _, r := range rows {
		if r.Kind != reservations.KindBin || (r.State != reservations.StatePending &&
			r.State != reservations.StateConfirmed) {
			continue
		}
		bin, bErr := d.db.GetBin(r.BinID)
		if bErr != nil {
			return true, "holds a bin whose position could not be read"
		}
		if bin == nil || bin.NodeID == nil {
			continue
		}
		lane, lErr := d.db.LaneForNode(*bin.NodeID)
		if lErr != nil {
			return true, "holds a bin whose lane could not be resolved"
		}
		if lane != nil && lane.ID == laneID {
			return true, "is coming for a bin still in it"
		}
	}
	return false, ""
}

// showDugLaneHeld writes on an unsent holder's own row that it holds the lane
// its dig opened, when the row carries no wait or this one. A wait its own
// acquire wrote (a park for something else) is the truer sentence and stands.
func (d *Dispatcher) showDugLaneHeld(holder *orders.Order, laneID int64) {
	if holder.QueueCause != "" && holder.QueueCause != string(CauseDugLaneHeld) {
		return
	}
	lane, err := d.db.GetNode(laneID)
	if err != nil || lane == nil {
		return
	}
	d.setQueueReason(holder, protocol.QueueStorageRearranging, CauseDugLaneHeld,
		QueueParams{Lane: lane.Name, DugLaneHeld: true})
}

// owedDrops is the nodes an order's plan still drops at: every drop after the
// wait it is parked at (staged), or after the last wait it passed while it
// drives, so a drop in the segment being driven counts until the order ends.
// An order with no plan drops at its DeliveryNode, the whole of its implicit
// plan. A plan that does not parse answers its DeliveryNode too.
func owedDrops(o *orders.Order) []string {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		if o.DeliveryNode == "" {
			return nil
		}
		return []string{o.DeliveryNode}
	}
	from := 0
	after := o.WaitIndex - 1
	if o.Status == StatusStaged {
		after = o.WaitIndex
	}
	if i := waitPosition(steps, after); i >= 0 {
		from = i + 1
	}
	var out []string
	for _, s := range steps[from:] {
		if s.Action == protocol.ActionDropoff {
			out = append(out, s.Node)
		}
	}
	return out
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
