package service

import (
	"fmt"
	"log"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"shingocore/store"
)

// The burial shadow: what a placement buried, recorded as it lands. A burial
// is a placement landing shallower in a lane than a bin a live order holds. It
// reads, logs and counts, and refuses nothing: burying a soft hold is the
// dataset (the held-bin path re-plans it into a dig), and burying a hard claim
// is a tripwire, expected zero, since the burial guard (store/nodes/lanes.go
// findStoreSlot) refuses it. It runs at arrival, after the commit, once per
// placement, and its result is discarded. The log lines, prefixed
// burialShadowTag, are the dataset; each names holder_order, so a hold's full
// interval joins to order_history. See docs/sweeps-and-monitors.md, "The
// burial shadow".
// PIN: TestBurialShadow_CannotRefuseThePlacement
const burialShadowTag = "burial-shadow"

// The hard-burial markers, exported because the reconciliation tally line and
// its drift test must know them and must not contain them: a should-be-zero
// tally that quotes its own search string is counted by that search and reads
// non-zero forever. One definition serves the emitter, the summariser and the
// guard test.
// PIN: TestShouldBeZeroTalliesDoNotMatchThemselves
const (
	// BurialBypassMarker prefixes the SHOULD-BE-ZERO line: the claim already
	// existed when the selector was consulted for the placing order, so it was
	// never asked.
	BurialBypassMarker = "GUARD BYPASS"
	// BurialChurnMarker prefixes the accepted population: approved, then
	// invalidated by a claim that arrived between the resolve and the placement.
	BurialChurnMarker = "APPROVED-THEN-INVALIDATED"
	// BurialDigPastGrantMarker prefixes a dig admitted past a granted mouth: the
	// buried bin is a dig leg's, and the dig was born after the placer's slot in
	// that lane was bound, so the dig's own planner could have seen the grant
	// (plan.DigFits). The mouth clause's should-be-zero.
	BurialDigPastGrantMarker = "DIG PAST GRANT"
)

// BurialHoldKind names which hold class was buried.
type BurialHoldKind string

const (
	// BurialHoldPending — a soft (pending) bin reservation and no hard claim: the
	// class the guard deliberately buries, and the dataset.
	BurialHoldPending BurialHoldKind = "pending-hold"
	// BurialHoldHard — bins.claimed_by set by a live non-compound order: a robot
	// en route. The guard refuses these, so a burial is a bypass.
	BurialHoldHard BurialHoldKind = "hard-claim"
	// BurialHoldCompoundLeg — a dig leg's claim, stamped at plan creation. Also a
	// hard claim as far as the guard's clause is concerned (it reads claimed_by),
	// named apart because the holder behaves differently: held from creation, and
	// living as long as the dig.
	BurialHoldCompoundLeg BurialHoldKind = "compound-leg"
)

// BurialTally is the since-boot count. Snapshot type: the getter copies under
// the lock so a reader never sees a torn set.
type BurialTally struct {
	// Soft is the dataset — placements that buried a plan. Expected non-zero.
	Soft int64
	// SoftLongestHeld is the largest hold age at burial among the soft events, the
	// cheap read on how much recalculation those burials are costing.
	SoftLongestHeld time.Duration
	// Bypass is the tripwire: a hard claim that already existed when the selector
	// was consulted for the placing order (selectorLookedAt), buried by a placement
	// that should have gone through the guarded selector and seen it. Expected
	// zero.
	Bypass int64
	// Churn is APPROVED-THEN-INVALIDATED: the claim was created after the selector
	// was consulted for the placing order, so no check could have seen it. Accepted:
	// the cascade dissolves and re-plans. Expected non-zero on a busy plant.
	Churn int64
	// DigUncovered is the known gap, kept apart from both so it can never make the
	// tripwire look dirty: a dig leg's placement resolves through findShuffleSlots
	// and never consults the selector.
	DigUncovered int64
	// DigPastGrant is a dig admitted past a granted mouth: the buried bin is a dig
	// leg's, and the dig was born after the placer's slot was bound. The placer did
	// nothing wrong; the dig's planner should have refused. Expected zero.
	DigPastGrant int64
	// BypassUndated is how many of Bypass had no moment to compare against: the
	// placer has no selector stamp and no commit-to-fleet row (an order that went
	// to confirmed without a dispatched row). They stay in Bypass, the loud
	// direction; this says how many of that number are a missing date rather
	// than a found bypass.
	BypassUndated int64
}

// burialShadow holds the since-boot tally. In-process and crash-volatile on
// purpose: it is a reading aid, not a fact. The facts are the log lines, which
// survive a restart because the journal does.
type burialShadow struct {
	mu    lockcheck.Mutex[lockorder.BurialShadow]
	tally BurialTally
}

func (b *burialShadow) recordSoft(heldFor time.Duration, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tally.Soft++
	if heldFor > b.tally.SoftLongestHeld {
		b.tally.SoftLongestHeld = heldFor
	}
}

// hardBurialKind is which of the three things a hard-claim burial is, so each
// counter counts one population someone can act on.
type hardBurialKind int

const (
	// hardNeverAsked is the SHOULD-BE-ZERO. The buried claim already existed when
	// the selector was consulted for this order, so it — had it been asked — would
	// have seen the claim and refused.
	hardNeverAsked hardBurialKind = iota
	// hardApprovedThenInvalidated is churn the design accepts. The claim was
	// created after the selector was consulted for this order, so no check could
	// have seen it: the window runs resolve→placement. The cascade dissolves and
	// re-plans, with no wedge.
	hardApprovedThenInvalidated
	// hardDigUncovered is the known, named gap: a dig leg resolves its shuffle
	// slots through findShuffleSlots and never consults the selector, on purpose.
	hardDigUncovered
	// hardDigPastGrant is a dig admitted past a granted mouth: the holder is a
	// dig leg born after the placer's slot was bound.
	hardDigPastGrant
	// hardNeverAskedUndated is hardNeverAsked with no moment to compare: counted
	// as a bypass, and apart as undated.
	hardNeverAskedUndated
)

func (b *burialShadow) recordHard(kind hardBurialKind, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch kind {
	case hardNeverAsked:
		b.tally.Bypass++
	case hardApprovedThenInvalidated:
		b.tally.Churn++
	case hardDigUncovered:
		b.tally.DigUncovered++
	case hardDigPastGrant:
		b.tally.DigPastGrant++
	case hardNeverAskedUndated:
		b.tally.Bypass++
		b.tally.BypassUndated++
	}
}

func (b *burialShadow) snapshot() BurialTally {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tally
}

// BurialShadowTally returns the since-boot counts. Read once per reconciliation
// sweep so a soak reads off one line.
func (s *BinService) BurialShadowTally() BurialTally { return s.burials.snapshot() }

// NoteBurialShadow records every live-held bin that `binID` buried by landing at
// `toNodeID`. placedBy is the order whose placement it was, used only to tell a
// guarded path from the one uncovered path. It returns nothing: the placement
// has committed, and an instrument a caller could branch on would be a guard.
// Every failure inside is logged and swallowed, since a measurement that can
// break an arrival is worse than none.
func (s *BinService) NoteBurialShadow(binID, toNodeID, placedBy int64) {
	lane, err := s.db.LaneForNode(toNodeID)
	if err != nil {
		log.Printf("%s: resolve lane for node %d: %v (not counted)", burialShadowTag, toNodeID, err)
		return
	}
	if lane == nil {
		return // not a lane slot — nothing can be behind it
	}
	// One reading of the clock for the whole event, taken before the age query so
	// every line of one burial is dated from the same instant.
	now := clock.Now().UTC()
	buried, err := s.db.SpokenForBinsBehind(toNodeID, now)
	if err != nil {
		log.Printf("%s: read spoken-for bins in lane %s: %v (not counted)", burialShadowTag, lane.Name, err)
		return
	}
	if len(buried) == 0 {
		return
	}

	// Resolved once, and only when there is something to classify. An unreadable
	// placer counts as a GUARDED placement, which is the loud direction: a
	// tripwire that under-reports is worse than one that over-reports.
	digPlacement := false
	if placedBy != 0 {
		if isLeg, dErr := s.db.OrderIsCompoundLeg(placedBy); dErr == nil {
			digPlacement = isLeg
		} else {
			log.Printf("%s: placer %d shape unknown: %v (counting as a guarded placement)",
				burialShadowTag, placedBy, dErr)
		}
	}
	slotName := ""
	if slot, sErr := s.db.GetNode(toNodeID); sErr == nil && slot != nil {
		slotName = slot.Name
	}

	at := burialSite{lane: lane.Name, slot: slotName, placedBin: binID, placedBy: placedBy}
	for _, b := range buried {
		// Both arms of the age are in the order clock (store/lane_queries.go, the
		// held_secs CASE): $2, the app clock, minus the reservation's or the order's
		// created_at, both written by it. SQL now() is the database's wall clock,
		// months from a sim's, and must not come back into the subtraction.
		// PIN: TestBurialShadow_ReservationStampCannotDecideTheVerdict
		heldFor := b.HeldFor
		if b.HardClaim {
			s.noteHardBurial(at, b, heldFor, digPlacement, now)
			continue
		}
		s.noteSoftBurial(at, b, heldFor, now)
	}
}

// burialSite is the "where" half of an event, so the two recorders take one
// argument instead of four and cannot get them out of order.
type burialSite struct {
	lane      string
	slot      string
	placedBin int64
	placedBy  int64
}

// noteSoftBurial records a placement that buried a PLAN — the intended case, and
// the dataset.
//
// One line per event, field order = reading order: where, what got buried, who
// holds it, how long they had held it. Deliberately not a warning: the design
// says these happen, and the held-bin path turns them into digs.
func (s *BinService) noteSoftBurial(at burialSite, b store.SpokenForBin, heldFor time.Duration, now time.Time) {
	log.Printf("%s: lane=%s slot=%s placed_bin=%d placed_by=%d buried_bin=%d (%s) buried_slot=%s buried_depth=%d "+
		"hold=%s holder_order=%d holder_status=%s held_for=%s",
		burialShadowTag, at.lane, at.slot, at.placedBin, at.placedBy,
		b.BinID, b.BinLabel, b.SlotName, b.Depth,
		BurialHoldPending, b.HolderID, b.HolderStatus, heldFor.Round(time.Second))
	s.burials.recordSoft(heldFor, now)
}

// noteHardBurial is the tripwire: a hard claim means a robot is en route to
// that bin, and the burial guard refuses this through the store-slot selector,
// so reaching here means the placement did not come through it. A reshuffle's
// shuffle slots (findShuffleSlots) never call the selector, on purpose: a
// guard able to refuse a dig would refuse the moves that unbury things. A dig
// leg burying a claimed bin in another lane is counted apart (DigUncovered),
// not suppressed, so the gap stays visible.
// PIN: TestBurialShadow_DigPlacementIsCountedApart
func (s *BinService) noteHardBurial(at burialSite, b store.SpokenForBin, heldFor time.Duration, digPlacement bool, now time.Time) {
	kind := BurialHoldHard
	if b.HolderIsChild {
		kind = BurialHoldCompoundLeg
	}
	where := fmt.Sprintf("lane=%s slot=%s placed_bin=%d placed_by=%d buried_bin=%d (%s) "+
		"buried_slot=%s buried_depth=%d hold=%s holder_order=%d holder_status=%s held_for=%s",
		at.lane, at.slot, at.placedBin, at.placedBy,
		b.BinID, b.BinLabel, b.SlotName, b.Depth,
		kind, b.HolderID, b.HolderStatus, heldFor.Round(time.Second))

	if digPlacement {
		log.Printf("%s: DIG-UNCOVERED (a dig leg, resolved through findShuffleSlots) %s",
			burialShadowTag, where)
		s.burials.recordHard(hardDigUncovered, now)
		return
	}

	// The line prints the instant the verdict used. A dig admitted past a
	// granted mouth (the holder a dig leg born after the selector bound the
	// placer's slot) is asked first, since both other readings blame the
	// placement.
	// PIN: TestC2bPin_ADigPastAGrantedMouthIsItsOwnClass
	lookedAt, dated, _ := s.selectorLookedAt(at.placedBy)
	if b.HolderIsChild && dated && b.HeldSince.UTC().After(lookedAt) {
		log.Printf("%s: %s — dig leg %d was born at %s, AFTER order %d's slot in this lane was bound "+
			"at %s, so the dig was admitted past a granted mouth: its planner could have seen the grant "+
			"(plan.DigFits) and should have waited. Expected count is ZERO. %s",
			burialShadowTag, BurialDigPastGrantMarker, b.HolderID, b.HeldSince.UTC().Format(time.RFC3339),
			at.placedBy, lookedAt.UTC().Format(time.RFC3339), where)
		s.burials.recordHard(hardDigPastGrant, now)
		return
	}

	began := s.hardHoldBeganAt(b)
	if s.burialWasApprovedThenInvalidated(at.placedBy, began) {
		log.Printf("%s: %s — order %d's destination was approved and a later claim invalidated it. "+
			"Order %d claimed the buried bin at %s, AFTER the selector was consulted for order %d, so "+
			"no check at any Core moment could have seen it — the window runs from the resolve to the "+
			"placement (27ms and 32s on the two rig specimens; longer for an order that queued behind "+
			"capacity before dispatching). Accepted and healed: the cascade dissolves and re-plans, "+
			"~2.5 min of re-work. This is the measured price of law 6, not a defect. %s",
			burialShadowTag, BurialChurnMarker, at.placedBy,
			b.HolderID, began.UTC().Format(time.RFC3339), at.placedBy, where)
		s.burials.recordHard(hardApprovedThenInvalidated, now)
		return
	}

	log.Printf("%s: %s — a placement buried a bin a robot is en route to, without going through the "+
		"store-slot selector. The claim was ALREADY HELD when the selector was consulted for order %d, "+
		"so it would have seen it and refused. Expected count is ZERO: find the placement path and "+
		"route it through nodes.FindStoreSlotInLaneExcluding. %s",
		burialShadowTag, BurialBypassMarker, at.placedBy, where)
	if !dated {
		s.burials.recordHard(hardNeverAskedUndated, now)
		return
	}
	s.burials.recordHard(hardNeverAsked, now)
}

// hardHoldBeganAt dates the hold the guard respects. findStoreSlot's burial
// clause reads bins.claimed_by only (a soft reservation is a plan that becomes
// a dig), so the question is when the claim went hard: claimed_by is written at
// ConfirmForDispatch, before the fleet call, often minutes after the order was
// created. bins has no claimed_at, so the moment is the holder's
// commit-to-fleet history, the read the placer side uses; a compound leg,
// claimed at its handover (store.ClaimCompoundLegBinTx), is dated the same
// way. Unreadable falls back to created_at, the loud direction.
// PIN: TestBurialShadow_SoftHoldThatHardensLaterIsNotABypass
func (s *BinService) hardHoldBeganAt(b store.SpokenForBin) time.Time {
	if !b.HardClaim {
		return b.HeldSince
	}
	at, ok, err := s.db.OrderCommittedToFleetAt(b.HolderID)
	if err != nil || !ok {
		return b.HeldSince
	}
	return at
}

// burialWasApprovedThenInvalidated reports whether the claim was created after
// the selector looked for the placing order (selectorLookedAt): then no check
// could have seen it and the burial is churn the design accepts; otherwise the
// selector would have refused, so it was never asked. Choosing a destination
// and committing to the fleet are separate events (intake resolves before the
// order row exists, and a full group queues the order), so the resolve is
// asked first. Any doubt (an unreadable placer or stamp, a missing history
// row, a zero claim time) returns false, the should-be-zero bucket.
// PIN: TestBurialShadow_TheRaceBetweenResolveAndCommitIsNotABypass
func (s *BinService) burialWasApprovedThenInvalidated(placedBy int64, heldSince time.Time) bool {
	if placedBy == 0 || heldSince.IsZero() {
		return false
	}
	askedAt, ok, err := s.selectorLookedAt(placedBy)
	if err != nil || !ok {
		return false
	}
	return heldSince.UTC().After(askedAt)
}

// selectorLookedAt reports when the store-slot guard was consulted for this
// order, preferring the recorded resolve and falling back to the fleet-commit,
// so callers get one instant and never know which of the two answered.
// ok=false means no moment could be established and the caller takes the loud
// arm; the error is returned only so the log line can say which read failed.
func (s *BinService) selectorLookedAt(placedBy int64) (time.Time, bool, error) {
	resolvedAt, ok, err := s.db.OrderDestinationResolvedAt(placedBy)
	if err != nil {
		log.Printf("%s: placer %d destination-resolve time unreadable: %v "+
			"(counting as a never-asked bypass)", burialShadowTag, placedBy, err)
		return time.Time{}, false, err
	}
	if ok {
		return resolvedAt, true, nil
	}
	// No intake stamp. The destination was named by the sender or chosen at
	// dispatch, and for both the commit is the moment the selector last had a say.
	committedAt, ok, err := s.db.OrderCommittedToFleetAt(placedBy)
	if err != nil {
		log.Printf("%s: placer %d commit time unknown: %v (counting as a never-asked bypass)",
			burialShadowTag, placedBy, err)
		return time.Time{}, false, err
	}
	return committedAt, ok, nil
}
