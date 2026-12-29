package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// A gate-staged store's drop is chosen across its group at release, by the one
// chooser (plan.Planner.ChooseDrop), at acquiring and at release alike: the
// plan targets the group, the group's store algorithm chooses, hard rules
// first. Between plan and release the drop holds paper (a pending slot row
// tagged groupRoom), taken by rank or yielding to a committed robot. At release
// the hand takes the chosen slot as armor, and a refused mouth is the next
// candidate, not a wait, while the group has one. A relay is not re-aimed. A
// drop with no group stamp is asked of its own lane only.
// PIN: TestC2cPin_OneChooserNoWidenArm
// PIN: TestWiden_AWidenNeverAnswersTheLaneItWalled

// gatedGroupDrop reports whether the drop at step i is a group drop the gate
// chooses at release: stamped with its group, standing in a lane of it (a laned
// group always has a waiting spot, nodes.UnmarkedLanes), not a relay, and not a
// drop a person named (aPersonNamedTheDrop). The hand leaves its slot as paper
// (handFromComplexPlan). Every other drop keeps its moment: a flat group's, a
// person-named slot's, a relay's. slot is the drop's current node; one whose
// parent is the group is a flat child.
func gatedGroupDrop(order *orders.Order, steps []resolvedStep, i int, slot *nodes.Node) bool {
	if i < 0 || i >= len(steps) || steps[i].Action != protocol.ActionDropoff || steps[i].Group == "" {
		return false
	}
	if aPersonNamedTheDrop(order) {
		return false
	}
	if slot == nil || slot.ParentName == "" || slot.ParentName == steps[i].Group {
		return false
	}
	return !relaysInPlan(steps, i)
}

// aPersonNamedTheDrop reports whether order's drop is one a person named: a
// no-demand order (a bin move, a spot order, a redirect). Lane-scoped: Core does
// not re-choose what somebody chose. The one spelling of the exception, for the
// complex step's group drop and the plain one. It reads the no_demand origin
// class on purpose: no column records "a door named the drop", and a Core
// errand for a cart names its cart, not its drop.
func aPersonNamedTheDrop(order *orders.Order) bool {
	return order != nil && order.OriginClass == protocol.OriginClassNoDemand
}

// plainGroupDrop reports whether a plain order's drop onto a slot of lane is a
// group drop: the slot stands in a lane of a group, Core chose it, and the order
// is nobody's leg (a dig leg's parking is the dig's own walk). The group is the
// slot's lane's parent (lane.ParentName). It is written down in writes the path
// already makes: the slot row's tag (claimStoreSlot reserves it as
// reservations.GroupRoomTag) and the drop step's Group in the plan the gated
// create persists.
func plainGroupDrop(order *orders.Order, lane *nodes.Node) bool {
	return lane != nil && lane.NodeTypeCode == protocol.NodeClassLANE && lane.ParentName != "" &&
		order != nil && order.ParentOrderID == nil && !order.Coordinated && !aPersonNamedTheDrop(order)
}

// GroupIDForLane is the group whose gate a change in the lane concerns, or 0.
// For the engine's lane-gate subscribers.
func (d *Dispatcher) GroupIDForLane(laneID int64) int64 { return d.groupOfLane(laneID) }

// GateKeysForNode is the lane a node stands in (0 when it is not a lane slot)
// and the group whose gate a change at it concerns: the lane's parent for a
// lane slot, the node's own parent for a flat child of a group (groupOfNode's
// walk), and for a lane named as a node, its parent. The node is read once and
// its parent once (gateKeysOf); it was read up to three times, and its parent
// twice, through LaneForNode and groupOfNode.
func (d *Dispatcher) GateKeysForNode(nodeID int64) (laneID, groupID int64) {
	if nodeID == 0 {
		return 0, 0
	}
	node, err := d.db.GetNode(nodeID)
	if err != nil || node == nil {
		return 0, 0
	}
	return d.gateKeysOf(node)
}

// gateKeysOf is GateKeysForNode for a node in hand: its lane (LaneOf) and the
// lane's group, or for a node in no lane, and one whose parent could not be
// read, the node's own parent (groupOfNode's walk).
func (d *Dispatcher) gateKeysOf(node *nodes.Node) (laneID, groupID int64) {
	if lane, err := d.db.LaneOf(node); err == nil && lane != nil {
		return lane.ID, groupIDOf(lane)
	}
	if node.ParentID == nil {
		return 0, 0
	}
	return 0, *node.ParentID
}

// takeGroupRoomByRank takes slot from the stranger whose groupRoom paper is on
// it, for order at acquiring, when order's demand outranks the holder's and the
// holder was never sent. The rank is re-checked under lock, the holder's row
// deleted, its wait written naming the taker (slot-taken), and the slot
// reserved as this order's paper, in one transaction
// (store.TakeGroupRoomByRank). Reports whether the slot is now held.
func (d *Dispatcher) takeGroupRoomByRank(order *orders.Order, slot *nodes.Node) bool {
	named := order.ID
	if order.ParentOrderID != nil {
		named = *order.ParentOrderID
	}
	note := store.HolderNote{
		Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: named}),
		Code:   protocol.QueueWaitingForSlot,
		Cause:  string(CauseSlotTaken),
		Actor:  "dispatcher",
	}
	holder, err := d.db.TakeGroupRoomByRank(slot.ID, order.ID, named, note)
	if err != nil {
		if !errors.Is(err, store.ErrNoSlotTake) {
			log.Printf("dispatch: order %d could not take %s by rank: %v", order.ID, slot.Name, err)
		}
		return false
	}
	log.Printf("dispatch: order %d took %s from order %d's paper by rank — its demand outranks the holder's "+
		"never-sent plan; order %d is told and re-plans on its next pass", order.ID, slot.Name, holder, holder)
	return true
}

// groupIDOf is the group a lane stands in, read off the row in hand: the key a
// wait on that lane is stamped with (WaitGroup).
func groupIDOf(lane *nodes.Node) int64 {
	if lane == nil || lane.ParentID == nil {
		return 0
	}
	return *lane.ParentID
}

// relaysInPlan reports whether a step after i picks up from the node the drop
// at i names: a relay. Re-aiming one half would send the robot to fetch from a
// slot it never filled.
func relaysInPlan(steps []resolvedStep, i int) bool {
	if i < 0 || i >= len(steps) {
		return true // unreadable answers yes, the side that does not re-aim
	}
	at := steps[i].Node
	for j := i + 1; j < len(steps); j++ {
		if steps[j].Action == protocol.ActionPickup && steps[j].Node == at {
			return true
		}
	}
	return false
}

// gateStagedForGroup returns every order dwelling at one of this group's lane
// waits, and the group's lanes by id. A wait belongs to the group its WaitGroup
// names, or for an older plan to its WaitLane's parent. The lanes are read once,
// only when somebody is waiting; each candidate is built by gateCandidateAt.
func (d *Dispatcher) gateStagedForGroup(groupID int64) ([]gateCandidate, map[int64]*nodes.Node, error) {
	active, err := d.db.ActiveGateCandidates()
	if err != nil {
		return nil, nil, err
	}
	type waiting struct {
		c     *orders.GateCandidate
		steps []resolvedStep
		w     resolvedStep
	}
	var ws []waiting
	for _, c := range active {
		steps, w, ok := waitingAtLane(c)
		if !ok || (w.WaitGroup != 0 && w.WaitGroup != groupID) {
			continue
		}
		ws = append(ws, waiting{c: c, steps: steps, w: w})
	}
	if len(ws) == 0 {
		return nil, nil, nil
	}
	kids, err := d.db.ListChildNodes(groupID)
	if err != nil {
		return nil, nil, err
	}
	lanes := make(map[int64]*nodes.Node, len(kids))
	for _, k := range kids {
		if k != nil && k.NodeTypeCode == protocol.NodeClassLANE {
			lanes[k.ID] = k
		}
	}
	var out []gateCandidate
	for _, x := range ws {
		lane := lanes[x.w.WaitLane]
		if lane == nil {
			continue // waiting at somebody else's group
		}
		cand, ok, cErr := d.gateCandidateAt(x.c, x.steps, x.w, lane)
		if cErr != nil {
			return nil, nil, cErr
		}
		if ok {
			out = append(out, cand)
		}
	}
	return out, lanes, nil
}

// releaseStoreCandidate is a gate-staged store's release, at the group's pass:
// ChooseDrop over the group (the lanes of later pickups set aside), the chosen
// lane's admission (gateEntryVerdict), a refusal setting that lane aside to ask
// again (the group running out is a wait under the first refusal's cause), then
// the release hand (releaseChosenDrop) and the tail, each lane going on its
// verdict; propose is the heal prompt, nil where none is decided; reads is the pass's one read of the group (store.GroupPassReads),
// nil for the store. It reports whether the order went in, the lane its append
// left it at, and why it did not go in (nil when it did).
func (d *Dispatcher) releaseStoreCandidate(c gateCandidate, group *nodes.Node, lanes map[int64]*nodes.Node,
	propose func(gateCandidate, *nodes.Node, QueueCause), reads *store.GroupPassReads,
	what string) (in bool, next int64, why error) {
	chooser := d.pure
	if reads != nil {
		chooser = d.pure.Over(reads)
	}
	// THE CLAIM, FIRST (waitClaim), before the reads the choice is made from. A
	// releaser already at this wait turns this one away having taken nothing;
	// one whose append landed left the row past this wait, which the claim's
	// read sees; an earlier try is settled against the fleet before anything is
	// chosen.
	claim, err := d.claimWait(c.order.ID, c.order.WaitIndex)
	if err != nil {
		return false, 0, err
	}
	defer claim.release()
	fresh := claim.order
	owed, in, next, why := d.gateReleaseOwed(claim, c.lane)
	if !owed {
		return in, next, why
	}
	var steps []resolvedStep
	if uErr := json.Unmarshal([]byte(fresh.StepsJSON), &steps); uErr != nil ||
		c.entryIndex < 0 || c.entryIndex >= len(steps) || steps[c.entryIndex].Action != protocol.ActionDropoff {
		log.Printf("lane gate: order %d's step %d is not the drop its gate speaks for (%v)", fresh.ID, c.entryIndex, uErr)
		d.setQueueReason(fresh, protocol.QueueWaitingForSlot, CauseGateReleaseFailed, QueueParams{Lane: c.lane.Name})
		return false, 0, fmt.Errorf("order %d's step %d is not the drop its gate speaks for (%v)", fresh.ID, c.entryIndex, uErr)
	}
	need := d.dropNeedFor(fresh, steps, c)
	// One ask, walked in order: the chooser answers the group's whole order,
	// and a lane that refuses sends the drop to the next answer without a
	// second read.
	need.Ranked = need.Lane == nil
	choice, cErr := chooser.ChooseDrop(group, need)
	if cErr != nil {
		return false, 0, d.waitWithNoCandidate(fresh, c, group, cErr, propose)
	}
	var (
		first     *GateVerdict
		firstLane *nodes.Node
		laneSeen  bool
	)
	for _, ch := range append([]plan.DropChoice{choice}, choice.Alternatives...) {
		lane := lanes[ch.LaneID]
		if lane == nil && ch.LaneID != 0 {
			lane, _ = d.db.GetNode(ch.LaneID)
			if lane == nil {
				continue // a lane that could not be read is no candidate
			}
		}
		laneSeen = true
		if lane == nil {
			// A flat child of the group is a candidate like any other: there is
			// no corridor to admit it to and no lane to occupy, so the release
			// takes the child as armor and appends the tail with no lane question.
			return d.releaseChosenDrop(claim, c, steps, nil, ch, reads, what)
		}
		v, vErr := d.gateEntryVerdict(lane, fresh, ch.Slot, false)
		if vErr != nil {
			// CauseAdmissionError, not a lane cause: an undetermined answer is
			// Core declining. No heal on no evidence.
			log.Printf("lane gate: classifier error for order %d on lane %s: %v", fresh.ID, lane.Name, vErr)
			d.setQueueReason(fresh, protocol.QueueWaitingForSlot, CauseAdmissionError,
				QueueParams{Lane: lane.Name})
			return false, 0, fmt.Errorf("Core could not read lane %s: %w", lane.Name, vErr)
		}
		if !v.Admitted() {
			if need.Lane != nil {
				// ASKED OF ITS OWN LANE ONLY (Q-NAMED, a relay): there is no next
				// candidate, so the refusal is the wait, and the heal reads the
				// physics on it, as the per-lane evaluator always did.
				d.recordLaneWait(fresh, lane, v)
				d.dbg("lane gate: order %d still held at %s (%s)", fresh.ID, lane.Name, v.Cause())
				if propose != nil {
					propose(c, lane, v.Cause())
				}
				return false, 0, waitReason(v, lane.Name)
			}
			if first == nil {
				vv := v
				first, firstLane = &vv, lane
			}
			// A refused mouth is the next candidate, not a wait.
			d.dbg("lane gate: order %d refused at %s (%s) — the group's next answer",
				fresh.ID, lane.Name, v.Cause())
			continue
		}
		return d.releaseChosenDrop(claim, c, steps, lane, ch, reads, what)
	}
	if first != nil {
		// The group ran out after a refusal: a wait, in the words of the lane
		// the group preferred.
		d.recordLaneWait(fresh, firstLane, *first)
		d.dbg("lane gate: order %d still held at group %s (%s at %s; no other lane can take it)",
			fresh.ID, group.Name, first.Cause(), firstLane.Name)
		return false, 0, waitReason(*first, firstLane.Name)
	}
	if !laneSeen {
		cErr = fmt.Errorf("no available slot in node group %s: no lane of it offers one", group.Name)
	}
	return false, 0, d.waitWithNoCandidate(fresh, c, group, cErr, propose)
}

// waitWithNoCandidate is a store's wait when its group offered it nothing at
// all; only here does the heal hold, since a wall in front of the pencilled
// slot is a reason to dig only when no lane of the group can take the drop. The
// row speaks in the pencilled lane's words when that lane refuses outright,
// says Core could not tell when it could not read it, and is otherwise
// gate-rebind-unavailable. It returns why the order did not go in: the group
// offered it nowhere.
func (d *Dispatcher) waitWithNoCandidate(order *orders.Order, c gateCandidate, group *nodes.Node, cErr error,
	propose func(gateCandidate, *nodes.Node, QueueCause)) error {
	d.dbg("lane gate: order %d has nowhere in group %s: %v", order.ID, group.Name, cErr)
	why := fmt.Errorf("group %s offered it nowhere: %w", group.Name, cErr)
	cause := causeForGateRebind(cErr)
	if v, vErr := d.gateEntryVerdict(c.lane, order, c.node, false); vErr != nil {
		log.Printf("lane gate: classifier error for order %d on lane %s: %v", order.ID, c.lane.Name, vErr)
		d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseAdmissionError, QueueParams{Lane: c.lane.Name})
		return why // no heal on no evidence
	} else if !v.Admitted() {
		d.recordLaneWait(order, c.lane, v)
		cause = v.Cause()
	} else {
		d.setQueueReason(order, protocol.QueueWaitingForSlot, cause, QueueParams{Destination: group.Name})
	}
	if propose != nil {
		propose(c, c.lane, cause)
	}
	return why
}

// dropNeedFor is what a gate-staged drop asks the chooser with: the drop's own
// payload (none for a carried empty), the carried bin's type, the asker, the
// plan's later pickups, and that it is a committed robot. A drop the gate does
// not choose across the group is asked of its own lane only.
// PIN: TestWiden_ACarriedEmptyIsAskedAsAnEmpty
func (d *Dispatcher) dropNeedFor(order *orders.Order, steps []resolvedStep, c gateCandidate) plan.DropNeed {
	i := c.entryIndex
	need := plan.DropNeed{
		Payload: plan.DropPayload(i, steps[i].PayloadCode, order.PayloadCode,
			func(j int) bool { return steps[j].Action == protocol.ActionPickup },
			func(j int) bool { return steps[j].Action == protocol.ActionPickup && steps[j].Empty }),
		Stated:       d.carriedType(order, i),
		Asker:        digAskerFor(order),
		LaterPickups: plan.LaterPickups(steps, i),
		Refused:      map[int64]bool{},
		Committed:    true,
	}
	// D13 Q-NAMED: "every release" is read as group-stamped drops. A drop with no
	// stamp — a complex step that named its slot, and every PLAIN store, whose
	// plan is built from the order's endpoints and carries none — is asked of its
	// own lane only, as the in-lane re-bind asked it.
	if !gatedGroupDrop(order, steps, i, c.node) {
		need.Lane = c.lane
	}
	return need
}

// carriedType is the type of the cart the robot carries into the drop at step
// i: the cart of the order's row whose drop step is i (binForStep). At release
// the pickup's node no longer holds it, so the plan-time reading
// (BinTypeBeforeStep, the cart standing at the pickup) would read the wrong
// node. Unknown leaves the resolver to settle it from the order, as it always
// has.
func (d *Dispatcher) carriedType(order *orders.Order, i int) binresolver.BinTypeStatement {
	if b := binForStep(order, i); b.known {
		if bin, err := d.db.GetBin(b.binID); err == nil && bin != nil {
			return binresolver.KnownCarrier(bin)
		}
	}
	return binresolver.UnknownBinType("lane-gate release: the carried bin is not known")
}

// releaseChosenDrop is the release hand and the tail: the chosen slot taken as
// armor in one transaction (DB.ConfirmReleaseDrop: the lane's lock, a
// stranger's paper taken when the chooser offered it, the order's paper moved
// and confirmed, the old slot let go), the plan patched to the choice, then the
// tail appended. A drop already armor on the chosen slot writes nothing before
// the append. why is nil when the order went in.
func (d *Dispatcher) releaseChosenDrop(claim *waitClaim, c gateCandidate, steps []resolvedStep, lane *nodes.Node,
	choice plan.DropChoice, reads *store.GroupPassReads, what string) (in bool, next int64, why error) {
	order := claim.order
	current := c.node
	moved := current == nil || current.ID != choice.Slot.ID
	// A FLAT CHILD has no lane (lane is nil): no lane lock, no corridor, no
	// occupancy. While it waits the row names the lane its wait names, as it did.
	var laneID int64
	into, waitsAt := "flat child "+choice.Slot.Name, c.lane
	if lane != nil {
		laneID, into, waitsAt = lane.ID, "lane "+lane.Name, lane
	}
	armored := !moved && current.ClaimedBy != nil && *current.ClaimedBy == order.ID
	// took says this release made the slot armor, which is what a release whose
	// tail never reached the fleet gives back (giveBackRelease).
	took := false
	if !armored || choice.Take != nil {
		var take *store.SlotTake
		if choice.Take != nil {
			named := order.ID
			if order.ParentOrderID != nil {
				named = *order.ParentOrderID
			}
			mode := store.SlotTakeByRank
			if choice.Take.ByCommitment {
				mode = store.SlotTakeByCommitment
			}
			take = &store.SlotTake{Mode: mode, Named: named, Note: store.HolderNote{
				Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: named}),
				Code:   protocol.QueueWaitingForSlot,
				Cause:  string(CauseSlotTaken),
				Actor:  "dispatcher",
			}}
		}
		var leave int64
		if moved && current != nil {
			leave = current.ID
		}
		holder, err := d.db.ConfirmReleaseDrop(laneID, choice.Slot, order.ID, leave, take)
		if err != nil {
			// THE CAUSE IS DETERMINED AT THE REFUSAL, beside the error (the shape
			// TestRefusalClassifiersAreNotReimplementedScan keeps). Nothing was
			// taken: the hand rolled back, and the order keeps the paper it had.
			log.Printf("lane gate: order %d chose %s in %s but its release hand was refused: %v",
				order.ID, choice.Slot.Name, into, err)
			d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseGateReleaseFailed, QueueParams{Lane: waitsAt.Name})
			return false, 0, fmt.Errorf("the release hand on %s was refused: %w", choice.Slot.Name, err)
		}
		if holder != 0 {
			how := "outranks its plan"
			if choice.Take.ByCommitment {
				how = "is a committed robot and its plan was never sent"
			}
			log.Printf("lane gate: order %d took %s from order %d's paper — it %s; order %d is told and "+
				"re-plans on its next pass", order.ID, choice.Slot.Name, holder, how, holder)
		}
		took = true
		reads.NoteReleased(order.ID, choice.Slot.ID, leave, entryIsFinalIn(steps, c.entryIndex))
		d.stampBound(order, choice.Slot)
	}
	if moved {
		if err := d.patchChosenDrop(order, c, steps, lane, choice.Slot); err != nil {
			log.Printf("lane gate: order %d took %s but its plan could not follow: %v", order.ID, choice.Slot.Name, err)
			d.giveBackRelease(order, choice.Slot, took, reads)
			d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseGateReleaseFailed, QueueParams{Lane: waitsAt.Name})
			return false, 0, fmt.Errorf("its plan could not follow to %s: %w", choice.Slot.Name, err)
		}
		log.Printf("lane gate: order %d bound at release %s → %s (%s)",
			order.ID, nodeName(current), choice.Slot.Name, into)
	}
	if err := d.appendGateTail(claim, what); err != nil {
		if errors.Is(err, ErrAppendNotOwed) {
			// Not owed: the order ended under the claim (the row's claim refused
			// the append). Nothing is given back.
			return false, 0, err
		}
		// The release-failed cause first, then the debounce: past its threshold
		// the wait becomes operator-visible as a fleet wait (noteGateAppendFailure),
		// and that sentence must be the one left on the row.
		log.Printf("lane gate: release order %d into %s: %v", order.ID, into, err)
		d.setGateReleaseFailed(order, waitsAt.Name, err)
		if !appendMayHaveLanded(err) {
			// THE ROBOT IS STILL AT THE SPOT: the occupancy was refused, or the
			// fleet surely does not hold the segment. The slot this release took
			// goes back to paper, so the order waits holding what it held before.
			// An outcome not known yet keeps it: the robot may be driving in.
			d.giveBackRelease(order, choice.Slot, took, reads)
		}
		d.noteGateAppendFailure(order, waitsAt, err)
		return false, 0, err
	}
	d.clearGateAppendFailures(order.ID)
	// CLEARED ON ENTRY: the cause described a wait that is over.
	d.setQueueReason(order, "", "", QueueParams{})
	d.dbg("lane gate: order %d released into %s at %s", order.ID, into, choice.Slot.Name)
	return true, laneWaitAfterAppend(order), nil
}

// giveBackRelease gives the chosen slot back to paper (DB.GiveBackReleaseDrop)
// when the tail append is refused after the release made it armor (occupancy
// refused, or the fleet never taking the segment): the order stays
// gate-staged and waits holding what it held before. took is whether this
// release made the armor; a drop armored earlier keeps it.
// PIN: TestC2cPin_ARefusedOccupancyAtTheAppendGivesTheSlotBack
func (d *Dispatcher) giveBackRelease(order *orders.Order, slot *nodes.Node, took bool, reads *store.GroupPassReads) {
	if !took {
		return
	}
	if err := d.db.GiveBackReleaseDrop(slot.ID, order.ID); err != nil {
		log.Printf("lane gate: order %d's release took %s and its tail never left, but the slot could not be "+
			"given back: %v", order.ID, slot.Name, err)
		return
	}
	reads.NoteGivenBack(order.ID, slot.ID)
	d.dbg("lane gate: order %d gives %s back as paper — its tail never reached the fleet", order.ID, slot.Name)
}

// patchChosenDrop moves the plan to the chosen slot in two writes, not one:
// the wait step's lane (rebindWaitLane) when the chosen lane is another, then
// the entry step and the route after it (repoint). A failure at the second
// leaves the first written.
//
//	the wait step's WaitLane           whose occupancy the append takes
//	the entry step, and the route      repoint, from the entry in the chosen
//	  after it                          lane: delivery_node when the entry is the
//	                                    last drop, and the waits of every later
//	                                    step planned again by the splice
//
// A mid-trip drop that changed lane leaves later steps entering a lane the
// robot is not in; the splice gives each its wait, drops one spliced for the
// lane left, and turns a table where the new route meets a turn node.
func (d *Dispatcher) patchChosenDrop(order *orders.Order, c gateCandidate, steps []resolvedStep, lane, slot *nodes.Node) error {
	// A FLAT CHILD (lane nil) is in no lane: the wait it is released from names
	// no lane after it (WaitLane 0) and keeps its group, so the tail takes no
	// occupancy and the plan's check reads the child as its group's.
	var laneID int64
	if lane != nil {
		laneID = lane.ID
	}
	if laneID != c.lane.ID {
		if err := d.rebindWaitLane(order, laneID, groupIDOf(c.lane)); err != nil {
			return err
		}
		var ok bool
		if steps, ok = decodeSteps(order.StepsJSON); !ok {
			return fmt.Errorf("re-read order %d's plan after the wait's rebind", order.ID)
		}
	}
	if c.entryIndex < 0 || c.entryIndex >= len(steps) {
		return fmt.Errorf("order %d: entry step %d is outside its plan of %d steps", order.ID, c.entryIndex, len(steps))
	}
	_, err := d.repoint(order, steps, stepMove{at: c.entryIndex, action: protocol.ActionDropoff, node: slot.Name,
		group: steps[c.entryIndex].Group}, &spliceFrom{at: c.entryIndex, inside: laneID})
	if err != nil {
		return fmt.Errorf("the plan does not hold after moving to %s: %w", slot.Name, err)
	}
	return nil
}

// entryIsFinalIn reports whether the step at i is the plan's last actionable one.
func entryIsFinalIn(steps []resolvedStep, i int) bool {
	if i < 0 || i >= len(steps) || steps[i].Action != protocol.ActionDropoff {
		return false
	}
	for j := i + 1; j < len(steps); j++ {
		if steps[j].Action == protocol.ActionDropoff || steps[j].Action == protocol.ActionPickup {
			return false
		}
	}
	return true
}
