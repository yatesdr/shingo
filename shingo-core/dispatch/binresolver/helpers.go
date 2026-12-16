package binresolver

import (
	"fmt"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// isBinAvailableForRetrieve reports whether the group scan may take b for the
// asker: unclaimed, unlocked, manifest-confirmed, stocked, not on quality
// hold, held by no other order's pending reservation, sourceable and not
// staged (an operator is working at a staged bin), and for a named part, a bin
// of that part in a carrier the part may ride (rule, read once per scan by the
// caller). It is the Go twin, for a group's slot children, of what the lane
// mouth asks in SQL (helpers.BinCarriesSourceableStockSQL and
// helpers.PayloadBinTypeRuleArm).
// PIN: TestIsBinAvailableForRetrieve_RefusesALockedBin
// PIN: TestIsBinAvailableForRetrieve_AStrangersHoldRefusesItsHolderDoesNot
// PIN: TestRule6_OneAvailabilityTable (dispatch; its group_slot_child reader)
func isBinAvailableForRetrieve(b *bins.Bin, payloadCode string, rule domain.BinTypeRule, asker domain.DigAsker) bool {
	if b.ClaimedBy != nil || b.Locked || !b.ManifestConfirmed || !b.Stocked() || b.QualityHold {
		return false
	}
	if reservedByStranger(b, asker) {
		return false
	}
	if !b.Status.Sourceable() || b.Status == domain.BinStatusStaged {
		return false
	}
	if payloadCode != "" && (b.PayloadCode != payloadCode || !rule.Permits(b.BinTypeID)) {
		return false
	}
	return true
}

// reservedByStranger reports whether a pending reservation on b belongs to an
// order other than the asker. The asker's own reservation is not a reason to
// refuse; domain.Anyone (order 0) holds none, so for it every pending
// reservation is a stranger's, which is exactly the owner-blind answer.
func reservedByStranger(b *bins.Bin, asker domain.DigAsker) bool {
	if !b.HasPendingReservation {
		return false
	}
	return b.PendingReservedBy == nil || *b.PendingReservedBy != asker.OrderID || asker.OrderID == 0
}

// IsAvailableAtConcreteNode reports whether a bin can be claimed at a concrete
// (non-synthetic) node for lineside pickup: BinUnavailableReason found
// nothing. Unlike isBinAvailableForRetrieve it takes a staged bin (a bin at a
// line node is staged), an unconfirmed or cleared one, one counted to nothing
// and one on quality hold, and it refuses a payload only when both sides name
// one and they differ:
//
//	payloadCode != "" && bin.PayloadCode != "" && bin.PayloadCode != payloadCode
func IsAvailableAtConcreteNode(b *bins.Bin, payloadCode string, binTypes domain.BinTypeRule) bool {
	return BinUnavailableReason(b, payloadCode, binTypes) == ""
}

// BinUnavailableReason is BinUnavailableReasonFor asked by nobody in particular
// (domain.Anyone): every pending reservation is a stranger's, which is the
// owner-blind answer its callers without an asker have always had.
func BinUnavailableReason(b *bins.Bin, payloadCode string, binTypes domain.BinTypeRule) string {
	return BinUnavailableReasonFor(b, payloadCode, binTypes, domain.Anyone)
}

// BinUnavailableReasonFor answers whether the asker may pick up this bin, which
// stands at the node it named: "" when it may, otherwise a short, log-friendly
// reason, so a caller (the complex allocator, the finder's tier 4) can tell an
// operator why a bin at the right node was skipped. Its status arm is
// domain.BinStatus.BlocksPickup, as in binsource.RejectReason.
//
// It takes a staged bin, which bins.BinSourceableSQL does not: Sourceable asks
// whether the plant may take a bin for a demand, this asks what stands at a
// node somebody named. Both refuse a bin on a synthetic node (_TRANSIT is a
// robot, not a place) and a stranger's pending reservation.
func BinUnavailableReasonFor(b *bins.Bin, payloadCode string, binTypes domain.BinTypeRule, asker domain.DigAsker) string {
	if b.ClaimedBy != nil {
		return fmt.Sprintf("already claimed by order %d", *b.ClaimedBy)
	}
	if b.AtSyntheticNode {
		return fmt.Sprintf("at synthetic node %q, not at a place", b.NodeName)
	}
	if reservedByStranger(b, asker) {
		// Another order's: the asker's own reservation does not reach here.
		return "pending reservation held"
	}
	if b.Locked {
		return "locked for active handling"
	}
	if b.Status.BlocksPickup() {
		return fmt.Sprintf("status=%q rejects pickup", b.Status)
	}
	if payloadCode != "" && b.PayloadCode != "" && b.PayloadCode != payloadCode {
		return fmt.Sprintf("payload %q does not match order payload %q", b.PayloadCode, payloadCode)
	}
	// The carrier rule, asked last and only for a named part: the bin is
	// taken for that part, as its stock or as an empty about to carry it. A
	// door fetching whatever is resident passes "" and an unrestricted rule.
	// Last, so a bin of the wrong part reports the mismatch, not its type.
	if payloadCode != "" && !binTypes.Permits(b.BinTypeID) {
		// Named by CODE where the row carries one and by id otherwise. Callers
		// reach this predicate through BinJoinQuery, which joins bin_types and
		// fills the code — but not every construction of a bins.Bin does, and a
		// reason that reads `bin type ""` names nothing an operator can act on.
		what := b.BinTypeCode
		if what == "" {
			what = fmt.Sprintf("#%d", b.BinTypeID)
		}
		return fmt.Sprintf("bin type %q may not carry payload %q", what, payloadCode)
	}
	return ""
}

// EmptyBinsOnly returns the candidates that are empty carriers (no bound
// payload), the set a produce node's empty pickup leg may take, and keeps the
// bare rule and nothing else; whether tops & bottoms among them may be bound
// is BindableEmpties', asked after it. A bare cart is not an empty, though it
// has no payload: it has no bin on it to fill, and this filter is not SQL, so
// bins.EmptyCarrierWhere's bare arm is spelled here.
// PIN: TestTier4_NeverOffersABareCart (dispatch)
func EmptyBinsOnly(candidates []*bins.Bin) []*bins.Bin {
	out := make([]*bins.Bin, 0, len(candidates))
	for _, b := range candidates {
		if b.PayloadCode == "" && !b.BinTypeBare {
			out = append(out, b)
		}
	}
	return out
}

// StockOnly keeps the candidates that are stock of part: loaded with it, its
// manifest confirmed, counted above 0, the stock fragment's carrier half
// (helpers.BinCarriesSourceableStockSQL), asked of what stands at the node a
// pickup names; BinUnavailableReasonFor then judges the rest (a hold, the
// status, the carrier rule). It is the part-supply pickup's bind, ground rule
// 5's "stock of a part" (docs/ground-rules.md): a carrier counted to nothing,
// one with no part, tops & bottoms and the bare marker are no stock of it, on
// a produce press as on a consume one. A pickup that names no part keeps
// every candidate: it lifts whatever stands there.
// PIN: TestRule5_EveryStepKindAgainstEveryCarrierState (dispatch)
func StockOnly(candidates []*bins.Bin, part string) []*bins.Bin {
	if part == "" {
		return candidates
	}
	out := make([]*bins.Bin, 0, len(candidates))
	for _, b := range candidates {
		if b.PayloadCode == part && b.ManifestConfirmed && b.Stocked() {
			out = append(out, b)
		}
	}
	return out
}

// BindAt is what a bind knows of where an empty pickup lifts: whether the node
// is a claim's own position (its line or paired node), and the
// height the carrier is wanted at where it is next set down.
type BindAt struct {
	LinePosition bool
	SetDown      domain.Height
}

// BindableEmpties keeps the empties a pickup standing at a node may bind, after
// EmptyBinsOnly. Tops & bottoms binds where the node is a cell's own position
// (a carrier there belongs to that cell, so a press's index lifts what SEND
// BACK landed on its outside), or where the set-down height admits it (a fed
// press's core wants Layers(0)); every other empty binds where the set-down
// height admits it. Otherwise it is dropped, and a refill from a supply node
// holding only tops & bottoms, set down where a stack is wanted, waits. Its
// readers are the reserve's bind (dispatch findAvailableForNeed) and the
// finder's named-source empties (plan.Finder.Pick, tier 4).
func BindableEmpties(candidates []*bins.Bin, at BindAt) []*bins.Bin {
	out := make([]*bins.Bin, 0, len(candidates))
	for _, b := range candidates {
		s := b.CarrierState()
		if at.SetDown.Admits(s) || (at.LinePosition && s == protocol.CarrierTopsAndBottoms) {
			out = append(out, b)
		}
	}
	return out
}

// AnyTopsAndBottoms reports whether tops & bottoms stands among the candidates:
// the one carrier a bind has to ask about where it stands, so the read that
// answers (IsLinePosition) is made only when it is there.
func AnyTopsAndBottoms(candidates []*bins.Bin) bool {
	for _, b := range candidates {
		if b.CarrierState() == protocol.CarrierTopsAndBottoms {
			return true
		}
	}
	return false
}

// OfTypes keeps the candidates of the wanted carrier types; nil wants any.
func OfTypes(candidates []*bins.Bin, types []string) []*bins.Bin {
	if len(types) == 0 {
		return candidates
	}
	out := make([]*bins.Bin, 0, len(candidates))
	for _, b := range candidates {
		for _, t := range types {
			if b.BinTypeCode == t {
				out = append(out, b)
				break
			}
		}
	}
	return out
}

// PropResolveAround is the node-property key, read on a lane's group and set
// in the Core node editor, that turns on resolve-around for storage: when
// "on", the store ranker prefers a lane whose mouth is free of a conflicting
// hold, so an order need not stall at a mode-held lane; anything else is off.
// It sorts below depth in candidateBetter, so it orders a group's lanes (which
// rank at depth 0 against each other) and is inert among direct slots. It is
// opportunistic: the mouth gate still arbitrates admission.
const PropResolveAround = "resolve_around"

// storageCandidate represents a potential storage slot for ranking.
type storageCandidate struct {
	node *nodes.Node
	// rung is the candidate's place on the group pick's rungs, asked before
	// every other term: 0 for an ordinary candidate (an unpinned member, a lane's
	// slot), below 0 ahead of them (rungPart), above 0 behind. A group in which no
	// member is pinned to a part has every candidate on 0, and ranks as if the
	// rungs were not there (TestLoaderGroup_AGroupWithNoPinnedMemberPicksAsToday).
	rung     int
	hasMatch bool
	count    int
	depth    int // a flat slot's depth (1; none reads 0); a lane's candidate is 0. Higher wins.
	// laneCompatible is the resolve-around hint: the lane's mouth is currently
	// free of a conflicting hold. It is set only where the group enables the
	// arm, and false leaves the ranking unchanged (candidateBetter).
	laneCompatible bool
}

// bestStorageCandidate picks the best slot. Precedence:
//  0. the group pick's rungs (rung: a free member pinned to the cart's part
//     before any other; inert in a group with no member pinned to a part),
//  1. consolidate with a matching payload (hasMatch),
//  2. pack to the back: the deeper lane or slot (higher depth), under LKND as
//     under DPTH, which differ only in which lane wins,
//  3. resolve-around, where a group enables it: a mouth-compatible lane,
//  4. the emptiest (lowest count).
//
// Arm 2 ranks lanes against lanes or slots against slots; the slot inside a
// chosen lane is a separate question (docs/lanes.md, "Store Order Resolution").
func bestStorageCandidate(candidates []storageCandidate) *nodes.Node {
	if len(candidates) == 0 {
		return nil
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if candidateBetter(c, best) {
			best = c
		}
	}
	return best.node
}

func candidateBetter(c, best storageCandidate) bool {
	if c.rung != best.rung {
		return c.rung < best.rung // the group pick's rungs first
	}
	if c.hasMatch != best.hasMatch {
		return c.hasMatch // consolidation wins
	}
	if c.depth != best.depth {
		return c.depth > best.depth // deeper (further back) wins — pack to the back
	}
	// Resolve-around, below depth: off, every laneCompatible is false and this
	// is a no-op; on, it orders a group's lanes, which share depth 0.
	if c.laneCompatible != best.laneCompatible {
		return c.laneCompatible // compatible lane wins the equal-depth tie
	}
	return c.count < best.count // emptiest as a final tiebreak
}

// nodeDepth returns a flat slot's depth, unset (nil) as 0, so a slot with no
// depth ranks behind one at 1 (TestLKND_AFlatSlotWithNoDepthRanksLast).
// A LANE's own depth is not read (TestLKND_ALanesOwnDepthRanksNothing).
func nodeDepth(n *nodes.Node) int {
	if n != nil && n.Depth != nil {
		return *n.Depth
	}
	return 0
}
