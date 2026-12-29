package dispatch

import (
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/bins"
)

// QueueParams carries the values the operator-visible sentence is generated
// from. They are not persisted: the formatter builds the sentence
// (queue_reason) at set-time and drops them, and the queue_code and
// queue_cause columns carry the analytic signal. Every field is read by the
// formatter for at least one code (materialSentence, slotSentence,
// rearrangingSentence, partnerSentence, fleetSentence, outsideSentence); a
// field that stops being read should be deleted or rendered, not left
// populated and ignored. PIN: TestQueueParams_EveryFieldIsRead
type QueueParams struct {
	// Say is the whole sentence of a wait on one bin where it stands: at a
	// position the line is fed from, when Core cannot take it home
	// (plan.KeepSpot's; askFedPosition), or locked (LockedCartWait).
	Say string
	// Payload is the part code the order is waiting on material for. Empty for
	// an empty-carrier wait, and empty when the capacity shape could not be
	// classified (see QueueParams.Group and the unclassified note below).
	Payload string
	// Kind is what the order waits for when it is not a full of Payload
	// (plan.KindEmpty, plan.KindTopsAndBottoms), "" for a full. The material and
	// rearranging sentences name it in place of the part; WriteQueueDetail sets
	// it for an empty pull whose park left it unset.
	Kind string
	// Partial is true when the order holds part of a multi-bin set (a complex
	// "3 of 5" reserve). Rendered, because "waiting holding nothing" and
	// "waiting holding half the set" are different operator situations.
	Partial bool
	// Destination is the delivery node the order is waiting on a slot at, or,
	// for a leg parked at a station wait, the node it is parked at.
	Destination string
	// Lane is the storage lane a burial or reshuffle wait is on: the lane being
	// rearranged, or, with CartsInFront, the lane the cart is buried in.
	Lane string
	// CartsInFront says the wait is for the carts in front of a cart buried in
	// Lane to leave, with no dig planned for it: the lane is its group's only
	// storage, where no dig can park (scenerow.OneLane, set by buriedIn), or the
	// carts in front are other orders' to collect and the dig was refused on
	// them (withCartsInFront).
	CartsInFront bool
	// LaneInUse says another order holds Lane's mouth or is inside it, and the
	// wait is for that order, not for a dig of this one's: a hand refused at its
	// lane leg (HandRefusal.ParkParams).
	LaneInUse bool
	// DigOrderID names the excavation this order is waiting on: the join key an
	// operator needs to find which dig will release them. It does not name the
	// slot being uncovered: nothing persists what a dig digs toward, and an
	// unbury step names the blocker's slot. Zero is "not known", not "none": a
	// wait with no identifiable dig renders without the clause rather than
	// inventing one.
	DigOrderID int64
	// StoppedOrderID names an order that has stopped and must be resolved by a
	// person before this wait can end; set only with CauseDigBlockerStopped. The
	// sentence names it because nothing will happen until somebody acts, and the
	// id makes that one row to open. Zero is "not known", as for DigOrderID.
	StoppedOrderID int64
	// HolderOrderID names the demand ahead of this one on a bin, the ranked
	// take's winner. Set only on a dig-blocker-promised park, where the wait is on
	// another order's turn rather than on any machine, so the operator can look up
	// who it is waiting behind.
	HolderOrderID int64
	// StationHolderOrderID names the order hard-claiming the bin in front for a
	// pickup after a station wait it has not been released from. Set only with
	// CauseDigBlockerHeldAtStation.
	StationHolderOrderID int64
	// BehindOrderID is the order a lane refusal waits behind: the deeper store,
	// the active group, or the order a dug lane is held for, whose own event
	// releases this one. Zero when the refusal names no order.
	BehindOrderID int64
	// DugLaneHeld says Lane is this order's own dug lane, held for it until it
	// has its bin; set only with CauseDugLaneHeld.
	DugLaneHeld bool
	// TakenByOrderID names the order that took this order's promised bin (a
	// person's move, CauseBinTaken) or slot (a dig that outranks it,
	// CauseSlotTaken). Zero on every other wait.
	TakenByOrderID int64
	// Sibling is the partner order's edge UUID in a coordinated pair.
	Sibling string
	// SiblingStatus is the partner's status when Core has its row, and empty when
	// it has none. The partner wait ends at a different event in each case — the
	// partner's intake, or the end of its dig — so each gets its own sentence.
	SiblingStatus protocol.Status

	// MemberOf is the node group a contained part's containment destination
	// (Destination) is a member of: the claim names a spot the group picks
	// among, and the order waits for the claim to name the group. Set only with
	// CauseContainmentMember.
	MemberOf string

	// Group is the node group whose contents (not whose slots) the order is short
	// of: the supermarket that has no bin of the payload, not the lineside
	// delivery node. PIN: TestFormatQueueSentence_NeverNamesLinesideForGroupShortage
	Group string
	// EmptyOneOf names the spots, comma-separated, that would take a return's
	// carrier at a dedicated loader whose home and buffers are full: emptying any
	// one of them lets the return go (spotsThatTake). Set only for that wait.
	EmptyOneOf string
	// BlockingBins is how many bins physically occupy the destination. Set only
	// when that is what blocks the dropoff.
	BlockingBins int
	// InboundOrders is how many in-flight orders are already headed to the
	// destination. Set only when that is what blocks the dropoff. With
	// BlockingBins it tells "a bin is sitting there" from "another order is on
	// its way": different responses, so different sentences.
	InboundOrders int
	// Step is the zero-based step index of a multi-step (complex) order, and
	// HasStep says whether it is meaningful — step 0 is a real step, so the zero
	// value cannot carry that by itself.
	Step    int
	HasStep bool
	// DestUnresolved marks the destination node as unresolvable right now (a
	// lookup failure), rather than resolvable-but-full. Different problem,
	// different fix, so it gets its own sentence.
	DestUnresolved bool
	// Reserved marks a material wait where the group does hold what is wanted and
	// this asker may not have it: a strict kanban the need is not supported at.
	// "Waiting for an empty bin in PRESS-BUFFER" would send the operator to look
	// for material standing in front of them; what ends it is adding this process
	// to the group's supported list or sourcing elsewhere, so it is its own
	// sentence.
	Reserved bool
	// SourceMissing marks a material wait whose named source node does not
	// exist — deleted, renamed, or never there (a typo). Group carries the name.
	//
	// "Waiting for material in GONE-NODE" would send someone to look for
	// material in a place that is not on the map. Nothing arriving clears this;
	// a person re-creates the node or changes the source, so it is its own
	// sentence (CauseFinderSourceMissing).
	SourceMissing bool
	// CarrierRefused marks a material wait whose named node holds the part only
	// on carriers the part may not ride. Group carries the node, Payload the part.
	//
	// "Waiting for material: X in NODE" is false here: X is standing on NODE.
	// What ends the wait is a person moving or relabelling that carrier, so it
	// is its own sentence (CauseFinderCarrierRefused).
	CarrierRefused bool
	// NoToteCarrier marks a wait for tops & bottoms whose part (Payload) has a
	// carrier rule naming no tote carrier. "Waiting for tops & bottoms" is
	// false here: none could serve it. What ends the wait is a person adding a
	// tote carrier to the part's carriers (CauseFinderNoToteCarrier).
	NoToteCarrier bool
	// Family is the carrier family a kanban's own cart waits for room for: every slot admitting
	// it stands taken, and the sentence names what a person would make room for.
	Family string
	// NotInUse marks a kanban's own cart parked because the kanban is switched off (its In use)
	// and no source short of the cart has a slot for it: its slots would take the cart, so "no
	// slot admits" is false here. The sentence says "not in use", the switch's word, and does
	// not say no source is short: one may be, with no slot.
	// PIN: TestKanbanPin_ALoopPushToAKanbanNotInUseWaits (engine)
	// PIN: TestKanbanPin_ASourceShortWithNoSlotIsNotSaidToBeWhole (engine)
	NotInUse bool
	// AtLevel marks a slot wait where the group is holding the number of empties
	// it was configured to hold, rather than being physically out of space.
	//
	// Same argument as Reserved, one code over. "Waiting for a slot at
	// PRESS-BUFFER" sends an operator to look for room, and there IS room — the
	// positions are free and spoken for by a number somebody typed. What ends
	// this wait is a carrier leaving OR the level being raised, and neither is
	// findable from a sentence about slots.
	AtLevel bool
	// VacateBin names the bin a vacate hold is waiting to see leave Destination
	// (CauseVacateWaitingLift, CauseVacateLifterGone): the station has released
	// the leg and Core appends it once that bin is lifted off the node. Its label
	// when Core could read it, else "bin <id>".
	VacateBin string
	// VacateLifterGone marks a vacate hold whose lifter has ended without
	// lifting the bin (CauseVacateLifterGone): nothing scheduled will move it.
	VacateLifterGone bool
	// TableNode names the node whose jack-table turn holds the order
	// (CauseTableTurning, CauseTableTurnBlocked, CauseTableTurnFailed);
	// TableWantDeg is the angle it turns to, degrees. TableReadsDeg is the angle
	// the table read when Core gave up (CauseTableTurnFailed), nil when it could
	// not be read. TableBlocked is why it cannot turn now
	// (CauseTableTurnBlocked), "" otherwise.
	TableNode     string
	TableWantDeg  float64
	TableReadsDeg *float64
	TableBlocked  string
	TableFailed   bool
	// TableLoadSequence marks a lift at TableNode held because its payload
	// (Payload) carries an advanced load sequence (CauseTurnLoadSequence).
	TableLoadSequence bool
	// FleetReason is the fleet's own refusal, already rendered
	// (fleet.FormatVendorError — "RDS error 60009: …"), when the fleet ANSWERED
	// with one (QueueFleetUnavailable). Empty means it did not answer, which is
	// the only case "not responding" is true of. Set by FleetRefusalCause.
	FleetReason string
	// FleetUnanswered is an append whose outcome is not known
	// (AppendUnknownError: no clear refusal, and the read of what the fleet
	// holds did not settle it). Set by settleCause.
	FleetUnanswered bool
}

// withHolder returns p with the holder named. A fluent setter rather than a
// field write at each site, because the holder is threaded onto params built
// elsewhere and the callers read better for it.
func (p QueueParams) withHolder(orderID int64) QueueParams {
	p.HolderOrderID = orderID
	return p
}

// withStationHolder returns p with the station-held holder named.
func (p QueueParams) withStationHolder(orderID int64) QueueParams {
	p.StationHolderOrderID = orderID
	return p
}

// FormatQueueSentence renders the operator-visible sentence for a queue code
// and its params. It is the one place the wording lives: every producer passes
// a code and params, and the caller writes sentence, code and cause together.
// A code it does not handle renders "" and fails
// TestFormatQueueSentence_Exhaustive. The sentence claims no more than the
// params support: an absent value makes the wording less specific, not a
// default. The wording is what an operator is told, so changing it is not a
// copy edit. PIN: TestFormatQueueSentence_Snapshot
func FormatQueueSentence(code protocol.QueueCode, p QueueParams) string {
	var s string
	switch code {
	case protocol.QueueWaitingForMaterial:
		s = materialSentence(p)
	case protocol.QueueWaitingForSlot:
		s = slotSentence(p)
	case protocol.QueueStorageRearranging:
		s = rearrangingSentence(p)
	case protocol.QueueWaitingForPartner:
		s = partnerSentence(p)
	case protocol.QueueFleetUnavailable:
		s = fleetSentence(p)
	case protocol.QueueWaitingForOutside:
		s = outsideSentence(p)
	default:
		return ""
	}
	return withStep(code, p, s)
}

// outsideSentence is a swap leg holding for the carrier at a position its cell
// depends on: one is coming there, or the one standing there is being moved
// away (reserveHoldingForOutside). The part, when the order names one; Say in
// place of both, when the carrier stays until a person acts.
func outsideSentence(p QueueParams) string {
	if p.Say != "" {
		return p.Say
	}
	if p.Payload != "" {
		return fmt.Sprintf("Waiting for outside material: %s", p.Payload)
	}
	return "Waiting for outside material"
}

// materialSentence covers the material shapes: an empty carrier, tops &
// bottoms, a named payload, and an unclassified shortage, which says only
// "Waiting for material" rather than sending anyone to find an empty.
func materialSentence(p QueueParams) string {
	if p.Say != "" {
		return p.Say
	}
	var s string
	switch {
	// Before the payload arm: the pull names the press's part.
	case p.Kind == plan.KindTopsAndBottoms:
		s = "Waiting for tops & bottoms"
	case p.Kind == plan.KindEmpty:
		s = "Waiting for an empty bin"
	case p.Payload != "":
		s = fmt.Sprintf("Waiting for material: %s", p.Payload)
	default:
		s = "Waiting for material"
	}
	// Group, not Destination: the shortage is in the group being sourced FROM.
	if p.Group != "" {
		s += fmt.Sprintf(" in %s", p.Group)
	}
	// RESERVED REPLACES THE WHOLE SENTENCE rather than appending to it, because
	// the sentence above is not true here: the group is not short of anything.
	if p.Reserved {
		if p.Group != "" {
			s = fmt.Sprintf("%s is kept for other equipment — waiting for an empty from elsewhere", p.Group)
		} else {
			s = "That group's empties are kept for other equipment — waiting"
		}
	}
	// SOURCE MISSING REPLACES IT TOO: the place the sentence would name is not
	// on the map.
	if p.SourceMissing {
		if p.Group != "" {
			s = fmt.Sprintf("Source %s no longer exists — waiting for its configuration to be fixed", p.Group)
		} else {
			s = "The source this order names no longer exists — waiting for its configuration to be fixed"
		}
	}
	// CARRIER REFUSED REPLACES IT TOO: the part is on the node, on a carrier it
	// may not ride.
	if p.CarrierRefused {
		where := "the source node"
		if p.Group != "" {
			where = p.Group
		}
		part := "the part"
		if p.Payload != "" {
			part = p.Payload
		}
		s = fmt.Sprintf("%s holds %s only on a carrier type it may not ride — waiting for that carrier to be moved off or relabelled", where, part)
	}
	// NO TOTE CARRIER REPLACES IT TOO: no tops & bottoms is one the part may
	// ride, so the sentence names the configuration, as SOURCE MISSING does.
	if p.NoToteCarrier {
		part := "the part"
		if p.Payload != "" {
			part = p.Payload
		}
		s = fmt.Sprintf("No tote carrier is configured for %s — waiting for its configuration to be fixed", part)
	}
	// TAKEN REPLACES IT TOO: the order is not short of anything, somebody moved
	// the bin it had picked, and it is finding another.
	if p.TakenByOrderID != 0 {
		s = fmt.Sprintf("Its bin was taken by order #%d (a person's move) — finding another", p.TakenByOrderID)
	}
	if p.Partial {
		s += " — partial set already held"
	}
	return s
}

// LockedCartWait is the wait of an order whose own cart is locked where it
// stands (CauseCartLocked).
func LockedCartWait(cart *bins.Bin) QueueParams {
	if cart.OnHold() {
		return QueueParams{Say: fmt.Sprintf("Waiting for PUSH: bin %s is held at %s", cart.Label, cart.NodeName)}
	}
	return QueueParams{Say: fmt.Sprintf("Bin %s is locked at %s: it goes when it is unlocked", cart.Label, cart.NodeName)}
}

// PressWait is the wait of a cart's trip out that a press on the cart holds
// (CausePressWaits): a LOAD, given up by Core or still to be done, or another.
func PressWait(cart string, load, gaveUp bool) QueueParams {
	switch {
	case gaveUp:
		return QueueParams{Say: fmt.Sprintf("Core could not load bin %s: press LOAD again", cart)}
	case load:
		return QueueParams{Say: fmt.Sprintf("Bin %s goes once Core has done its LOAD", cart)}
	}
	return QueueParams{Say: fmt.Sprintf("Bin %s goes once Core has done the press on it", cart)}
}

// tableSentence is a lift (or set-down) held for the robot's jack table.
func tableSentence(p QueueParams) string {
	switch {
	case p.TableLoadSequence:
		part := "this order's payload"
		if p.Payload != "" {
			part = p.Payload
		}
		return fmt.Sprintf("%s turns the table before the lift, and %s carries a load sequence that cannot run there — "+
			"waiting for its configuration to be fixed", p.TableNode, part)
	case p.TableFailed && p.TableReadsDeg != nil:
		return fmt.Sprintf("The table at %s did not reach %.0f°, reads %.0f° — Core stopped turning it",
			p.TableNode, p.TableWantDeg, *p.TableReadsDeg)
	case p.TableFailed:
		return fmt.Sprintf("The table at %s did not reach %.0f° — Core stopped turning it", p.TableNode, p.TableWantDeg)
	case p.TableBlocked != "":
		return fmt.Sprintf("Cannot turn the table at %s: %s", p.TableNode, p.TableBlocked)
	}
	return fmt.Sprintf("Turning the table at %s to %.0f°", p.TableNode, p.TableWantDeg)
}

// slotSentence names the destination and, when known, WHY it is unavailable.
// The bin count and the inbound count are both computed at the capacity gate;
// carrying them here is what makes "go clear it" and "wait, one is coming"
// distinguishable without queue_cause, which only Core's order page shows.
func slotSentence(p QueueParams) string {
	// A HELD RELEASE THE FLEET REFUSED, or whose outcome is not known, says
	// so: its hold is met (the bin has left, the table is turned) and the
	// append failed (appendHeldSegment). It keeps the slot code and the hold's
	// cause — those are read back as state (chapter_floor.go, clear_home.go) —
	// and says what is actually true.
	if p.FleetReason != "" || p.FleetUnanswered {
		return fleetSentence(p)
	}
	// A TABLE TURN names the node, because the table turning there is the
	// whole wait.
	if p.TableNode != "" {
		return tableSentence(p)
	}
	// A VACATE HOLD names the bin, because that bin leaving is the whole wait.
	if p.VacateBin != "" {
		s := fmt.Sprintf("Waiting for %s to leave %s", p.VacateBin, p.Destination)
		if p.VacateLifterGone {
			s += " — the order that was to lift it has ended"
		}
		return s
	}
	if p.DestUnresolved {
		if p.Destination == "" {
			return "Waiting on a destination that cannot be resolved right now"
		}
		return fmt.Sprintf("Waiting on destination %s — cannot be resolved right now", p.Destination)
	}
	if p.NotInUse {
		return fmt.Sprintf("%s is not in use — waiting for it to be in use, or for one of its sources short of a bin of %s "+
			"to have a slot for it", p.Destination, p.Family)
	}
	if p.Family != "" {
		return fmt.Sprintf("No slot of %s admits a bin of %s — waiting for one to leave", p.Destination, p.Family)
	}
	// A CONTAINMENT DESTINATION INSIDE A GROUP names the group to set instead:
	// the claim is the thing to fix, not the floor.
	if p.MemberOf != "" {
		return fmt.Sprintf("Contained %s is held: its claim's containment names %s, a spot inside %s — set it to %s",
			p.Payload, p.Destination, p.MemberOf, p.MemberOf)
	}
	// AT LEVEL IS NOT OUT OF ROOM, and it gets its own sentence for the reason
	// QueueParams.AtLevel gives: the positions are free.
	if p.AtLevel {
		if p.Destination != "" {
			return fmt.Sprintf("%s already holds the empties it is set to keep — waiting for one to leave",
				p.Destination)
		}
		return "That group already holds the empties it is set to keep — waiting for one to leave"
	}
	// TAKEN: the order had a slot, and a dig that outranks it took it.
	if p.TakenByOrderID != 0 {
		return fmt.Sprintf("Its slot was taken by order #%d, a dig that outranks it — finding another",
			p.TakenByOrderID)
	}
	s := "Waiting for a slot"
	if p.Destination != "" {
		s += fmt.Sprintf(" at %s", p.Destination)
	}
	// A RETURN TO A DEDICATED LOADER says which spots would take its carrier:
	// emptying any one of them lets it go (spotsThatTake).
	if p.EmptyOneOf != "" {
		return s + fmt.Sprintf(" — empty one of %s and it goes", p.EmptyOneOf)
	}
	switch {
	case p.BlockingBins > 0:
		s += fmt.Sprintf(" — %s there now", plural(p.BlockingBins, "bin", "bins"))
	case p.InboundOrders > 0:
		s += fmt.Sprintf(" — %s already inbound", plural(p.InboundOrders, "order", "orders"))
	case p.BehindOrderID != 0:
		s += fmt.Sprintf(" — waiting behind order #%d", p.BehindOrderID)
	}
	return s
}

// rearrangingSentence reads Lane and Payload, both of which callers already
// pass. On a plant with many lanes, "storage is being rearranged" without
// naming the lane or the part is not actionable. Where no dig is planned, it
// says what ends the wait: the carts in front leaving (CartsInFront). An empty
// pull's names the empty it wants (Kind), and a lane another order holds says
// so (LaneInUse): nothing is rearranging it for this order.
//
// AND IT NAMES THE DIG when the dig is known. The lane alone left the operator
// with one word and a lookup: which excavation, uncovering what, and is it the
// one that frees me. See QueueParams.DigOrderID.
func rearrangingSentence(p QueueParams) string {
	if p.DugLaneHeld && p.Lane != "" {
		return fmt.Sprintf("Lane %s is dug out and held for this order until it has its bin", p.Lane)
	}
	if p.LaneInUse && p.Lane != "" {
		return fmt.Sprintf("Waiting for lane %s — another order is using it", p.Lane)
	}
	// An empty pull waits for an empty bin, not for the part it is for.
	wanted := p.Payload
	switch p.Kind {
	case plan.KindEmpty:
		wanted = "an empty bin"
	case plan.KindTopsAndBottoms:
		wanted = "tops & bottoms"
	}
	s := "Rearranging storage to reach this material"
	switch {
	case p.CartsInFront && p.Lane != "" && wanted != "":
		s = fmt.Sprintf("Waiting for the bins in front of %s in lane %s to leave", wanted, p.Lane)
	case p.CartsInFront && p.Lane != "":
		s = fmt.Sprintf("Waiting for the bins in front of this material in lane %s to leave", p.Lane)
	case p.Lane != "" && wanted != "":
		s = fmt.Sprintf("Rearranging lane %s to reach %s", p.Lane, wanted)
	case p.Lane != "":
		s = fmt.Sprintf("Rearranging lane %s to reach this material", p.Lane)
	case wanted != "":
		s = fmt.Sprintf("Rearranging storage to reach %s", wanted)
	}
	return s + digClause(p) + holderClause(p) + stoppedOrderClause(p) + stationHolderClause(p)
}

// stationHolderClause names the order holding the bin in front for a pickup
// its robot has not reached, and what it waits for. Empty when none is named.
func stationHolderClause(p QueueParams) string {
	if p.StationHolderOrderID == 0 {
		return ""
	}
	return fmt.Sprintf(" — order %d holds the bin in front for a pickup after its station wait; it moves "+
		"when its station releases it", p.StationHolderOrderID)
}

// holderClause names the demand ahead on the bin. The promised wait differs
// from the claimed one in that nothing is moving (the holder has a promise,
// not a robot), so the id is what makes the sentence actionable. Empty when
// no holder is named.
func holderClause(p QueueParams) string {
	if p.HolderOrderID == 0 {
		return ""
	}
	return fmt.Sprintf(" — order %d is ahead of it on that bin", p.HolderOrderID)
}

// stoppedOrderClause is the one wait sentence that names a person's job: the
// bin in front cannot move until somebody resolves the order holding it. The
// words are the floor's ("has stopped", "needs someone to sort it out"), not
// the code's. Empty when no order is named.
func stoppedOrderClause(p QueueParams) string {
	if p.StoppedOrderID == 0 {
		return ""
	}
	return fmt.Sprintf(" — order %d is holding the bin in front and has stopped; it needs someone "+
		"to sort it out", p.StoppedOrderID)
}

// digClause appends the excavation's identity to a rearranging sentence;
// empty when no dig is known.
func digClause(p QueueParams) string {
	if p.DigOrderID == 0 {
		return ""
	}
	return fmt.Sprintf(" — dig %d is working this lane", p.DigOrderID)
}

// partnerSentence names the partner order a coordinated leg waits on and what
// the partner must do before the two go together: be received (Core has no
// row) or dig out its bin. Each wait ends at a different event, so each
// sentence replaces rather than extends. A leg with no sibling and a
// Destination is parked at a station wait (MarkStationWaitIfOwned).
func partnerSentence(p QueueParams) string {
	ref := shortRef(p.Sibling)
	switch {
	case p.Sibling == "" && p.Destination != "":
		// A leg parked at a station wait: MarkStationWaitIfOwned, the one
		// producer of this code with no sibling, names the wait's node. It is
		// waiting for the station's RELEASE, not for a partner.
		return fmt.Sprintf("Parked at %s — the station must release it.", p.Destination)
	case p.Sibling == "":
		return "Waiting for partner robot"
	case p.SiblingStatus == "":
		return fmt.Sprintf("Waiting for partner order %s to be received — the two legs go together", ref)
	case p.SiblingStatus == StatusReshuffling:
		return fmt.Sprintf("Waiting for partner order %s to dig out its bin — the two legs go together", ref)
	default:
		return fmt.Sprintf("Waiting for partner order %s — the two legs go together", ref)
	}
}

// fleetSentence is the fleet-unavailable wait. It says "not responding" only
// when the fleet did not answer: a refusal it answered names its own code,
// which is what a person searches RDS for, and an append whose outcome is not
// known says that, not a refusal. Short, because the station shows it on the
// order. PIN: TestFleetRefusalCause_CarriesTheFleetsAnswer,
// TestSettleCause_AnUnknownOutcomeIsNoRefusal
func fleetSentence(p QueueParams) string {
	if p.FleetUnanswered {
		return "Not known yet whether the fleet took the release — retrying"
	}
	if p.FleetReason != "" {
		return "Fleet refused: " + p.FleetReason + " — retrying"
	}
	return "Robot system not responding — retrying"
}

// withStep prefixes the failing step of a multi-step order. Fleet-unavailable
// is a whole-order condition, so it takes no step prefix.
func withStep(code protocol.QueueCode, p QueueParams, s string) string {
	if !p.HasStep || s == "" || code == protocol.QueueFleetUnavailable {
		return s
	}
	return fmt.Sprintf("Step %d: %s", p.Step, s)
}

// shortRef trims a UUID to its first segment — enough to correlate two legs of a
// swap on screen without spending a line of an operator panel on 36 characters.
func shortRef(ref string) string {
	if i := strings.IndexByte(ref, '-'); i > 0 {
		return ref[:i]
	}
	if len(ref) > 8 {
		return ref[:8]
	}
	return ref
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// digWaitFor resolves the excavation an order waits behind, for the sentence:
// the dig's order id, zero when no dig holds the lane or the read fails ("not
// known" renders the sentence without the clause). It asks the lane lock,
// whose rows are the record of which dig holds which lane, and asks
// ExcavationOwner, not DigOwner: "dig N is working this lane" announces an
// excavation, and a dig row not tagged as one is not announced. A free
// function, because the Dispatcher and the PlanningService both ask it.
// PIN: TestDigWait_SentenceNamesADigOnlyWhenOneIsDigging
func digWaitFor(laneLock *LaneLock, laneID int64) int64 {
	if laneLock == nil || laneID == 0 {
		return 0
	}
	digID, err := laneLock.ExcavationOwner(laneID)
	if err != nil || digID == 0 {
		return 0
	}
	return digID
}

// digWaitByLaneName is digWaitFor for the call sites that hold a lane NAME
// rather than an id — the right-of-way refusal names the lane it was refused by,
// not the one it was planning against.
func digWaitByLaneName(db *store.DB, laneLock *LaneLock, laneName string) int64 {
	if laneName == "" {
		return 0
	}
	lane, err := db.GetNodeByDotName(laneName)
	if err != nil || lane == nil {
		return 0
	}
	return digWaitFor(laneLock, lane.ID)
}

// digWaitForEpisode names the excavation already serving this demand's episode.
//
// The one-dig-per-episode arm refuses because the plant is ALREADY digging for
// this demand — on a different lane than the one just refused, which is why the
// lane in that sentence cannot answer "what am I waiting for". The dig id comes
// off the result structurally (laneClearResult.blockingDig), not out of the
// error text.
func digWaitForEpisode(res laneClearResult) int64 {
	return res.blockingDig
}
