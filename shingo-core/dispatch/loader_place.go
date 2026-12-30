package dispatch

import (
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The park side of a dedicated-positions loader, the inverse of its source
// side (plan.Finder's sourceFromDedicatedLoader): placeForDedicatedLoader
// places every set-down a trip makes at a member. The five points, the wait,
// the never-2N rule and the payload backstop are
// docs/bin-loader-unloader-architecture.md, "Parking at a dedicated loader".

// placeForDedicatedLoader places every set-down of the trip that is at a
// member of a dedicated-positions loader, in plan order. It returns the member
// a set-down must wait for, or "" when each has somewhere to go; the caller
// queues the order rather than dispatching it (complex_dispatch.go), and the
// scanner asks again every pass. A set-down placed on an earlier pass is asked
// again where it now points, so it stays there while that spot is clear.
// PIN: TestVacatedSlot_P14b_OrdinaryBufferPlacementStaysSticky
func (d *Dispatcher) placeForDedicatedLoader(order *orders.Order, steps []resolvedStep, pc *pairPass) (waitHome string) {
	last := lastDropIndex(steps)
	for i := 0; i <= last; i++ {
		if steps[i].Action != protocol.ActionDropoff {
			continue
		}
		if wait := d.placeSetDown(order, steps, i, i == last, pc); wait != "" {
			return wait
		}
	}
	return ""
}

// placeSetDown asks set-down i the park's one question (the docs section's
// five points), and returns the member it must wait for, or "". Each arm says
// itself in the debug log, because setParkDestination is silent when the
// set-down already points where it is placed, so the outcome alone shows only
// the moves.
func (d *Dispatcher) placeSetDown(order *orders.Order, steps []resolvedStep, i int, last bool, pc *pairPass) (waitAt string) {
	// A set-down the group placed (its Group stamp) is the group's: the group pick
	// reads the part pins and the vacated child and chooses again at the hand, so
	// only a set-down the Edge named at a member is the park's.
	// PIN: TestLoaderGroup_TheParkLeavesAGroupsSetDownToTheGroup
	if s := steps[i]; s.Group != "" && s.Group != s.Node {
		return ""
	}
	target, anchored := steps[i].Node, false
	// A RETURN THE VACATED ARM ONCE RE-POINTED RE-DERIVES FROM ITS HOME. The
	// vacated slot it was sent to last pass was a fact about that pass's partner;
	// read as "the home" it would pin the leg to wherever FIFO sent the supply
	// then. Only the vacated arm writes an anchor, so every other placement —
	// including a buffer placement's stickiness — reads the step as before.
	if last && steps[i].Anchor != "" {
		target, anchored = steps[i].Anchor, true
		// The in-memory plan still names last pass's vacated slot. Whatever this
		// pass decides, the gates and the slot claim after this read the plan, so
		// it follows the destination — and a stamp for a slot it left stops
		// counting. Never-vacated orders are not touched, and keep today's plan.
		defer func() {
			if steps[i].Node != order.DeliveryNode {
				steps[i].Node = order.DeliveryNode
				steps[i].Vacate = nil
			}
		}()
	}
	if target == "" {
		return ""
	}
	n, err := d.db.GetNodeByDotName(target)
	if err != nil || n == nil {
		return ""
	}
	members, err := d.db.LoaderMembersForPlacement(n.ID, order.ID)
	m := memberAt(members, n.ID)
	if err != nil || m == nil {
		return ""
	}
	if l, err := d.db.GetLoader(m.LoaderID); err != nil || l == nil || l.Layout != loaders.LayoutDedicatedPositions {
		return ""
	}
	pl := placement{steps: steps, at: i, last: last, pc: pc, anchored: anchored, members: members}
	pl.cart, pl.known = d.carrierPayloadFor(order, steps, i)
	// Payload before room: every arm below answers "is there room?", and a home
	// can be empty and still be the wrong place for the cart in hand (its own
	// carrier being lifted by this swap's supply).
	// PIN: TestPlaceForDedicatedLoader_WrongPayloadCarrier_RoutesToOwnHome
	if !homeAcceptsCarrier(m.PayloadCode, pl.cart, pl.known) {
		return d.placeMismatchedCarrier(order, n.Name, pl)
	}
	if m.HeldByStranger {
		d.dbg("place: order %d set-down %d at %s: held by another order's reservation or hard claim",
			order.ID, i, n.Name)
		return d.placeForLoader(order, n.Name, pl)
	}
	// Point 3: the sibling's lift is credited from its plan (the pass, else the
	// store: siblingLeg); a lift sent at dispatch is stamped and a standing
	// sibling is not (plan.Credit.Grants); an unreadable slot book or sibling
	// reads as not clear, which sends the set-down on to the buffers.
	// PIN: TestSpringfieldIncident_ReturnHoldsHome_ReplenishYields
	c := d.clearAtStepAt(order, steps, i, n, pc)
	if !c.Clear {
		d.dbg("place: order %d set-down %d at %s: a cart stands there at its step", order.ID, i, n.Name)
		return d.placeForLoader(order, n.Name, pl)
	}
	inFlight, ierr := d.db.CountInFlightOrdersByDeliveryNodeExcluding(n.Name, order.ID)
	d.dbg("place: order %d set-down %d at %s clear at its step — in-flight %d, err %v",
		order.ID, i, n.Name, inFlight, ierr)
	if ierr != nil || inFlight > 0 {
		return d.placeForLoader(order, n.Name, pl)
	}
	d.setParkDestination(order, pl, n.Name, "clear")
	if st := plan.StampOf(n.Name, false, c); st != nil && c.By == plan.CreditSent {
		if prev := steps[i].Vacate; !plan.SameGrant(prev, st) {
			steps[i].Vacate = st
			d.persistStepStamp(order, steps, i, n.Name, st, "")
			logVacated(order, n.Name, st.Bin, st.Partner, "loader park")
		}
	}
	return ""
}

// carrierPayloadFor reports the payload of the cart set-down i carries, and
// whether it could be read: "" with known=true is an empty carrier, "" with
// known=false is no answer, and the caller must not act on it. It is the cart
// of the step, not the trip's first lift (a 1-Robot Swap's part change lifts
// the new full first and sets the old cart down last). It reads the order's
// row for the cart this step sets down, usually absent here (placement runs
// before reserveComplexSources claims the bin), else what stands on the node
// of the lift that first picked the cart up (liftOrigin): exactly one
// occupant, or unknown. PIN: TestLoaderPark_TheCartOfTheStep
func (d *Dispatcher) carrierPayloadFor(order *orders.Order, steps []resolvedStep, i int) (string, bool) {
	for _, c := range order.Carts {
		if c.DropStep == nil || *c.DropStep != i {
			continue
		}
		b, err := d.db.GetBin(c.BinID)
		if err != nil || b == nil {
			return "", false
		}
		return b.PayloadCode, true
	}
	p := liftOrigin(steps, i)
	if p < 0 || steps[p].Node == "" {
		return "", false
	}
	node, err := d.db.GetNodeByDotName(steps[p].Node)
	if err != nil || node == nil {
		return "", false
	}
	occupants, err := d.db.ListBinsByNode(node.ID)
	if err != nil || len(occupants) != 1 {
		return "", false
	}
	return occupants[0].PayloadCode, true
}

// liftOrigin is the index of the pickup that first lifted the cart set-down i
// carries: the latest pickup before i, followed back through a re-collect (a
// pickup at a node this trip set a cart down at earlier lifts that cart again,
// as domain.Lifts walks it) to the lift that took the cart from where it stood.
// -1 when nothing is in hand at step i.
func liftOrigin(steps []resolvedStep, i int) int {
	hand := -1
	setDown := map[string]int{} // node -> the origin of the cart this trip set down there
	for j := 0; j < i && j < len(steps); j++ {
		switch s := steps[j]; s.Action {
		case protocol.ActionPickup:
			hand = j
			if o, ok := setDown[s.Node]; ok && s.Node != "" {
				hand = o
				delete(setDown, s.Node)
			}
		case protocol.ActionDropoff:
			if hand >= 0 && s.Node != "" {
				setDown[s.Node] = hand
			}
			hand = -1
		}
	}
	return hand
}

// homeAcceptsCarrier reports whether a home may take this carrier. It fails
// open on each "I do not know" input, since each is also an ordinary correct
// park: homePin "" (a buffer or an unassigned position), !known (refusing on
// an unread fact trades a rare wrong park for a common one), and
// carrierPayload "" (a spent carrier, whose payload is cleared on release: the
// commonest return, and its home is where it belongs). It refuses a carrier
// known to hold something that is not what this home is for.
// PIN: TestPlaceForDedicatedLoader_SpentCarrier_BlankPayload_HoldsHome
func homeAcceptsCarrier(homePin, carrierPayload string, known bool) bool {
	if homePin == "" || !known || carrierPayload == "" {
		return true
	}
	return carrierPayload == homePin
}

// homeForPayload returns the name of the home in this loader pinned to payload
// and able to take a bin right now, or "" when there is none.
//
// Buffers are skipped: they carry no pin, so every one of them would match a
// blank comparison and the first buffer in sort order would masquerade as "the
// carrier's own home" in the log line. A buffer is the FALLBACK, and
// placeMismatchedCarrier says so in different words.
//
// A home another order holds by reservation or hard claim is not able to take
// it, the same as for every other member.
func (d *Dispatcher) homeForPayload(members []store.LoaderPlacementMember, payload string, orderID int64) string {
	if payload == "" {
		return ""
	}
	for _, m := range members {
		if m.Kind == loaders.HomeKindBuffer || m.PayloadCode != payload || m.HeldByStranger {
			continue
		}
		if blocked, _ := CheckDropoffCapacity(d.db, m.NodeName, orderID); blocked {
			continue
		}
		return m.NodeName
	}
	return ""
}

// memberAt returns the member standing on nodeID, or nil.
func memberAt(members []store.LoaderPlacementMember, nodeID int64) *store.LoaderPlacementMember {
	for i := range members {
		if members[i].PositionNodeID == nodeID {
			return &members[i]
		}
	}
	return nil
}

// placeMismatchedCarrier routes a cart that does not belong on the home it was
// pointed at: to its own home when that home is free, else on to
// placeForLoader. Its own home first, because a buffer leaves a bin somebody
// moves again later. It logs in both arms: a mismatch means two parts of the
// system disagreed about what is on a cell, and a clean recovery would
// otherwise hide that.
// PIN: TestPlaceForDedicatedLoader_WrongPayloadCarrier_OwnHomeOccupied_RoutesBuffer
func (d *Dispatcher) placeMismatchedCarrier(order *orders.Order, homeName string, pl placement) (waitHome string) {
	if own := d.homeForPayload(pl.members, pl.cart, order.ID); own != "" {
		log.Printf("WARN: order %d carries %s, which does not belong on home %s — routing to %s, "+
			"the carrier's own home. Something upstream picked this destination from the style being "+
			"requested rather than the carrier being lifted; the park is corrected but the disagreement is not.",
			order.ID, pl.cart, homeName, own)
		d.setParkDestination(order, pl, own, "home")
		return ""
	}
	log.Printf("WARN: order %d carries %s, which does not belong on home %s, and its own home is "+
		"occupied or unconfigured — falling back to a buffer.",
		order.ID, pl.cart, homeName)
	return d.placeForLoader(order, homeName, pl)
}

// placeForLoader is where set-down pl.at goes when the spot it names cannot
// take it (point 5): another free home of the cart's part (a loader may pin one
// part on two homes, plantspec HomeOf), else a free buffer the trip does not
// already set down at, in member order, else, for the plan's last drop, the
// member a partner's committed lift empties (placeVacated). With none it
// returns homeName and the caller queues the order: it waits. The part is the
// cart's, or the order's when the cart is empty or unread. A member another
// order holds is skipped like a full one (LoaderMembersForPlacement).
// PIN: TestLoaderPark_TheBriefsRows
func (d *Dispatcher) placeForLoader(order *orders.Order, homeName string, pl placement) (waitHome string) {
	part := pl.cart
	if !pl.known || part == "" {
		part = order.PayloadCode
	}
	if other := d.homeForPayload(pl.members, part, order.ID); other != "" && other != homeName {
		d.setParkDestination(order, pl, other, "home")
		return ""
	}
	for _, m := range pl.members {
		if m.Kind != loaders.HomeKindBuffer || m.HeldByStranger || tripSetsDownAt(pl.steps, m.NodeName, pl.at) {
			continue
		}
		if blocked, _ := CheckDropoffCapacity(d.db, m.NodeName, order.ID); blocked {
			continue
		}
		d.setParkDestination(order, pl, m.NodeName, "buffer")
		return ""
	}
	// Wait, after the vacated arm for the last drop: the only spot left is the
	// one found unable to take the cart, and dispatching onto it evicts the
	// occupant's record or strands the robot holding its bin. The scanner re-runs
	// this every pass; another home of the part or any free buffer ends it too.
	// PIN: TestPlaceForDedicatedLoader_ForeignCarrier_BufferFull_Waits
	if pl.last && d.placeVacated(order, homeName, pl) {
		return ""
	}
	return homeName
}

// placement is what the loader park carries down from one set-down's read of
// its loader: the plan and which set-down (at; last when it is the plan's last
// drop), the cart it carries (carrierPayloadFor), the members (with whether
// another order holds each), and for the vacated-slot rule the partner that
// acquired earlier in this pass and whether the last drop's destination was
// re-derived from its anchor.
type placement struct {
	steps    []resolvedStep
	at       int
	last     bool
	cart     string
	known    bool
	pc       *pairPass
	anchored bool
	members  []store.LoaderPlacementMember
}

// placeVacated is the loader's vacated arm, for the plan's last drop. It tries
// each member the rule clears — the pinned-payload question asked first,
// exactly as for the home — and commits the first: DeliveryNode, the stamp the
// release hold reads, and the anchor the next pass re-derives from. The
// in-memory plan follows too, so the destination gate and the slot claim later
// in this pass read the slot that was chosen. Reports whether it placed. A
// member another order holds by reservation or hard claim is not a
// destination, whoever is emptying it. A partner's lift is stamped; the leg's
// own is not (the member is named, not fungible: plan.StampOf), and the anchor
// is written either way.
func (d *Dispatcher) placeVacated(order *orders.Order, homeName string, pl placement) bool {
	f := pl.at
	for _, m := range pl.members {
		if m.HeldByStranger || (m.Kind != loaders.HomeKindBuffer && !homeAcceptsCarrier(m.PayloadCode, pl.cart, pl.known)) {
			continue
		}
		credit := d.clearAtStep(order, pl.steps, f, m.NodeName, pl.pc)
		if !credit.Grants() || !d.noOtherInFlight(m.NodeName, order) {
			continue
		}
		st := plan.StampOf(m.NodeName, false, credit)
		d.setParkDestination(order, pl, m.NodeName, "vacated")
		pl.steps[f].Vacate = st
		pl.steps[f].Anchor = homeName
		d.persistStepStamp(order, pl.steps, f, m.NodeName, st, homeName)
		bin := credit.Bin
		if credit.By == plan.CreditOwn {
			bin = credit.Taken[0]
		}
		logVacated(order, m.NodeName, bin, credit.Partner, "loader park")
		return true
	}
	return false
}

// placeForContainment is quality containment's divert: while a payload's
// containment flag is active in Core, an FG-bound leg of that payload goes to
// the producing claim's containment destination instead (containmentDivert
// decides). Core decides because a stale Edge copy of the flag could send a
// contained bin to FG; the re-point goes through repoint, in the plan this pass
// sends. Only the carrier lifted at the press whose drop is the claim's
// outbound is diverted; swap returns, evacs and refills pass through. A full
// concrete containment node parks the order (fail-closed); a read error lets it
// go on to FG (fail-open: a bounded quality risk, not an unbounded stoppage).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (d *Dispatcher) placeForContainment(order *orders.Order, steps []resolvedStep) *dispatchStep {
	f := containedSetDown(order, steps)
	if f < 0 {
		return nil
	}
	destNode, memberOf := containmentDivert(d.db, order, authoredDrop(steps[f]), d.dbg)
	if destNode == nil {
		return nil
	}
	containment, payload := destNode.Name, order.PayloadCode
	if memberOf != nil {
		b := containmentMemberBlock(order, destNode, memberOf)
		d.setQueueReason(order, protocol.QueueWaitingForSlot, b.Cause, b.Params)
		return &dispatchStep{done: true, err: fmt.Errorf("containment destination %s is a member of group %s",
			containment, memberOf.Name)}
	}
	// A group (a containment area with several spots) is re-pointed and the pass
	// stops: the next pass's group re-resolve spreads bins over its free children
	// and parks on ngrp-full, so the local capacity gate is skipped. A concrete
	// node keeps it, and another order's hold on it, or an unreadable answer,
	// parks the order too.
	group := destNode.NodeTypeCode == protocol.NodeClassNGRP
	if !group {
		held, herr := d.db.SlotHeldByStranger(destNode.ID, order.ID)
		blocked := herr != nil || held
		if !blocked {
			blocked, _ = CheckDropoffCapacity(d.db, containment, order.ID)
		}
		if blocked {
			log.Printf("dispatch: order %d parked — containment node %s has no room (full, or held by another "+
				"order; payload %s is contained; FG delivery refuses to run while containment has no room)",
				order.ID, containment, payload)
			d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseContainmentCapacity,
				QueueParams{Destination: containment, Payload: payload})
			return &dispatchStep{done: true, err: fmt.Errorf("containment node %s has no room", containment)}
		}
	}
	if steps[f].Node == containment {
		return nil // already re-pointed (scanner replay) — idempotent
	}
	// The plan this pass sends moves with the stored one (repoint, before the
	// splice): a leg with no wait ahead of its drop goes to the fleet whole at
	// this create, and an unmoved copy would send it to FG.
	if _, err := d.repoint(order, steps, stepMove{at: f, action: protocol.ActionDropoff, node: containment}, nil); err != nil {
		log.Printf("dispatch: containment re-point order %d → %s: %v", order.ID, containment, err)
		return nil
	}
	d.dbg("containment: order %d (payload %s, contained) diverted → %s", order.ID, payload, containment)
	if group {
		return &dispatchStep{done: true}
	}
	return nil
}

// containedSetDown is the drop of the carrier the order lifts at its press —
// the carrier the contained part is on: the pickup at order.ProcessNode, then
// carrierSetDown (through a park at staging and the lift that follows it).
// Not the plan's last drop: on an index press refilled by Robot 1 that is the
// back position, where the refill goes, and the full went to finished goods
// before it. -1 when the order lifts nothing at its press (a supply leg) or
// sets it down nowhere.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containedSetDown(order *orders.Order, steps []resolvedStep) int {
	if order.ProcessNode == "" {
		return -1
	}
	p := liftOff(steps, order.ProcessNode, 0, len(steps))
	if p < 0 {
		return -1
	}
	return carrierSetDown(steps, p, order.ProcessNode)
}

// authoredDrop is the drop as the order asked for it: the group a slot was
// resolved from (Group), else the node itself. A claim's outbound may be a
// group, and by the time the divert asks, the group re-resolve has put one of
// its slots on the step.
func authoredDrop(s resolvedStep) string {
	if s.Group != "" {
		return s.Group
	}
	return s.Node
}

// containmentDivert is the divert's decision, one rule for the multi-step leg
// (placeForContainment, at dispatch) and the plain move (decideTransport): the
// node the press's carrier, asked for at final, goes to instead, nil to keep
// it. It diverts only when the payload is contained, the claim at the order's
// process node declares a route, final is that claim's outbound as asked for,
// and the destination resolves; a failed read, an ambiguous route or an
// unresolved destination keeps the drop and says so. memberOf is the group the
// destination is a member of: the caller parks, since the group would pick the
// spot and miss the arrival hold (store.StampContainmentArrival). Writes nothing.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentDivert(db *store.DB, order *orders.Order, final string, dbg func(string, ...any)) (dest, memberOf *nodes.Node) {
	payload := order.PayloadCode
	if payload == "" || order.ProcessNode == "" {
		return nil, nil
	}
	contained, err := db.PayloadContainmentActive(payload)
	if err != nil {
		log.Printf("dispatch: containment read for %s failed — order %d continues (fail-open on read): %v",
			payload, order.ID, err)
		return nil, nil
	}
	if !contained {
		return nil, nil
	}
	outbound, containment, ambiguous, err := db.ContainmentRouteForNode(order.ProcessNode)
	if err != nil {
		log.Printf("dispatch: containment route read for node %s failed — order %d continues: %v",
			order.ProcessNode, order.ID, err)
		return nil, nil
	}
	if ambiguous {
		log.Printf("WARN: containment route for node %s is ambiguous (claims disagree on the destination) — "+
			"order %d continues to its authored destination. Fix the claims: one node, one containment route.",
			order.ProcessNode, order.ID)
		return nil, nil
	}
	if containment == "" {
		// The flag is on but this node's claim declares no route: visible, not
		// guessed. The toggle's guard refuses activation when NO claim for the
		// payload has a route, so reaching here means a route existed and was
		// edited away (or the claim's payload binding changed) mid-containment.
		log.Printf("WARN: payload %s is contained but node %s's claim declares no containment destination — "+
			"order %d continues to its authored destination", payload, order.ProcessNode, order.ID)
		return nil, nil
	}
	// Scope check: this leg must be the claim's own FG flow. Anything else
	// (swap return, evac, refill) passes through — see placeForContainment.
	if final == "" || final != outbound {
		if dbg != nil {
			dbg("containment: order %d's final dropoff %q is not the claim's outbound %q — not an FG leg, no divert",
				order.ID, final, outbound)
		}
		return nil, nil
	}
	destNode, err := db.GetNodeByDotName(containment)
	if err != nil || destNode == nil {
		log.Printf("WARN: containment destination %q for node %s does not resolve to a node — "+
			"order %d continues to its authored destination", containment, order.ProcessNode, order.ID)
		return nil, nil
	}
	group, err := db.GroupOf(destNode.ID)
	if err != nil {
		log.Printf("dispatch: group read for containment destination %s failed — order %d diverts to it "+
			"(fail-open on read): %v", destNode.Name, order.ID, err)
		return destNode, nil
	}
	if group != nil && order.QueueCause != string(CauseContainmentMember) {
		claims, _ := db.ContainmentClaimsAt(order.ProcessNode, containment)
		log.Printf("WARN: order %d (%s) parked — contained %s's containment destination %s is a member of group %s "+
			"(claim %s at %s): it is not sent there and does not go on to FG. Set the claim's containment "+
			"destination to %s or to a node in no group.",
			order.ID, order.EdgeUUID, payload, destNode.Name, group.Name, strings.Join(claims, ", "),
			order.ProcessNode, group.Name)
	}
	return destNode, group
}

// containmentMemberBlock is the park for a containment destination inside a
// group (containmentDivert's memberOf).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentMemberBlock(order *orders.Order, dest, group *nodes.Node) CapacityBlock {
	return CapacityBlock{Cause: CauseContainmentMember,
		Params: QueueParams{Destination: dest.Name, MemberOf: group.Name, Payload: order.PayloadCode}}
}

// tripSetsDownAt reports whether a set-down of this trip other than step except
// targets node (placeForLoader's buffer walk).
func tripSetsDownAt(steps []resolvedStep, node string, except int) bool {
	for i, s := range steps {
		if i != except && s.Action == protocol.ActionDropoff && s.Node == node {
			return true
		}
	}
	return false
}

// returnLiftFrom is asked for a swap's supply leg before its bin is chosen: the
// position nodes it may lift from so its sibling's returning carrier has
// somewhere to land (plan.Need.LiftFrom), or nil, plain FIFO. A return bound for
// a loader's position is answered by the loader's members (spotsThatTake), one
// bound for its group by the group's own pick (plan.Planner.NoRoomFor). nil when
// no live sibling is bound for a dedicated loader, when the loader has nothing to
// say, or when a spot stands free (a bare home with no part pinned excepted, see
// spotsThatTake). why names the spots for the record a changed pick writes.
// docs/bin-loader-unloader-architecture.md, "Parking at a dedicated loader".
// PIN: TestSwapThroughBuffer_ChangeoverTakesTheBufferCart
func (d *Dispatcher) returnLiftFrom(supply *orders.Order) (liftFrom []int64, why string) {
	ret, retSteps, ok := d.siblingLeg(supply, nil).get()
	if !ok || protocol.IsTerminal(ret.Status) {
		return nil, ""
	}
	dest := d.returnBoundFor(ret, retSteps)
	if dest == nil {
		return nil, ""
	}
	if dest.IsSynthetic && dest.NodeTypeCode == protocol.NodeClassNGRP {
		room := d.pure.NoRoomFor(dest, retSteps, lastDropIndex(retSteps), ret.PayloadCode, digAskerFor(ret))
		if room == nil {
			return nil, ""
		}
		for _, n := range room.Takers {
			liftFrom = append(liftFrom, n.ID)
		}
		return liftFrom, fmt.Sprintf("order %d's returning bin has no free spot in %s (%s)", ret.ID, dest.Name, room.TakerNames())
	}
	spots, carrier, ok := d.spotsThatTake(ret, retSteps, dest)
	if !ok {
		return nil, ""
	}
	for _, m := range spots {
		if !m.HeldByStranger {
			if blocked, _ := CheckDropoffCapacity(d.db, m.NodeName, ret.ID); !blocked {
				return nil, ""
			}
		}
		liftFrom = append(liftFrom, m.PositionNodeID)
	}
	return liftFrom, fmt.Sprintf("order %d's returning %s has no free spot (%s)", ret.ID, carrier, spotNames(spots))
}

// returnBoundFor is the node a return leg's last set-down was bound for before
// Core chose it a spot: the group it was chosen from, else the position it was
// authored at, else where it delivers. nil when that is unreadable or it has no
// set-down.
func (d *Dispatcher) returnBoundFor(ret *orders.Order, retSteps []resolvedStep) *nodes.Node {
	f := lastDropIndex(retSteps)
	if f < 0 {
		return nil
	}
	target := ret.DeliveryNode
	switch s := retSteps[f]; {
	case s.Group != "":
		target = s.Group
	case s.Anchor != "":
		target = s.Anchor
	}
	if target == "" {
		return nil
	}
	dest, err := d.db.GetNodeByDotName(target)
	if err != nil {
		return nil
	}
	return dest
}

// spotsThatTake is the members of the dedicated loader with a position at dest,
// where a return leg parks (returnBoundFor), that take its carrier: every
// buffer, and any home the carrier belongs on (homeAcceptsCarrier). They are
// what the wait's sentence names (parkNoSlotParams) and what returnLiftFrom
// asks about, so emptying any of them should let a waiting return go. One
// exception: a home with no part pinned is named but not taken (placeForLoader
// offers only a home of the carrier's part, placeVacated only a member a lift
// empties). ok is false when the leg does not park at a dedicated loader, or
// its carrier's part cannot be read or it carries none. PIN: TestLoaderPark_TheBriefsRows
func (d *Dispatcher) spotsThatTake(ret *orders.Order, retSteps []resolvedStep, dest *nodes.Node) (spots []store.LoaderPlacementMember, carrier string, ok bool) {
	if dest == nil {
		return nil, "", false
	}
	members, err := d.db.LoaderMembersForPlacement(dest.ID, ret.ID)
	home := memberAt(members, dest.ID)
	if err != nil || home == nil {
		return nil, "", false
	}
	if loader, lerr := d.db.GetLoader(home.LoaderID); lerr != nil || loader == nil || loader.Layout != loaders.LayoutDedicatedPositions {
		return nil, "", false
	}
	carrier, known := d.carrierPayloadFor(ret, retSteps, lastDropIndex(retSteps))
	if !known || carrier == "" {
		return nil, "", false
	}
	for _, m := range members {
		if m.Kind == loaders.HomeKindBuffer || homeAcceptsCarrier(m.PayloadCode, carrier, known) {
			spots = append(spots, m)
		}
	}
	return spots, carrier, true
}

// parkNoSlotParams is the wait a return parks under when its loader has no spot
// for it: the home it waits at, and the spots spotsThatTake names (a bare home
// with no part pinned among them is not taken; see spotsThatTake).
func (d *Dispatcher) parkNoSlotParams(ret *orders.Order, retSteps []resolvedStep, waitHome string) QueueParams {
	params := QueueParams{Destination: waitHome}
	if spots, _, ok := d.spotsThatTake(ret, retSteps, d.returnBoundFor(ret, retSteps)); ok {
		params.EmptyOneOf = spotNames(spots)
	}
	return params
}

// spotNames lists the spots' node names for an operator sentence or a record.
func spotNames(spots []store.LoaderPlacementMember) string {
	names := make([]string, 0, len(spots))
	for _, m := range spots {
		names = append(names, m.NodeName)
	}
	return strings.Join(names, ", ")
}

// noteSwapThroughBuffer records that a supply took another bin than FIFO's so
// its sibling's returning carrier can land (returnLiftFrom). A queued order makes
// its choices again every pass (asIntentKeeping), so it is written once: only
// while the stored plan does not already lift from the chosen spot.
func (d *Dispatcher) noteSwapThroughBuffer(order *orders.Order, picked string, passed *bins.Bin, why string) {
	if stored, ok := decodeSteps(order.StepsJSON); ok {
		for _, s := range stored {
			if s.Action == protocol.ActionPickup && s.Node == picked {
				return
			}
		}
	}
	from := "another spot"
	if passed.NodeName != "" {
		from = passed.NodeName
	}
	detail := fmt.Sprintf("supply lifts from %s rather than FIFO's bin %d on %s: %s", picked, passed.ID, from, why)
	log.Printf("dispatch: swap through a buffer: order %d %s", order.ID, detail)
	if err := d.db.RecordRecoveryAction("swap_through_buffer", "order", order.ID, detail, "system"); err != nil {
		log.Printf("dispatch: record swap_through_buffer for order %d: %v", order.ID, err)
	}
}

// setParkDestination commits set-down pl.at to node: in the plan this pass
// sends and the stored one (repoint, before the splice), and delivery_node with
// it when it is the plan's last drop. It does not make the order in-flight on
// its own: the claim later in the pass does (docs/bin-loader-unloader-architecture.md,
// "Parking at a dedicated loader").
func (d *Dispatcher) setParkDestination(order *orders.Order, pl placement, node, kind string) {
	i := pl.at
	if pl.steps[i].Node == node && (!pl.last || order.DeliveryNode == node) {
		return // already there — idempotent across scanner replays
	}
	if _, err := d.repoint(order, pl.steps, stepMove{at: i, action: protocol.ActionDropoff, node: node}, nil); err != nil {
		log.Printf("dispatch: place order %d set-down %d → %s: %v", order.ID, i, node, err)
		return
	}
	d.dbg("place: order %d set-down %d → %s (%s)", order.ID, i, node, kind)
}
