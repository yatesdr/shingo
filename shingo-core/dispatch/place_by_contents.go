package dispatch

import (
	"cmp"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Choosing a lifted carrier's drop by what it holds (dropByContents). A full
// goes where the claim for its part at that node sends it; an unfinished one
// too, unless the claim names a partial home; an empty off a line position goes
// to a kanban supporting that position when a slot takes it. Core owns the
// count, so Core decides; a carrier set down where it was lifted keeps its
// drop. It runs once the count is final, before the drop reaches the fleet: a
// staged leg's release (placeByContentsAtRelease), a plain move's planning
// (placeByContentsMove), the reserve pass for a lift with no wait ahead
// (placeByContentsAtReserve). The drop is the one that sets the carrier down
// for good (carrierSetDown).

// isUnfinished is the partial predicate: the carrier's part set, its count
// above 0 and below the part's capacity. Both defaults a count can hold (0, the
// standard pack) fall outside it.
func isUnfinished(payload string, count, capacity int) bool {
	return payload != "" && capacity > 0 && count > 0 && count < capacity
}

// carrierSetDown is the index of the dropoff that sets down for good the
// carrier the pickup at index p lifts: the next dropoff, followed through each
// lift of the plan's own bin there (protocol.TakesOwn). -1 when the plan drops
// nothing after p. line is the order's, for a plan from before the word.
// PIN: TestByContents_TheNextBinFromTheOldOnesMarketIsNotTheOldOne
func carrierSetDown(steps []resolvedStep, p int, line string) int {
	steps = plan.WithTakes(steps, line)
	next := func(from int, is func(s resolvedStep) bool) int {
		if i := slices.IndexFunc(steps[from:], is); i >= 0 {
			return from + i
		}
		return -1
	}
	for {
		d := next(p+1, func(s resolvedStep) bool { return s.Action == protocol.ActionDropoff })
		if d < 0 {
			return -1
		}
		p = next(d+1, func(s resolvedStep) bool { return s.Takes == protocol.TakesOwn && s.Node == steps[d].Node })
		if p < 0 {
			return d
		}
	}
}

// releasedSpan is the plan's [from, to) released at waitIndex: after the
// (waitIndex+1)th wait, up to the next one. Empty when there is no such wait.
func releasedSpan(steps []resolvedStep, waitIndex int) (from, to int) {
	seen := 0
	from = -1
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if from >= 0 {
			return from, i
		}
		seen++
		if seen == waitIndex+1 {
			from = i + 1
		}
	}
	if from < 0 {
		return 0, 0
	}
	return from, len(steps)
}

// liftOff is the index of the first pickup at node in steps[from:to], or -1.
func liftOff(steps []resolvedStep, node string, from, to int) int {
	for i := from; i < to && i < len(steps); i++ {
		if steps[i].Action == protocol.ActionPickup && steps[i].Node == node {
			return i
		}
	}
	return -1
}

// dropByContents is the one by-contents choice, every door's: where carrier b,
// lifted off liftNode and planned to current, goes by what it holds.
//
//   - A carrier set down at the node it was lifted from has not left (a
//     carry-over round trip, out to staging and back): its drop is its own.
//   - The other-part arm first (otherPartHome): a carrier aimed at another
//     part's outbound goes where its own part's claim at liftNode sends it.
//     That is the planned drop the arms after it ask about.
//   - Then the partial arm (partialHome: an unfinished carrier to its claim's
//     partial home), then the keeper arm (kanbanSlot: an empty off a line
//     position to a kanban that takes it).
//
// "" keeps the planned drop, and nothing stalls for want of any of them. why is
// for the door's log. count is the carrier's final count: the bin's at a release,
// the operator's at a move that declares one. asked is the planned drop as the
// order asked for it (authoredDrop): the group a slot was resolved from, else
// current. unread is the first read an arm failed on, whatever target is: a door
// keeps its drop for it, and homeOffers says it when nothing else is home.
func dropByContents(db *store.DB, pure *plan.Planner, order *orders.Order, b *bins.Bin, count int,
	liftNode, current, asked string, stated binresolver.BinTypeStatement) (target, why string, unread error) {
	if b == nil || current == liftNode {
		return "", "", nil
	}
	planned, plannedWhy, unread := otherPartHome(db, pure, order, b, liftNode, asked, stated)
	if planned == "" {
		planned = current
	}
	t, err := partialHome(db, pure, order, b, count, liftNode, planned, stated)
	unread = cmp.Or(unread, err)
	if t != "" {
		return t, fmt.Sprintf("leaves %s unfinished (%d of %s) — to its partial home", liftNode, count, b.PayloadCode), unread
	}
	t, err = kanbanSlot(db, pure, order, b, liftNode, planned)
	unread = cmp.Or(unread, err)
	if t != "" {
		return t, fmt.Sprintf("leaves %s empty — to its kanban,", liftNode), unread
	}
	if planned != current {
		return planned, plannedWhy, unread
	}
	return "", "", unread
}

// otherPartHome is the other-part arm: where a carrier aimed at another part's
// outbound goes instead, the outbound of the claim at liftNode for the
// carrier's own part (a concrete node as named, a group's free slot for this
// carrier). Keyed on the carrier and the drop, not the order's part: a cell
// left holding another style's carrier would otherwise send it to the outbound
// where it blocks the part that lives there. A drop that is nobody's outbound
// is left alone. "" when the carrier holds no part, is aimed home already, or
// the drop is no other part's outbound; and, logged, when no claim names its
// part, the claims disagree, or its home has no room.
func otherPartHome(db *store.DB, pure *plan.Planner, order *orders.Order, b *bins.Bin, liftNode, asked string,
	stated binresolver.BinTypeStatement) (target, why string, unread error) {
	if b.PayloadCode == "" || asked == "" {
		return "", "", nil
	}
	routes, err := db.ClaimOutboundsAt(liftNode)
	if err != nil {
		log.Printf("dispatch: claim outbounds at %s failed — order %d keeps its drop: %v", liftNode, order.ID, err)
		return "", "", err
	}
	own := routes[b.PayloadCode]
	if slices.Contains(own, asked) {
		return "", "", nil
	}
	aimedFor := ""
	for part, outs := range routes {
		if part != b.PayloadCode && slices.Contains(outs, asked) {
			aimedFor = part
			break
		}
	}
	if aimedFor == "" {
		return "", "", nil
	}
	switch len(own) {
	case 0:
		log.Printf("WARN: order %d lifts %s off %s, aimed at %s (the outbound for %s), and no claim at %s names %s "+
			"— it keeps its drop", order.ID, b.PayloadCode, liftNode, asked, aimedFor, liftNode, b.PayloadCode)
		return "", "", nil
	case 1:
	default:
		log.Printf("WARN: order %d lifts %s off %s, aimed at %s (the outbound for %s), and the claims at %s disagree "+
			"on where %s goes (%s) — it keeps its drop. Fix the claims: one node and part, one outbound.",
			order.ID, b.PayloadCode, liftNode, asked, aimedFor, liftNode, b.PayloadCode, strings.Join(own, ", "))
		return "", "", nil
	}
	home := own[0]
	why = fmt.Sprintf("holds %s, not %s — to its own claim's outbound,", b.PayloadCode, aimedFor)
	node, err := db.GetNodeByDotName(home)
	if err != nil || node == nil {
		log.Printf("WARN: the outbound %q of %s at %s does not resolve to a node — order %d keeps its drop",
			home, b.PayloadCode, liftNode, order.ID)
		return "", "", readFailure(err)
	}
	if node.NodeTypeCode != protocol.NodeClassNGRP {
		return node.Name, why, nil
	}
	if pure == nil {
		return "", "", nil
	}
	res, err := pure.StoreDestination(node, b.PayloadCode, stated, digAskerFor(order))
	if err != nil || res == nil || res.Node == nil {
		log.Printf("dispatch: %s has no room for bin %d of %s — order %d keeps its drop: %v",
			home, b.ID, b.PayloadCode, order.ID, err)
		return "", "", plan.Unanswered(err)
	}
	return res.Node.Name, why, nil
}

// partialHome is the partial arm: where an unfinished carrier of the claim at
// lineNode goes, a concrete home as named, a group home's free slot for this
// carrier. "" when the carrier is not unfinished, its claim names no home, or
// the home has no room (the carrier then keeps its authored drop and the log
// says why: a partial home is a preference, and a line must not stop for want
// of one).
func partialHome(db *store.DB, pure *plan.Planner, order *orders.Order, b *bins.Bin, count int,
	lineNode, current string, stated binresolver.BinTypeStatement) (string, error) {
	if b == nil || b.PayloadCode == "" {
		return "", nil
	}
	pl, err := db.GetPayloadByCode(b.PayloadCode)
	if err != nil || pl == nil || !isUnfinished(b.PayloadCode, count, pl.UOPCapacity) {
		return "", readFailure(err)
	}
	// CONTAINMENT FIRST. Where the line's claim routes a contained part to
	// containment, the carrier's drop is containment's (placeForContainment, at
	// planning), and an unfinished one is not set aside to be finished with
	// fresh parts. A failed read keeps the drop as well: the home is a
	// preference, containment is not.
	if contained, err := containedAt(db, lineNode, b.PayloadCode); err != nil || contained {
		if err != nil {
			log.Printf("dispatch: containment read for %s/%s failed — order %d keeps its drop: %v",
				lineNode, b.PayloadCode, order.ID, err)
		}
		return "", err
	}
	home, ambiguous, err := db.PartialHomeFor(lineNode, b.PayloadCode)
	if err != nil {
		log.Printf("dispatch: partial home read for %s/%s failed — order %d keeps its drop: %v",
			lineNode, b.PayloadCode, order.ID, err)
		return "", err
	}
	if ambiguous {
		log.Printf("WARN: partial home for %s/%s is ambiguous (claims disagree) — order %d keeps its drop. "+
			"Fix the claims: one node and part, one partial home.", lineNode, b.PayloadCode, order.ID)
		return "", nil
	}
	if home == "" {
		return "", nil
	}
	node, err := db.GetNodeByDotName(home)
	if err != nil || node == nil {
		log.Printf("WARN: partial home %q for %s/%s does not resolve to a node — order %d keeps its drop",
			home, lineNode, b.PayloadCode, order.ID)
		return "", readFailure(err)
	}
	if node.NodeTypeCode != protocol.NodeClassNGRP {
		return node.Name, nil
	}
	// Already going there: a replay, or a release after the move's planning.
	if cur, err := db.GetNodeByDotName(current); err == nil && cur != nil && cur.ParentID != nil && *cur.ParentID == node.ID {
		return cur.Name, nil
	}
	if pure == nil {
		return "", nil
	}
	res, err := pure.StoreDestination(node, b.PayloadCode, stated, digAskerFor(order))
	if err != nil || res == nil || res.Node == nil {
		log.Printf("dispatch: partial home %s has no room for bin %d (%d of %s) — order %d keeps its drop: %v",
			home, b.ID, b.UOPRemaining, b.PayloadCode, order.ID, err)
		return "", plan.Unanswered(err)
	}
	return res.Node.Name, nil
}

// kanbanSlot is the keeper arm: where an empty lifted off a line position goes
// when a kanban supporting that position takes it, "" when none does:
//   - empty (no part), not bare, lifted off a line position (IsLinePosition);
//   - a tote cart only as tops & bottoms or an empty at whole layers, and never
//     off a fed press's outside (IsFedOutside), whose count is exact only at lift;
//   - a cart of the kanban's loop lands whenever a slot admits it, whatever the
//     level (plan.Planner.ChoosePush); with no slot, the first of the kanban's
//     sources short of its type; with none, the planned drop stands.
//
// Kanbans are asked in KanbansSupporting's order. Reads happen only for an
// empty off a line position.
func kanbanSlot(db *store.DB, pure *plan.Planner, order *orders.Order, b *bins.Bin, liftNode, current string) (string, error) {
	if b == nil || pure == nil || liftNode == "" {
		return "", nil
	}
	state := b.CarrierState()
	tote := protocol.IsToteType(b.TotesPerLayer)
	switch {
	case state == protocol.CarrierLoaded, state == protocol.CarrierBare:
		return "", nil
	case tote && state != protocol.CarrierTopsAndBottoms && state != protocol.CarrierEmpty:
		return "", nil // a leftover or an unverified cart: the card decides
	}
	if line, err := db.IsLinePosition(liftNode); err != nil || !line {
		if err != nil {
			log.Printf("dispatch: is %s a line position — order %d keeps its drop: %v", liftNode, order.ID, err)
		}
		return "", err
	}
	if tote {
		if outside, err := db.IsFedOutside(liftNode); err != nil || outside {
			if err != nil {
				log.Printf("dispatch: is %s a fed outside — order %d keeps its drop: %v", liftNode, order.ID, err)
			}
			return "", err
		}
	}
	ids, err := db.KanbansSupporting(liftNode)
	if err != nil {
		log.Printf("dispatch: kanbans of %s — order %d keeps its drop: %v", liftNode, order.ID, err)
		return "", err
	}
	if len(ids) == 0 {
		return "", nil
	}
	cur, _ := db.GetNodeByDotName(current)
	var unread error
	for _, id := range ids {
		// Already going there: a replay, or a release after the move's planning.
		if cur != nil && cur.ParentID != nil && *cur.ParentID == id {
			return cur.Name, nil
		}
		c := pure.ChoosePush(plan.PushAsk{Group: &nodes.Node{ID: id, Name: "kanban " + strconv.FormatInt(id, 10)}, Source: liftNode,
			Stated: binresolver.KnownCarrier(b), Asker: digAskerFor(order)})
		switch {
		case c.Applies && c.Slot != nil:
			return c.Slot.Name, nil
		case c.Applies && !c.RoomOnly:
			unread = cmp.Or(unread, c.Err)
		}
	}
	return "", unread
}

// readFailure is a lookup's error when the read failed, nil when it found nothing.
func readFailure(err error) error {
	if plan.ReadFailed(err) {
		return err
	}
	return nil
}

// containedAt reports whether payloadCode is contained and lineNode's claim
// routes it to containment: the case where containment, not the partial home,
// owns the carrier's drop. Two claims disagreeing about the route read as
// routed (placeForContainment then leaves the leg alone and warns).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containedAt(db *store.DB, lineNode, payloadCode string) (bool, error) {
	active, err := db.PayloadContainmentActive(payloadCode)
	if err != nil || !active {
		return false, err
	}
	_, containment, ambiguous, err := db.ContainmentRouteForNode(lineNode)
	if err != nil {
		return false, err
	}
	return containment != "" || ambiguous, nil
}

// placeByContentsAtRelease re-points, in the order's stored plan, the drop of
// the carrier the segment released at waitIndex lifts off the order's line to
// where it goes by what it holds (dropByContents), moving the order's slot
// hold with it. The plan is spliced and the robot stands at the released wait,
// so the rest of the route is planned again from there (repoint): the waits
// spliced for the old drop do not survive it. It reports whether the plan
// changed; the caller re-reads the plan and splits its segment again.
func (d *Dispatcher) placeByContentsAtRelease(order *orders.Order, steps []resolvedStep, waitIndex int) bool {
	line := order.ProcessNode
	if line == "" {
		return false
	}
	from, to := releasedSpan(steps, waitIndex)
	p := liftOff(steps, line, from, to)
	if p < 0 {
		return false
	}
	f := carrierSetDown(steps, p, line)
	if f < 0 {
		return false
	}
	b := d.binStandingAt(line)
	if b == nil {
		return false
	}
	target, why, _ := dropByContents(d.db, d.planner.pure, order, b, b.UOPRemaining, line, steps[f].Node,
		authoredDrop(steps[f]), d.carriedType(order, f))
	if target == "" || target == steps[f].Node {
		return false
	}
	return d.repointAtRelease(order, steps, from, f, b, target, why)
}

// repointAtRelease moves step f's drop to target at a release: the slot hold
// first (refused, nothing moves), then the plan and the rest of the route
// (repoint, from the released wait), then the old drop's hold goes. A route
// the splice refuses keeps the planned drop and gives the new hold back. why
// is the caller's reason (dropByContents), said in the log.
func (d *Dispatcher) repointAtRelease(order *orders.Order, steps []resolvedStep, from, f int, b *bins.Bin, target, why string) bool {
	was := steps[f].Node
	tn, err := d.db.GetNodeByDotName(target)
	if err != nil || tn == nil {
		return false
	}
	if err := d.holdDrop(tn, order.ID); err != nil {
		log.Printf("dispatch: order %d keeps its drop at %s: %v", order.ID, was, err)
		return false
	}
	inside, err := d.laneAt(steps, from)
	if err == nil {
		_, err = d.repoint(order, steps, stepMove{at: f, action: protocol.ActionDropoff, node: target},
			&spliceFrom{at: from, inside: inside})
	}
	if err != nil {
		d.giveBackSlot(tn, order.ID)
		log.Printf("dispatch: order %d keeps its drop at %s (bin %d %s %s): %v", order.ID, was, b.ID, why, target, err)
		return false
	}
	if fn, err := d.db.GetNodeByDotName(was); err == nil && fn != nil {
		if err := d.db.ReleaseSlotClaim(fn.ID, order.ID); err != nil {
			log.Printf("dispatch: release order %d's hold on %s after the re-point: %v", order.ID, was, err)
		}
	}
	log.Printf("dispatch: order %d: bin %d %s %s instead of %s", order.ID, b.ID, why, target, was)
	return true
}

// holdDrop holds n for the order's drop: the slot reserved, then claimed,
// given back when the claim is refused. Its callers are the two doors that
// move a drop after the splice, repointAtRelease and the redirect (holdHome).
func (d *Dispatcher) holdDrop(n *nodes.Node, orderID int64) error {
	if err := d.db.ReserveSlot(n.ID, orderID); err != nil {
		return fmt.Errorf("slot %s is held: %w", n.Name, err)
	}
	if err := d.db.ConfirmSlotClaim(n.ID, orderID, nil); err != nil {
		d.giveBackSlot(n, orderID)
		return fmt.Errorf("slot %s refused the claim: %w", n.Name, err)
	}
	return nil
}

// giveBackSlot drops the hold a refused re-point took on n: the claim, and
// the reservation with it (ReleaseSlotClaim takes both).
func (d *Dispatcher) giveBackSlot(n *nodes.Node, orderID int64) {
	if err := d.db.ReleaseSlotClaim(n.ID, orderID); err != nil {
		log.Printf("dispatch: slot %s: give back order %d's hold after a refused re-point: %v", n.Name, orderID, err)
	}
}

// laneAt is the gated lane the robot is in when it reaches step from: the
// lane of the wait it stands at in front of it (steps[from-1]), 0 for a wait
// at a node in no lane (a line, a staging spot) or at none.
func (d *Dispatcher) laneAt(steps []resolvedStep, from int) (int64, error) {
	if from <= 0 || from > len(steps) {
		return 0, nil
	}
	w := steps[from-1]
	if w.Action == protocol.ActionWait && w.WaitKind == WaitKindLane {
		return w.WaitLane, nil
	}
	lane, err := d.laneOfStep(w.Node)
	if err != nil || lane == nil {
		return 0, err
	}
	return lane.ID, nil
}

// placeByContentsAtReserve is the door for a lift with no wait ahead of it (the
// tooling evac), which no release can divert: once the reserve has bound the
// removal pickup's bin, its drop goes by what the bin holds. A pending slot
// reservation at the chosen slot is taken first (refused: the planned drop
// stands); then the plan's drop is re-pointed and the slot reconcile re-run,
// which keeps that reservation and releases the planned one. The plan is marked
// re-anchored for the caller to persist; the order's bin is written with it, so
// the keeper counts the carrier coming.
func (d *Dispatcher) placeByContentsAtReserve(order *orders.Order, plan *ComplexPlan, assigned []reservedPickup) {
	line := order.ProcessNode
	steps := plan.ResolvedSteps
	if line == "" {
		return
	}
	p := liftOff(steps, line, 0, len(steps))
	if p < 0 || waitBefore(steps, p) {
		return
	}
	f := carrierSetDown(steps, p, line)
	if f < 0 {
		return
	}
	var bound int64
	for _, rp := range assigned {
		if rp.stepIndex == p {
			bound = rp.binID
		}
	}
	if bound == 0 {
		return
	}
	b, err := d.db.GetBin(bound)
	if err != nil || b == nil {
		return
	}
	from := steps[f].Node
	target, why, _ := dropByContents(d.db, d.planner.pure, order, b, b.UOPRemaining, line, from, authoredDrop(steps[f]),
		binresolver.KnownCarrier(b))
	if target == "" || target == from {
		return
	}
	tn, err := d.db.GetNodeByDotName(target)
	if err != nil || tn == nil {
		return
	}
	if err := d.db.ReserveSlot(tn.ID, order.ID); err != nil {
		log.Printf("dispatch: slot %s is held — order %d keeps its drop at %s: %v", target, order.ID, from, err)
		return
	}
	prev := steps[f]
	steps[f].Node, steps[f].Group, steps[f].Vacate = target, "", nil
	if out, err := d.allocator.reserveComplexSlots(order, steps, d.db); err != nil || out != reserveComplete {
		steps[f] = prev
		if _, rerr := d.allocator.reserveComplexSlots(order, steps, d.db); rerr != nil {
			log.Printf("dispatch: order %d: restore its slot holds after a refused re-point: %v", order.ID, rerr)
		}
		log.Printf("dispatch: order %d: the slot reconcile refused the re-point to %s — it keeps its drop at %s: %v",
			order.ID, target, from, err)
		return
	}
	plan.Repointed = true
	// The order's carts are written with the re-pointed plan: every cart this
	// reserve holds, by its pickup.
	claimedAt := make(map[int]int64, len(assigned))
	for _, rp := range assigned {
		claimedAt[rp.stepIndex] = rp.binID
	}
	rows := orders.CartRows(onPlan(order, steps), claimedAt)
	if err := d.db.ReplaceOrderBins(order.ID, rows); err != nil {
		log.Printf("dispatch: order %d: record its carts after the re-point of bin %d: %v", order.ID, b.ID, err)
	} else {
		order.Carts = cartsOf(rows)
	}
	log.Printf("dispatch: order %d: bin %d %s %s instead of %s (at its reserve: it lifts with no wait ahead)",
		order.ID, b.ID, why, target, from)
}

// waitBefore reports whether a wait stands ahead of step p in the plan: the
// lift then has a release to be diverted at.
func waitBefore(steps []resolvedStep, p int) bool {
	for i := 0; i < p && i < len(steps); i++ {
		if steps[i].Action == protocol.ActionWait {
			return true
		}
	}
	return false
}

// binStandingAt is the one bin at a node, or nil when there is none or more
// than one (the divert then has no single carrier to speak for).
func (d *Dispatcher) binStandingAt(node string) *bins.Bin {
	n, err := d.db.GetNodeByDotName(node)
	if err != nil || n == nil {
		return nil
	}
	bs, err := d.db.ListBinsByNode(n.ID)
	if err != nil || len(bs) != 1 {
		return nil
	}
	return bs[0]
}

// placeByContentsMove is the plain move's door, after the pick: a move off a
// line goes where its carrier goes by what it holds (dropByContents), by the
// count the operator declared on it (the Material page's release, the manual
// empty), else by the bin's own. The move names its own source, the line.
// Returns the chosen node, or nil to keep the authored destination. A move
// that names its bin was already asked before the gate (byContentsDrop), and
// is asked here again only when it declares a count of its own.
func (s *PlanningService) placeByContentsMove(order *orders.Order, pick SourceResult) *nodes.Node {
	b := pick.Bin
	if b == nil || order.SourceNode == "" {
		return nil
	}
	count := b.UOPRemaining
	if order.RemainingUOP != nil {
		count = *order.RemainingUOP
	}
	target, why, _ := dropByContents(s.db, s.pure, order, b, count, order.SourceNode, order.DeliveryNode, order.DeliveryNode,
		binresolver.KnownCarrier(b))
	if target == "" || target == order.DeliveryNode {
		return nil
	}
	tn, err := s.db.GetNodeByDotName(target)
	if err != nil || tn == nil {
		return nil
	}
	if blocked, block := CheckDropoffCapacity(s.db, tn.Name, order.ID); blocked {
		log.Printf("dispatch: %s has no room (%s) — move %d keeps its drop at %s",
			tn.Name, block.Cause, order.ID, order.DeliveryNode)
		return nil
	}
	log.Printf("dispatch: move %d: bin %d %s %s instead of %s", order.ID, b.ID, why, tn.Name, order.DeliveryNode)
	return tn
}

// byContentsDrop is a move for one cart (b, as the door read it), asked before
// the capacity gate so the gate asks about the drop the carrier will take
// (decideTransport): the cart's by-contents drop, by the count declared on the
// move else the cart's own, nil to keep the authored destination. It writes
// nothing; the chosen node rides the decision to applyTransport.
func (s *PlanningService) byContentsDrop(order *orders.Order, b *bins.Bin) (*nodes.Node, string) {
	if b == nil || order.SourceNode == "" {
		return nil, ""
	}
	count := b.UOPRemaining
	if order.RemainingUOP != nil {
		count = *order.RemainingUOP
	}
	target, why, _ := dropByContents(s.db, s.pure, order, b, count, order.SourceNode, order.DeliveryNode, order.DeliveryNode,
		binresolver.KnownCarrier(b))
	if target == "" || target == order.DeliveryNode {
		return nil, ""
	}
	tn, err := s.db.GetNodeByDotName(target)
	if err != nil || tn == nil {
		return nil, ""
	}
	return tn, fmt.Sprintf("bin %d %s %s instead of %s", b.ID, why, tn.Name, order.DeliveryNode)
}
