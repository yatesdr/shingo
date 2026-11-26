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

// loader_place.go — the PARK side of the dedicated home loader, the inverse of the
// source side (plan/finder.go, sourceFromDedicatedLoader). Every set-down a trip
// makes at a member of a dedicated-positions loader is placed here: on the spot the
// trip names when that spot will be clear, else on another free home pinned to the
// cart's part, else on a free buffer slot (home_kind='buffer', the M1
// representation the source side already pools), else on the spot a partner's
// committed lift empties, else the order waits. Source and park use the SAME Core
// representation, so a parked partial is re-sourced by the same pool and the loop
// closes end-to-end.
//
// ONE WALK, ONE QUESTION (brief J J3, 2026-11-26). placeForDedicatedLoader walks a
// trip's set-downs in plan order and asks each one at a member the same question; a
// set-down that is not at a member is never touched. It reads no trip role and no
// wait. Five branches did this before, each answering a narrower question: Pattern
// A (a leg with no wait lifted at a home had its drop moved back onto that home),
// Pattern B (the last drop, split by a role guess with a wait proxy behind it), the
// earlier-drop pass, its own-lift guard, and the drain. Between them they set a
// backfill back on the home it lifted from (B23), sent a part change's old cart
// onto an occupied home (B24), and parked a 1-Robot Swap's spent cart in a buffer
// although its own trip had emptied its home (TestLoaderPark_EveryBuilderLeg).
//
// At a member, set-down i:
//  1. the cart is the one that step carries (carrierPayloadFor), not the
//     trip's first lift;
//  2. a pinned home takes a cart of its part only (homeAcceptsCarrier), else
//     placeMismatchedCarrier;
//  3. the spot is clear when the slot book at step i leaves nothing there (this
//     trip's own earlier lifts credited), or leaves one cart the live swap
//     sibling's plan lifts there (spotClearAt). No stamp is written for that
//     credit;
//  4. and no other order holds the spot or is in flight to it;
//  5. else placeForLoader: another free home of the part, a free buffer the trip
//     does not already set down at, the vacated slot (last drop only), else WAIT.
//
// THE LAST BRANCH IS A WAIT. No code in dispatch/ reads bin_loaders.outbound_dest,
// and a produce loader has none to read: fulls leave by order, not to a configured
// pool. A set-down with nowhere to go QUEUES the order (CauseLoaderParkNoSlot), and
// the scanner places it again every pass until a home or buffer frees. It used to be
// dispatched onto the occupied home, which delivered two carriers onto occupied
// homes at SMN_016 and SMN_035 on 2026-08-26 and faulted AMR-10 at SMN_034 on
// 2026-09-25.
//
// BEFORE THE WAIT, THE VACATED SLOT. A member — home or buffer — whose only bin the
// partner's committed lift takes first is a destination too, for the plan's last
// drop (placeVacated, vacated_slot.go). SPR 2026-09-28, pairs 7060/7061 and
// 7062/7063: the supply was widened onto a buffer partial, every buffer was full,
// and the return parked every pass beside the buffer being emptied. It is the one
// place the park writes a stamp, and Core's release hold keeps the drop until the
// lift is real (vacate_hold.go).
//
// LOCUS — Core is the single authority. The Edge authors each set-down at the node
// its claim names and holds no authoritative bin-landing record; Core moves it here,
// in the plan the pass sends and the stored one (setParkDestination, through
// repoint), so the create carries it. Divergence-free.
//
// NEVER-2N — the park's placement MUST consult the Core in-flight authority (the
// SAME order-truth restock gates on, the in-flight delivery-node counts /
// planning_service.go's CheckDropoffCapacity) — NEVER a bespoke count. Committing
// DeliveryNode=home does NOT by itself make this order in-flight: in-flight means
// holding a claimed bin (orders.InFlightForDropoffSQL), and placement runs before
// the sources are claimed. The order becomes in-flight to the home when its claim
// lands later in the same pass, so a later restock's own gate sees it and yields —
// and a pair that parks after placing gives the claim back and is not in-flight
// again until it next claims. If a restock got there first, this read sees it and
// yields to buffer. A lost race requeues (scanner replay), the same contract every
// dropoff has. Do NOT add ClaimSlot here.
//
// THE SPOT IS ASKED AT ITS STEP; A BUFFER IS ASKED NOW. The spot a set-down names is
// read through the slot book (plan.BinsAtStep): a cart this trip lifts there first
// is gone by the time the robot sets down, and so is one its live sibling's plan
// lifts there. A buffer the walk falls back to takes the full CheckDropoffCapacity:
// a buffer legitimately holds a parked partial, so its occupancy is real and must
// block.
//
// ANOTHER ORDER'S RESERVATION OR HARD CLAIM takes a member out at every choose
// point, as it does for every other chooser: the claim door refuses it, so
// picking it held the order at the door on every pass, and on a member with no
// door (neither storage-classed nor exclusive) the order was dispatched onto it.
// It is read once per set-down, for the whole loader (LoaderMembersForPlacement,
// from nodes.SlotHeldByStrangerSQL). A live order that only NAMES a member is
// not a hold here: for a loader the first to claim goes (CheckDropoffCapacity),
// see the 2026-08-26 chain at spotClearAt.
//
// AND BEFORE ANY OF THAT, THE PAYLOAD QUESTION. Everything above answers "is there
// room?"; a pinned home also asks "room for WHAT?". Every set-down at a pinned home
// checks its cart against bin_loader_homes.payload_code first (homeAcceptsCarrier),
// because a home can be genuinely, physically empty and still be the wrong place
// for the bin in hand — which is exactly how a 74871 carrier reached SMN_029, pinned
// 63145, on 2026-09-03 and held it for 11h24m. A mismatch routes to the carrier's
// OWN home, else a buffer (placeMismatchedCarrier). This is a BACKSTOP, not the
// cause: the destination is authored on the Edge from the style being requested
// rather than the carrier being lifted, and that is fixed there. Core is simply the
// only place that holds both facts at once, so it is the only place the question
// can be asked.

// placeForDedicatedLoader places every set-down of the trip that is at a member of
// a dedicated-positions loader, in plan order (see the header). It returns the
// member a set-down must WAIT for, or "" when each has somewhere to go; the caller
// queues the order rather than dispatching it (complex_dispatch.go), and the
// scanner asks again every pass. A set-down placed on an earlier pass is asked
// again where it now points, so it stays there while that spot is clear
// (TestVacatedSlot_P14b_OrdinaryBufferPlacementStaysSticky).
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

// placeSetDown asks set-down i the park's one question (the header's five
// points), and returns the member it must wait for, or "".
//
// SAY WHICH ARM, ALWAYS. setParkDestination is idempotent and silent when the
// set-down already points where it is placed, so the outcome alone shows only the
// moves; a sim A/B of this decision once came out unreadable because both arms
// looked alike. Each arm says itself in the debug log.
func (d *Dispatcher) placeSetDown(order *orders.Order, steps []resolvedStep, i int, last bool, pc *pairPass) (waitAt string) {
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
	// PAYLOAD BEFORE ROOM, because every arm below only answers "is there room?"
	// and room is not the question a pinned home asks. Springfield, 2026-09-03
	// 01:40:40: a SYN-PART09A.06 carrier parked on SMN_029, pinned SYN-PART03H.10,
	// though every check passed: the home read clear because the carrier on it was
	// this swap's own supply bin, already being lifted. It sat there 11h24m while
	// lineside 63145 drained 286 → 152 with no refill creatable.
	if !homeAcceptsCarrier(m.PayloadCode, pl.cart, pl.known) {
		return d.placeMismatchedCarrier(order, n.Name, pl)
	}
	if m.HeldByStranger {
		d.dbg("place: order %d set-down %d at %s: held by another order's reservation or hard claim",
			order.ID, i, n.Name)
		return d.placeForLoader(order, n.Name, pl)
	}
	if !d.spotClearAt(order, steps, i, n.Name, pc) {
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
	return ""
}

// spotClearAt reports whether member node will be empty when set-down i reaches
// it (point 3 of the header): the slot book at step i (plan.BinsAtStep: what
// stands there now, less the carts this trip's own earlier pickups there take)
// leaves nothing, or leaves one cart the live swap sibling's plan lifts there.
//
// THE SIBLING'S LIFT IS CREDITED FROM ITS PLAN, NOT FROM A CLAIM OR A STAMP. The
// 2026-08-26 chain (SMN_016, SMN_035): a return asked its home now, saw the
// carrier its sibling was 83 s from lifting, yielded to a buffer and left the home
// unclaimed; the replenishment loop filled it 3.8 s after it cleared, and the
// return came home hours later to an occupied home and evicted its record
// (TestSpringfieldIncident_ReturnHoldsHome_ReplenishYields). The sibling comes from
// the pair pass, else the database (swapSiblingPlan), so one committed a pass
// earlier still counts (TestLoaderPark_TheBriefsRows, the refused-and-resent rows).
// No stamp is written for it: on a two-robot line through its home the fleet
// manager sequences the two robots (the owner, 2026-11-25), and a stamp here would
// turn on Core's release hold and arm Y's sibling hold together and wedge the pair
// (brief G, B3 test 3).
//
// A terminal sibling credits nothing: had it lifted the cart, the spot would read
// empty. A sibling's pickup that re-collects a cart it set down there itself
// empties nothing (plan.PartnerLiftsResident), and a cart another order holds is
// not the one it lifts.
//
// FAILS CLOSED: an unreadable slot book or sibling reads as not clear, which sends
// the set-down on to the buffers.
func (d *Dispatcher) spotClearAt(order *orders.Order, steps []resolvedStep, i int, node string, pc *pairPass) bool {
	remaining, _, err := plan.BinsAtStep(d.db, order.ID, steps, i, node)
	if err != nil || len(remaining) > 1 {
		return false
	}
	if len(remaining) == 0 {
		return true
	}
	sib, sibSteps, ok := d.swapSiblingPlan(order, pc)
	if !ok || protocol.IsTerminal(sib.Status) {
		return false
	}
	if c := remaining[0]; c.ClaimedBy != nil && *c.ClaimedBy != sib.ID {
		return false
	}
	for k, s := range sibSteps {
		if s.Action == protocol.ActionPickup && s.Node == node && plan.PartnerLiftsResident(sibSteps, k, node) {
			return true
		}
	}
	return false
}

// carrierPayloadFor reports the payload of the cart set-down i carries, and
// whether it could be read at all. The two returns are not interchangeable: ""
// with known=true is an empty carrier, which is a real and common answer; ""
// with known=false means the question could not be answered and the caller
// must not act on it.
//
// THE CART OF THE STEP, NOT THE TRIP'S FIRST LIFT (brief J J3). A trip can
// carry more than one cart: a 1-Robot Swap's part change lifts the new part's
// full first and sets the line's old cart down on its home last. Read as the
// first lift's cart, the old cart was another part's, and the park sent a cart
// that belongs on its home through the mismatch arm and said so in a WARN
// (TestLoaderPark_TheCartOfTheStep).
//
// TWO SOURCES, IN THIS ORDER, AND THE SECOND IS THE ONE THAT MATTERS.
// The order's row for the cart this step sets down (its carts, by drop step)
// is the direct answer but it is usually absent here: prepareComplexSteps runs
// BEFORE reserveComplexSources in prepareComplexHand (complex_dispatch.go), so
// at placement time the bin is resolved but not yet claimed. That is not a
// defect to route around: placement is a resolution-time read on purpose, so
// the swap supply leg is never gated. It just means the row cannot be the only
// source.
//
// So the fallback is the physical one: what stands on the node of the lift
// that first picked this cart up (liftOrigin), traced back through the trip's
// own set-downs and re-collects.
//
// EXACTLY ONE OCCUPANT, or unknown. Zero means the cart is not there (in
// transit, or a plan this function does not understand) and more than one
// means the node is in a state where "the carrier" does not name anything.
// Both are honest "cannot say" answers, and homeAcceptsCarrier treats them as
// such.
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

// homeAcceptsCarrier reports whether a home may take this carrier.
//
// FAILS OPEN, DELIBERATELY, on all three of its "I do not know" inputs, because
// every one of them is also the shape of an ordinary correct park:
//
//   - homePin == "": a buffer, or an unassigned position. Takes anything, and
//     always has.
//   - !known: the carrier could not be read. Refusing here would divert legs on
//     an unread fact, which trades a rare wrong park for a common wrong one.
//   - carrierPayload == "": a SPENT carrier, whose payload is cleared on
//     release. This is the single most common return in the plant and its home
//     is exactly where it belongs. Diverting these would send every swap return
//     to buffer and exhaust the pool within a shift — see placeForLoader's WARN,
//     which already fires at Springfield without any help from this function.
//
// The one case it refuses is the one it was written for: a carrier that is known
// to hold something, and that something is not what this home is for.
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
// pointed at: to its OWN home when that home is free, else on to placeForLoader.
//
// ITS OWN HOME FIRST, not straight to buffer. Buffer is where a carrier goes
// when nothing better is available, and it leaves a bin somebody has to move
// again later; the Springfield carrier's own home (SMN_031) was occupied that
// night, but on the FIRST attempt of the same swap — the one that was cancelled
// — the Edge had authored exactly that destination and Core's buffer fallback
// handled it correctly. Sending a mismatched carrier home is therefore not a new
// behaviour, it is the behaviour the cancelled leg would have had.
//
// LOUD IN BOTH ARMS. A mismatch means two parts of the system disagreed about
// what is on a cell, and that is worth a line whether or not the recovery was
// clean — the recovery hides the disagreement, which is how this one survived a
// full shift.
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

// placeForLoader is where set-down pl.at goes when the spot it names cannot take
// it (point 5 of the header): another free home of the cart's part, else a free
// buffer the trip does not already set down at, in member order, else, for the
// plan's last drop, the member a partner's committed lift empties
// (placeVacated). With none it returns homeName, the spot found unable to take
// the cart, and the caller queues the order: it WAITS.
//
// ANOTHER HOME OF THE CART'S PART BEFORE A BUFFER (brief H): a loader may pin
// one part on two homes (plantspec HomeOf), and the cart belongs on either; a
// buffer is the fallback, and a cart parked there waits to be moved again. The
// part is the cart's own, or the order's when the cart is empty or cannot be
// read, as an empty belongs on its part's home (homeAcceptsCarrier). The wait's
// sentence has always named such a home as a spot to empty (spotsThatTake);
// this is what makes that true (TestLoaderPark_TheBriefsRows, the two-homes
// rows).
//
// A BUFFER ONE OF THE TRIP'S OTHER SET-DOWNS TAKES IS NOT FREE for this one: the
// gate reads the node now and does not count the asker's own drops
// (TestLoaderPlacementPicks, "the plan's last drop on the first buffer").
//
// The members come from the set-down's one read of the loader
// (LoaderMembersForPlacement), which also says whether another order holds each
// one by reservation or hard claim. A held home or buffer is skipped like a
// full one.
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
	// WAIT: the only destination left is the spot just found unable to take the
	// cart. This used to dispatch anyway, and both outcomes were bad: if the robot
	// reported arrival, PlaceBinTx evicted the occupant's RECORD to _TRANSIT while
	// the carrier stayed put (SMN_016 and SMN_035, 2026-08-26); if it could not
	// lower, it stood at the home holding its bin until someone cancelled it
	// (Springfield order 6985, 2026-09-25: AMR-10 faulted 60011 at SMN_034, which
	// held a full carrier, while SMN_0012 had been free for seventeen minutes).
	// The caller queues the order instead, and the scanner re-runs this placement
	// every pass, so the first home or buffer that frees takes it.
	//
	// Waiting cannot recreate the 2026-08-31 reverted attempt. That one gated a
	// leg whose only option was its home, so a queued leg — invisible to the
	// replenishment yield because it holds no claim — let the loop refill the home
	// and then waited on the refill forever. Here the wait ends at another home of
	// the part or ANY free buffer as well as the home, and a return whose home is
	// free (or holds only the cart its live sibling lifts) never reaches this
	// branch at all.
	//
	// VACATED, BEFORE THE WAIT, for the plan's last drop: a member of this loader
	// — home or buffer — whose only bin the partner's committed lift takes first
	// (vacated_slot.go). SPR 2026-09-28, pairs 7060/7061 and 7062/7063: the supply
	// was widened onto a buffer partial, every buffer was full, and the return
	// parked on its home every pass while the buffer it needed was the one being
	// emptied.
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
// destination, whoever is emptying it. It is the one place the park writes a
// stamp.
func (d *Dispatcher) placeVacated(order *orders.Order, homeName string, pl placement) bool {
	f := pl.at
	for _, m := range pl.members {
		if m.HeldByStranger || (m.Kind != loaders.HomeKindBuffer && !homeAcceptsCarrier(m.PayloadCode, pl.cart, pl.known)) {
			continue
		}
		st := d.vacatedFor(order, pl.steps, f, m.NodeName, pl.pc)
		if st == nil || !d.noOtherInFlight(m.NodeName, order) {
			continue
		}
		d.setParkDestination(order, pl, m.NodeName, "vacated")
		pl.steps[f].Vacate = st
		pl.steps[f].Anchor = homeName
		d.persistStepStamp(order, f, st, homeName)
		logVacated(order, st, "loader park")
		return true
	}
	return false
}

// placeForContainment is quality containment's divert (v100): when a payload's
// containment flag is ACTIVE in Core, an FG-bound delivery leg of that payload
// re-points to the producing claim's containment_destination instead of the
// claim's ordinary OutboundDestination.
//
// ── WHY CORE, WHY HERE ────────────────────────────────────────────────────
// The Edge authors the removal leg with the FG drop already named, but the
// containment decision is QUALITY-CRITICAL state: a stale Edge-side copy of
// the flag could deliver a contained bin to FG, which is the exact escape the
// feature exists to prevent. Core is the single authority (the same LOCUS
// rule the loader park runs on): the flag lives in Core, the divert rides
// Core dispatch, and the re-point reaches the fleet through the one writer
// the park uses (repoint), in the plan this pass sends.
//
// ── SCOPE, THREE WAYS ─────────────────────────────────────────────────────
//   - Payload-keyed: only the payload flag gates the divert here. A held BIN
//     does not need this hook — its containment move is created explicitly by
//     the station action the moment it is held, while the bin is standing at
//     the produce node.
//   - Claim-scoped: the lookup keys on the order's ProcessNode (the producing
//     node), takes the mirrored claim that DECLARES a containment route, and
//     diverts only the carrier the order lifts there (containedSetDown), when
//     its drop as asked for (authoredDrop) IS that claim's outbound
//     destination. Swap returns, changeover evac legs and supermarket refills
//     drop somewhere else and pass through untouched — diverting a swap's
//     return would strand the supermarket home and stall the whole cell.
//   - Fail-closed on capacity, fail-open on read: a FULL containment node
//     parks the order (queue, waiting_for_slot, containment-capacity) rather
//     than letting the bin continue to FG — a contained payload must not
//     reach FG because containment ran out of room. A DATABASE READ ERROR,
//     on the other hand, logs and lets the order through: the scanner
//     re-evaluates every tick, the read is a PK lookup on a tiny table, and
//     parking the line on a flaky read trades a bounded quality risk for an
//     unbounded production one. The asymmetry is deliberate and recorded
//     here because the next person will look for it.
//
// Ambiguous route (two claims on one node disagreeing about containment) and
// a containment destination that does not resolve to a node both WARN and
// leave the leg alone — misconfiguration is visible, not guessed. A GROUP
// destination is the expected multi-spot shape: the divert re-points to the
// group and the NGRP resolution spreads across its free children, parking on
// full; only a CONCRETE node's capacity gate parks here.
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
	// A GROUP is the expected shape for a containment area with several spots:
	// the re-pointed dropoff names the group, and the pass stops, so the next
	// pass's group re-resolve (prepareComplexSteps) spreads bins across its free
	// children and parks the order on ngrp-full — so for a group the local
	// capacity gate is deliberately SKIPPED: capacity is the group resolver's
	// business. A concrete node keeps the gate: a full containment node parks
	// the order here, fail-closed.
	//
	// Another order's reservation or hard claim on the concrete node parks it
	// too, asked first: the claim door refuses a slot another order holds. An
	// unreadable answer parks, as an unreadable capacity read does.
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
func containedSetDown(order *orders.Order, steps []resolvedStep) int {
	if order.ProcessNode == "" {
		return -1
	}
	p := liftOff(steps, order.ProcessNode, 0, len(steps))
	if p < 0 {
		return -1
	}
	return carrierSetDown(steps, p)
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
// (placeForContainment, at dispatch) and the plain move (decideTransport, at
// planning): the node the press's carrier, asked for at final, goes to instead,
// nil to keep it. It diverts only when the order's payload is contained, the
// claim at the order's process node declares a containment route, final IS
// that claim's outbound destination as the order asked for it (a group, when
// the claim's outbound is one), and the containment destination resolves to a
// node. A failed read, an ambiguous route and a destination that does not
// resolve keep the drop and say so (fail-open on read; misconfiguration is
// visible, not guessed). An order that names no process node has no claim to
// read the route from and keeps its drop. It writes nothing.
//
// A DESTINATION INSIDE A GROUP PARKS. memberOf is the group when the
// containment destination is a member of one (a lane slot, or another child of
// a group): the group picks the spot, so a carrier sent to the member can land
// at another one, and the arrival hold, which matches the destination's own
// subtree (store.StampContainmentArrival), misses it. The caller parks the
// order: it is not sent to the member, and the contained part does not go on to
// FG. A failed read of the group diverts as before (fail-open on read).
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

// returnLiftFrom is asked for a swap's SUPPLY leg before its bin is chosen: the
// position nodes it may lift from so its sibling's returning carrier has
// somewhere to land, or nil for no restriction (plan.Need.LiftFrom).
//
// THE TWO DECISIONS ARE ONE. The supply's bin was chosen first, FIFO over the
// loader's homes and buffers, and the return was placed after it: its home, a
// free buffer, then the spot the supply just emptied when that spot takes the
// carrier (placeVacated). The first could leave the second nowhere, because a
// pinned home the supply empties does not take another part's carrier. So the
// return is asked first.
//
// nil, and the pick is plain FIFO, when this leg has no live sibling whose last
// set-down is at a dedicated-loader member (or it cannot be read; spotsThatTake
// answers that), when spotsThatTake has nothing to say, or when one of those
// spots stands free: the return has room without
// the supply's help (a free second home of its part included, since brief H;
// a free home with no part pinned is the one spot named here it does not land
// on, see spotsThatTake). Otherwise the spots themselves; why names them, for
// the record a changed pick writes.
func (d *Dispatcher) returnLiftFrom(supply *orders.Order) (liftFrom []int64, why string) {
	ret, retSteps, ok := d.swapSiblingPlan(supply, nil)
	if !ok || protocol.IsTerminal(ret.Status) {
		return nil, ""
	}
	spots, carrier, ok := d.spotsThatTake(ret, retSteps)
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

// spotsThatTake is the members of the dedicated loader a return leg parks at
// that take its carrier: every buffer, and any home the carrier belongs on
// (homeAcceptsCarrier). They are what the wait's sentence names
// (parkNoSlotParams) and what returnLiftFrom asks about. The placement chain
// lands the carrier on its own home, another home pinned to its part, a buffer
// (placeForLoader), or a member a partner empties (placeVacated), so emptying
// any of them should let a waiting return go (TestLoaderPark_TheBriefsRows, the
// two-homes rows: a bare second home takes it, since brief H). One exception: a
// home with no part pinned takes any carrier here, but placeForLoader offers
// only a home pinned to the carrier's part (homeForPayload) and placeVacated
// only a member a lift empties (plan.Vacated), so such a home standing bare is
// named and not taken. ok is false, with nothing to say, when the leg does not
// park at a dedicated loader, or its carrier's part cannot be read or it carries
// none (every member takes it then).
func (d *Dispatcher) spotsThatTake(ret *orders.Order, retSteps []resolvedStep) (spots []store.LoaderPlacementMember, carrier string, ok bool) {
	target := ret.DeliveryNode
	if f := lastDropIndex(retSteps); f >= 0 && retSteps[f].Anchor != "" {
		target = retSteps[f].Anchor
	}
	if target == "" {
		return nil, "", false
	}
	dest, err := d.db.GetNodeByDotName(target)
	if err != nil || dest == nil {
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
	if spots, _, ok := d.spotsThatTake(ret, retSteps); ok {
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

// swapSiblingPlan returns this leg's swap sibling and the sibling's plan.
//
// In a pair pass the leg placed second is handed the first leg (pairPass), and
// when that leg is this one's sibling its row and plan are what two reads would
// return: its phases persisted the plan they resolved (persistWidenedPlan and
// repoint), and a leg that went terminal in them ended the
// pass before this one ran. So the pass context answers, and the reads are
// taken only outside a pass or when the context holds some other leg.
func (d *Dispatcher) swapSiblingPlan(order *orders.Order, pc *pairPass) (*orders.Order, []resolvedStep, bool) {
	if pc != nil && pc.partner != nil && order.SiblingOrderUUID != "" && pc.partner.EdgeUUID == order.SiblingOrderUUID {
		return pc.partner, pc.steps, true
	}
	sibUUID, err := d.db.OrderSiblingUUID(order.ID)
	if err != nil || sibUUID == "" {
		return nil, nil, false
	}
	sib, err := d.db.GetOrderByUUID(sibUUID)
	if err != nil || sib == nil {
		return nil, nil, false
	}
	sibSteps, ok := decodeSteps(sib.StepsJSON)
	if !ok {
		return nil, nil, false
	}
	return sib, sibSteps, true
}

// setParkDestination commits set-down pl.at to node: in the plan this pass sends
// and the stored one (repoint, before the splice), and delivery_node with it when
// it is the plan's last drop. It does not make the order in-flight on its own:
// the never-2N handshake completes when the order claims its bin later in the
// pass (see the NEVER-2N note in the header).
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
