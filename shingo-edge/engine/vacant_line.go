package engine

import (
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// landingSettle is how long this Edge's own record of a landing at a cell
// outranks Core's occupancy reading the cell empty: long enough for Core's bins
// feed to catch up with the landing it announced, short enough that a carrier
// moved off by hand in Core (which records no lift at the node it leaves, so the
// Edge sees no departure) stops holding the cell occupied soon after. Wall
// seconds: Core's feed keeps the wall's pace, so a sim running fast reads it
// through clock.ScaleTTL against the landing's process-clock stamp.
const landingSettle = 30 * time.Second

// heldByItsOwnLanding is the request's occupancy from Core's record of the
// cell (record): each name a bin unless the record reads none (binAnswer.bin),
// the head by binOnNode, which differs from the record alone only by this
// Edge's landing. A landing binds the runtime (Engine.landCarrier) before
// Core's feed row for the cell moves; read in that second, the head is empty
// and the swap would downgrade to a plain delivery onto the carrier that just
// landed. The record is the runtime the caller already read: no statement. It
// reports whether the landing alone held the head, so the caller still asks
// what is on its way (gateLineRows): Core's re-arm of a swap's intermediate
// drop lands too.
// PIN: TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap, TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne
func heldByItsOwnLanding(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim,
	record map[string]binAnswer, now time.Time) (map[string]bool, bool) {
	occupancy := make(map[string]bool, len(record))
	for n, a := range record {
		occupancy[n] = a.bin()
	}
	head := claim.CoreNodeName
	if record[head] != binNone || binOnNode(record, head, runtime, now) == binNone {
		return occupancy, false
	}
	occupancy[head] = true
	log.Printf("[request-material] node %s: Core reads it empty, but bin %d landed here %s ago by this Edge's record — not downgrading",
		node.Name, *runtime.ActiveBinID, now.Sub(runtime.LinesideAt).Round(time.Second))
	return occupancy, true
}

// landedHere reports whether this Edge recorded a landing at the seat within
// landingSettle: a bin bound by a landing, a delivery or an assumed part, its
// lineside_at that recent. It is the landing guard of the one answer to "is
// there a bin on this node" (binOnNode).
func landedHere(runtime *processes.RuntimeState, now time.Time) bool {
	return runtime != nil && runtime.ActiveBinID != nil && recordedAtABind(runtime.LinesideSource) &&
		now.Sub(runtime.LinesideAt) <= clock.ScaleTTL(landingSettle)
}

// binAnswer is the one answer to "is there a bin on this node" (binOnNode),
// three ways. The zero value cannot answer.
type binAnswer int

const (
	// binUnanswered: the Edge's copy of Core's record cannot answer for the
	// node (a copy that may not be decided from, a name it holds no row for, a
	// name Core's node list does not know), and no landing is recorded there
	// just now. Core is never unsure of its own record; the Edge's copy is.
	binUnanswered binAnswer = iota
	// binThere: Core's record reads a bin there, or this Edge recorded a
	// landing there within landingSettle.
	binThere
	// binNone: Core's record reads no bin there, and no landing just now.
	binNone
)

// bin is the answer as every asker of it reads it but one: "cannot answer"
// reads a bin. The one is a position only the entering style uses
// (enteringOnlyBin), which reads "cannot answer" from the seat.
func (a binAnswer) bin() bool { return a != binNone }

// binOnNode is the one answer to "is there a bin on this node", REQUEST's and
// START's, three ways (binAnswer): a bin when this Edge recorded a landing
// there within landingSettle (landedHere), else Core's record as both doors
// read it (coreRecordAt over binsForDecision, then recordKnownNodesOnly). A
// blank name, or one the record holds none for, cannot answer. runtime is the
// node's runtime row, nil when the caller holds none (no landing is then
// known). REQUEST asks it of its head (requestOccupancy); START reads it
// through nodeStateAt. The Edge's own seat (NodeState.Seat) is not this
// answer: it says empty from the operator's produce RELEASE, before the robot
// lifts, and keeps saying it after a bin is set down by hand or in Core.
// PIN: TestBinOnNode_IsTheRequestsAnswer
func binOnNode(record map[string]binAnswer, name string, runtime *processes.RuntimeState, now time.Time) binAnswer {
	if landedHere(runtime, now) {
		return binThere
	}
	if a, ok := record[name]; ok && name != "" {
		return a
	}
	return binUnanswered
}

// coreRecordAt is Core's bins record at one name, as both doors read it
// (claimOccupancy, processRecord): a bin or none when the row answers the place
// occupied or empty, else it cannot answer. why names the case that cannot for
// a log line: "" when the row answered, NotActableUnwatched for a name the copy
// holds no row for, "unknown" for a row in any other state.
func coreRecordAt(rows map[string]protocol.NodeBinsRow, name string) (answer binAnswer, why string) {
	r, ok := rows[name]
	switch {
	case !ok:
		return binUnanswered, NotActableUnwatched
	case r.State != protocol.BinsStateEmpty && r.State != protocol.BinsStateOccupied:
		return binUnanswered, "unknown"
	case r.Occupied:
		return binThere, ""
	}
	return binNone, ""
}

// recordedAtABind reports whether a seat's identity was written by a bind:
// Core's landing names the bin (landing), its order's part (delivery), or the
// part the position's claim names, assumed. A landing records
// any of the three, so the landing settle reads all three.
func recordedAtABind(src string) bool {
	switch domain.CarrierSource(src) {
	case domain.CarrierFromLanding, domain.CarrierFromDelivery, domain.CarrierAssumed:
		return true
	}
	return false
}

// vacantLine is what a line with a position that is not ready gets beside, or
// instead of, its swap. Every swap opens by lifting the bin at the line, so a
// line with no bin gets one plain order bringing a bin from the claim's inbound
// source instead. A press's dependent positions get what chainReadiness says
// each needs (chain): a clear of a wrong carrier, then a prime; with the line
// holding a bin those go ahead of the swap, which Core queues behind them. It
// is one decision for both roles: whether the bin is a full or an empty comes
// from the claim, and each planner's apply creates the orders its role
// carries. The keep-staged spot is not decided here: a request that takes the
// spare sources the line's delivery from the spot (requestClaim).
type vacantLine struct {
	source string
	// dest is the line's own position, or "" when the line holds a bin and only
	// its dependent positions are not ready.
	dest  string
	chain Readiness
}

// vacantPositions is the one answer, from an occupancy map, to "which of this
// claim's positions hold no bin": the line's own, and its dependent positions.
// A name missing from occupancy reads occupied. The changeover's
// per-position split asks it (pressHasVacantPosition, from the one
// answer, binOnNode); REQUEST reads its line in planVacantLine and judges the
// dependent positions by chainReadiness, which also knows what stands on them.
func vacantPositions(claim *processes.NodeClaim, occupancy map[string]bool) (lineVacant bool, paired []string) {
	lineVacant = !isOccupied(occupancy, claim.CoreNodeName)
	for _, pos := range claim.DependentPositions() {
		if !isOccupied(occupancy, pos) {
			paired = append(paired, pos)
		}
	}
	return lineVacant, paired
}

// Deck is what a request read of its claim's dependent positions beyond their
// occupancy: the bins-table row standing at each (claimOccupancy; the carrier's
// identity) and whether a live order is placing a carrier there (PlacingAt, by
// the legs' places; never NodeBinsRow.Inbound, which reads delivery_node and
// misses complex legs).
type Deck struct {
	Rows   map[string]protocol.NodeBinsRow
	Coming map[string]bool
	// Kinds is Core's node list as the request holds it (Engine.CoreNodeKinds,
	// derived once per list, read from memory): rule 6 asks it whether a
	// source is one spot or a group (normalWaitsAt).
	Kinds domain.CoreNodeKinds
}

// Readiness is what a claim's dependent positions need before its swap can
// index from them (chainReadiness).
type Readiness struct {
	// Clear is each wrong carrier to move off its position, as the bins table
	// holds it, so the move can name the bin.
	Clear []protocol.NodeBinsRow
	// Prime is each position a carrier is to be brought to: a vacant one with
	// nothing coming, and every position in Clear, whose carrier leaves first.
	Prime []string
}

// Count is the orders the chain makes: one clear per wrong carrier, one prime
// per position. Both plans' OrderCount add it.
func (r Readiness) Count() int { return len(r.Clear) + len(r.Prime) }

// chainReadiness reads a claim's dependent positions (DependentPositions) and
// says what each needs before the swap can index from it, for both roles:
//
//   - vacant: a carrier, unless one is already coming (deck.Coming);
//   - a wrong carrier (wrongCarrier): cleared off, then a carrier brought,
//     unless a leg is placing there, which a clear would collide with;
//   - a right carrier, or one the table could not identify: nothing. Unknown
//     builds the swap, and Core queues it: a Wait here would
//     stop the press on a Core blip.
//
// Pure. occupancy is the request's occupancy map (a name missing or not known
// to Core reads occupied), so a position is vacant here exactly when it is
// vacant to the line's half of the plan.
func chainReadiness(claim *processes.NodeClaim, occupancy map[string]bool, deck Deck) Readiness {
	var r Readiness
	for _, pos := range claim.DependentPositions() {
		if !isOccupied(occupancy, pos) {
			if !deck.Coming[pos] {
				r.Prime = append(r.Prime, pos)
			}
			continue
		}
		row, ok := deck.Rows[pos]
		if !ok || row.State != protocol.BinsStateOccupied || deck.Coming[pos] || !wrongCarrier(claim, row) {
			continue
		}
		r.Clear = append(r.Clear, row)
		r.Prime = append(r.Prime, pos)
	}
	return r
}

// wrongCarrier says the carrier standing on a dependent position is one the
// press's index pickup will not take, so the swap would hold for it: Core's
// bind (Allocator.findAvailableForNeed; docs/ground-rules.md, "The order
// layer", rule 5), read from the bins-feed row. The clear moves it off, and
// the prime brings the carrier that is right.
// No bin type is checked.
//
//   - Any position: a bare marker (the row's Bare). It is no empty to fill
//     (EmptyBinsOnly) and no stock of a part.
//   - Produce: a carrier holding a part, except a partial of the claim's part
//     when the claim names a partial destination. The index is Empty, and Core
//     finishes a partial only where a partial home exists (the Empty branch's
//     partialToFinishAt); it takes no other stamped carrier. An empty, and tops
//     & bottoms (a tote cart at 0, no part), are what the index carries to the
//     press: not wrong.
//   - Consume: a carrier that is not stock of the claim's part: an empty of any
//     type, tops & bottoms, another part, or the part's carrier counted at
//     nothing. The index takes stock of the part alone (binresolver.StockOnly).
//     A partial of the part is kept: Core feeds consume partials and the press
//     runs the next FIFO bin, half full or full.
func wrongCarrier(claim *processes.NodeClaim, row protocol.NodeBinsRow) bool {
	switch {
	case row.Bare:
		return true
	case claim.Role == protocol.ClaimRoleConsume:
		return row.PayloadCode != claim.PayloadCode || !row.Stocked
	case row.PayloadCode == "":
		return false
	default:
		partialKept := row.PayloadCode == claim.PayloadCode && row.Partial && claim.PartialDestination != ""
		return !partialKept
	}
}

// planVacantLine answers "this line has a position that is not ready": nil
// when Core reports a bin at the line and chainReadiness finds nothing to clear
// or prime, else the line's delivery (when it is vacant) and the chain. Pure,
// so it is a proposal: between a swap's lift and its set-down Core rightly
// reads the position empty with a bin already on its way, and a delivery
// decided then can never be put down, so the caller gates a vacant line's
// delivery with gateLineRows. A dependent position with a carrier coming
// (deck.Coming) gets no order, and the swap is still built behind the chain:
// Core holds the pair for that carrier (waiting_for_outside).
// PIN: TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight, TestBuildProducePlan_AlreadyPrimedAddsNoPrime
func planVacantLine(node *processes.Node, claim *processes.NodeClaim, occupancy map[string]bool, deck Deck) (*vacantLine, error) {
	lineVacant := !isOccupied(occupancy, claim.CoreNodeName)
	ready := chainReadiness(claim, occupancy, deck)
	if !lineVacant && ready.Count() == 0 {
		return nil, nil
	}
	if (lineVacant || len(ready.Prime) > 0) && claim.InboundSource == "" {
		return nil, fmt.Errorf("node %s has no inbound source configured", node.Name)
	}
	if len(ready.Clear) > 0 && claim.OutboundDestination == "" {
		return nil, fmt.Errorf("node %s has no outbound destination configured", node.Name)
	}
	b := &vacantLine{source: claim.InboundSource, chain: ready}
	if lineVacant {
		b.dest = claim.CoreNodeName
	}
	return b, nil
}
