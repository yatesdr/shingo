package dispatch

import (
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// ReshuffleStep describes a single move in a reshuffle plan.
type ReshuffleStep struct {
	Sequence int
	StepType protocol.StepType // "unbury", "retrieve"
	BinID    int64
	FromNode *nodes.Node
	ToNode   *nodes.Node
	// Park is the parking slot an unbury step's leg pencils at the dig's issue
	// (a pending slot reservation in the leg's name, store.HoldLegTx):
	// the walk's slot for this blocker. ToNode stays nil; the leg places into
	// Park or a better free slot at release (dig_dwell.go). ParkByRank says the
	// walk offered it by rank, from a stranger's promise the dig outranks, so
	// the birth takes it explicitly. Nil for a step with no blocker.
	Park       *nodes.Node
	ParkByRank bool
}

// ReshufflePlan describes the full reshuffle needed to access a buried bin.
// The lane a dig holds is its reservation row (LaneLock.UnlockByOwner) and the
// slots it parks in are on its steps, so the plan carries neither.
type ReshufflePlan struct {
	// TargetBin is the bin the dig exists to reach, and it is NIL for a dig that
	// exists to reach a SLOT (PlanLaneMouthClear). Every reader must handle that:
	// the one production reader is CreateCompoundOrder's history detail, which
	// says so.
	TargetBin  *bins.Bin
	TargetSlot *nodes.Node
	Steps      []ReshuffleStep
	// Fit is the plan-time verdict's facts, re-asked in the dig's hand
	// (digLaneTake.inTx, plan.DigStillFits). Nil for a plan built without one
	// (a test fixture's).
	Fit *DigFit
}

// DigFit is what the plan-time verdict read and passed (plan.DigFits), and what
// the dig's hand needs to read it again: the group and lane, the depth of the
// deepest blocker, the blockers' count, the asker, and the facts.
type DigFit struct {
	GroupID  int64
	LaneID   int64
	Lane     string
	FrontOf  int
	Blockers int
	Asker    reservations.DigAsker
	Own      domain.OwnDrop
	Facts    domain.DigFitFacts
}

// blocker bundles a bin sitting in a slot shallower than the target
// with its slot reference — used by both the legacy PlanReshuffle and
// the new dual-mode variants.
type reshuffleBlocker struct {
	bin  *bins.Bin
	slot *nodes.Node
}

// findBuriedBlockers returns the bins occupying the slots in front of
// targetSlotID, shallowest first: the dig list, shared by every planner and
// admission. "In front of" is store/nodes.BlockersInFrontOf, the one
// reachability predicate. A read error is returned: callers fail closed and
// park under CauseReadFailed, re-asking on the next sweep, so a database
// stutter costs a wait and not the demand.
// PIN: TestDigUnplannable_BinReadStutter_Waits
func findBuriedBlockers(db *store.DB, targetSlotID int64) ([]reshuffleBlocker, error) {
	slots, err := db.BlockersInFrontOf(targetSlotID)
	if err != nil {
		return nil, fmt.Errorf("blockers in front of slot %d: %w", targetSlotID, err)
	}

	blockers := make([]reshuffleBlocker, 0, len(slots))
	for _, slot := range slots {
		laneBins, err := db.ListBinsByNode(slot.ID)
		if err != nil {
			return nil, fmt.Errorf("list bins at blocker slot %s: %w", slot.Name, err)
		}
		if len(laneBins) == 0 {
			continue // the bin left between the scan and this read — no longer a blocker
		}
		blockers = append(blockers, reshuffleBlocker{bin: laneBins[0], slot: slot})
	}
	return blockers, nil
}

// planUnbury is the excavation every planner shares: check the slot has a lane,
// list what is in front of the target, find parking for each blocker, and emit
// one unbury step per blocker, shallowest first. It returns the next sequence
// number so a caller that appends knows where to carry on. Blockers are not
// restocked; they lie where they are parked. The plan counts the parking and
// pencils each blocker's slot; the leg chooses its slot at release
// (dig_dwell.go). The parking rules: docs/lanes.md, "Where a dig parks its
// blockers". exclude keeps slots out of the count, such as the one the dig's
// own retrieve delivers to.
// PIN: TestHeldBinDig_NeverParksOnTheOrdersOwnDestination
func planUnbury(db *store.DB, target *bins.Bin, targetSlot, lane *nodes.Node, groupID int64, asker reservations.DigAsker, rankFor int64, own domain.OwnDrop, exclude map[int64]bool) (*ReshufflePlan, int, error) {
	if targetSlot.ParentID == nil {
		return nil, 0, fmt.Errorf("%w: %s", ErrSlotNotInLane, targetSlot.Name)
	}

	blockers, err := findBuriedBlockers(db, targetSlot.ID)
	if err != nil {
		return nil, 0, err
	}

	// A blocker on a disabled node is not one this dig may lift: only an
	// engineer touches it. The blocker predicate stays physical (a disabled
	// slot with a bin still walls the target), so the planner refuses here.
	// PIN: TestDeadNode_DigIsRefusedWhenABlockerStandsOnADeadNode
	for _, b := range blockers {
		if !b.slot.Enabled {
			return nil, 0, fmt.Errorf("%w: %s holds bin %d", ErrBlockerAtDisabledNode, b.slot.Name, b.bin.ID)
		}
		if b.slot.Name == "" {
			return nil, 0, &NamelessSlotError{SlotID: b.slot.ID}
		}
	}
	// A leg copies its pickup from its slot's name (legNeed), so a dig through a
	// nameless slot could carry out the blockers and then fail the demand.
	// Refused before any blocker moves; the target's slot is asked too.
	// PIN: TestCompound_NoBinIsMovedForADigThroughANamelessSlot
	if target != nil && targetSlot.Name == "" {
		return nil, 0, &NamelessSlotError{SlotID: targetSlot.ID}
	}

	// Can this group park these blockers on top of what running digs still owe
	// in legs (plan.DigFits, store.DB.DigFitFacts)? A dig that does not fit
	// takes no lane and waits under no-shuffle-slot. The walk's slots ride the
	// steps (Park) and are pencilled at the birth, so no store or later dig
	// spends them. PIN: TestC2aPin_SixDigsFourParks_TheFifthParksOnPaper
	frontOf := deepestBlocker(blockers)
	var parked []*nodes.Node
	byRank := map[int64]bool{}
	facts, err := plan.DigFits(db, groupID, lane.Name, lane.ID, len(blockers), frontOf, asker, own, func(need int) error {
		slots, wErr := findShuffleSlotsFor(db, lane.ID, groupID, need, asker, rankFor, noClaimantYet, exclude, byRank)
		parked = slots
		return wErr
	})
	if err != nil {
		return nil, 0, fmt.Errorf("find shuffle slots: %w", err)
	}
	if len(parked) < len(blockers) {
		return nil, 0, fmt.Errorf("find shuffle slots: %w: the walk returned %d slot(s) for %d blocker(s)",
			ErrNoShuffleSlot, len(parked), len(blockers))
	}

	plan := &ReshufflePlan{
		TargetBin:  target,
		TargetSlot: targetSlot,
		Fit: &DigFit{GroupID: groupID, LaneID: lane.ID, Lane: lane.Name, FrontOf: frontOf,
			Blockers: len(blockers), Asker: asker, Own: own, Facts: facts},
	}
	seq := 1
	// Front-to-back order = shallowest first, which is the order a robot can
	// physically take them out in.
	for i, b := range blockers {
		plan.Steps = append(plan.Steps, ReshuffleStep{
			Sequence: seq,
			StepType: protocol.StepUnbury,
			BinID:    b.bin.ID,
			FromNode: b.slot,
			// ToNode stays nil: the destination is chosen at release time, from
			// Park or a better free slot.
			Park:       parked[i],
			ParkByRank: byRank[parked[i].ID],
		})
		seq++
	}
	return plan, seq, nil
}

// deepestBlocker is the depth of the deepest slot a blocker stands on: a slot
// granted shallower than it is one the dig's legs would be landed in front of.
func deepestBlocker(blockers []reshuffleBlocker) int {
	deepest := 0
	for _, b := range blockers {
		if b.slot.Depth != nil && *b.slot.Depth > deepest {
			deepest = *b.slot.Depth
		}
	}
	return deepest
}

// PlanReshuffle plans the excavation that unburies target and then retrieves
// it. The retrieve step's ToNode stays nil: compound.go backfills the parent's
// lineside DeliveryNode. deliverTo, the requesting order's delivery node, is
// kept out of the parking count (nil excludes nothing). It and the lane-clear
// dig (planLaneMouthClearFor) share planUnbury, the pencilled parking and the
// birth (createCompoundOrder). Where the demand's drop is in the dug group, a
// drop naming the group needs a slot counted like a blocker's, and one naming
// a slot keeps that slot out of the parking.
func PlanReshuffle(db *store.DB, target *bins.Bin, targetSlot *nodes.Node, lane *nodes.Node, groupID int64, asker reservations.DigAsker, deliverTo *nodes.Node) (*ReshufflePlan, error) {
	var exclude map[int64]bool
	var own domain.OwnDrop
	switch {
	case deliverTo != nil && deliverTo.ID == groupID:
		own = domain.OwnDrop{DemandID: asker.OrderID, Groups: []string{deliverTo.Name}}
	case deliverTo != nil:
		exclude = map[int64]bool{deliverTo.ID: true}
	}
	plan, seq, err := planUnbury(db, target, targetSlot, lane, groupID, asker, asker.OrderID, own, exclude)
	if err != nil {
		return nil, err
	}
	plan.Steps = append(plan.Steps, ReshuffleStep{
		Sequence: seq,
		StepType: protocol.StepRetrieve,
		BinID:    target.ID,
		FromNode: targetSlot,
	})
	return plan, nil
}

// MoveDigFits answers, before a person's move of a bin is born, whether the
// bin's group can park what stands in front of it. nil when the bin is not in a
// lane, nothing is in front of it, or the dig fits. A *plan.DigShortError whose
// walk found the parking short is refused at once to the person waiting,
// rather than sending a robot to the mark to wait under no-shuffle-slot. It is
// planUnbury's own verdict, with the move's destination kept out of the
// parking. Read-only; any other answer, a failed read included, lets the move
// be born, and the gate asks again at the mark.
func (d *Dispatcher) MoveDigFits(bin *bins.Bin, source, dest *nodes.Node) error {
	if bin == nil || source == nil {
		return nil
	}
	lane, err := d.db.LaneOf(source)
	if err != nil || lane == nil || lane.ParentID == nil {
		return nil
	}
	blockers, err := findBuriedBlockers(d.db, source.ID)
	if err != nil || len(blockers) == 0 {
		return nil
	}
	groupID := *lane.ParentID
	exclude := map[int64]bool{}
	if dest != nil {
		exclude[dest.ID] = true
	}
	_, err = plan.DigFits(d.db, groupID, lane.Name, lane.ID, len(blockers), deepestBlocker(blockers),
		reservations.Anyone, domain.OwnDrop{}, func(need int) error {
			_, wErr := findShuffleSlotsFor(d.db, lane.ID, groupID, need, reservations.Anyone,
				noClaimantYet, noClaimantYet, exclude, nil)
			return wErr
		})
	var short *plan.DigShortError
	if errors.As(err, &short) && errors.Is(short.Walk, ErrNoShuffleSlot) {
		return short
	}
	return nil
}

// PlanLaneMouthClear plans the excavation that makes targetSlot reachable and
// stops there: the order that wants the slot already stands at the lane's mark,
// so TargetBin stays nil. No blockers is ErrNothingInTheWay, not an empty plan:
// the lane changed between the caller's read and this one.
func PlanLaneMouthClear(db *store.DB, targetSlot, lane *nodes.Node, groupID int64, asker reservations.DigAsker) (*ReshufflePlan, error) {
	return planLaneMouthClearFor(db, targetSlot, lane, groupID, asker, asker.OrderID, domain.OwnDrop{})
}

// planLaneMouthClearFor is PlanLaneMouthClear ranked for rankFor, the demand the
// dig carries (findShuffleSlotsFor), with that demand's own drops owed (own).
func planLaneMouthClearFor(db *store.DB, targetSlot, lane *nodes.Node, groupID int64, asker reservations.DigAsker, rankFor int64, own domain.OwnDrop) (*ReshufflePlan, error) {
	// No exclusion: this plan has no retrieve, so no child of it is bound for the
	// requester's destination. Whether a complex requester's reserved destination
	// can be the only parking this count sees has no test.
	plan, _, err := planUnbury(db, nil, targetSlot, lane, groupID, asker, rankFor, own, nil)
	if err != nil {
		return nil, err
	}
	if len(plan.Steps) == 0 {
		return nil, fmt.Errorf("%w: slot %s", ErrNothingInTheWay, targetSlot.Name)
	}
	return plan, nil
}

// ErrNothingInTheWay means a path-clearing dig was asked for against a slot that
// nothing is in front of. Transient by nature — the lane changed between the
// decision and the plan — so callers do nothing and re-ask, exactly as they do
// for ErrNoShuffleSlot.
var ErrNothingInTheWay = errors.New("nothing is in front of the target slot")

// findShuffleSlots returns count empty, reachable slots in groupID where a dig
// out of laneID may park its blockers: the group's direct children first, then
// lane slots, deepest first. asker is right of way: a lane another dig or
// demand holds is not in the pool (ListChildNodesUnlocked). exclude lets a
// release-time caller walk past slots admission already refused; plan time
// passes nil. The rules and what each shortfall returns: docs/lanes.md, "Where
// a dig parks its blockers".
// PIN: TestDig_NeverParksIntoALaneAnotherDigIsHolding
// PIN: TestCrossFlow_TwoDigsOneLane_ANeverStarts
// Scar: dispatch-digs-park-into-each-other
func findShuffleSlots(db *store.DB, laneID, groupID int64, count int, asker reservations.DigAsker, claimant int64, exclude map[int64]bool) ([]*nodes.Node, error) {
	return findShuffleSlotsFor(db, laneID, groupID, count, asker, asker.OrderID, claimant, exclude, nil)
}

// findShuffleSlotsFor is findShuffleSlots ranked for rankFor: the order whose
// demand the dig carries, which may take a stranger's pending slot that demand
// outranks. findShuffleSlots ranks for its asker; the lane-clear dig ranks for
// its requester. 0 ranks for nobody, and nothing is taken. byRank, when not
// nil, is filled with the slots offered by rank: a stranger's promise the
// caller's claim must take explicitly (takeSlotByRank).
func findShuffleSlotsFor(db *store.DB, laneID, groupID int64, count int, asker reservations.DigAsker, rankFor, claimant int64, exclude, byRank map[int64]bool) ([]*nodes.Node, error) {
	children, err := db.ListChildNodesUnlocked(groupID, asker)
	if err != nil {
		return nil, err
	}
	return shuffleSlotsFrom(db, laneID, groupID, children, count, asker, rankFor, claimant, consultTheMouth, exclude, byRank)
}

// consultTheMouth and skipTheMouth name shuffleSlotsFrom's last filter, so a
// call site does not pass a bare bool. Only digHeldParking skips it: that walk
// asks whether the pool would have been wide enough without the exclusions.
const (
	consultTheMouth = true
	skipTheMouth    = false
)

// shuffleSlotsFrom is findShuffleSlots' body over a candidate list it is
// handed, so digHeldParking can run the same walk over the unfiltered group
// rather than a second spelling of what a shuffle slot is.
func shuffleSlotsFrom(db *store.DB, laneID, groupID int64, children []*nodes.Node, count int, asker reservations.DigAsker, rankFor, claimant int64, askTheMouth bool, exclude, byRank map[int64]bool) ([]*nodes.Node, error) {

	// A gated lane is parking like any other: with every lane marked,
	// excluding them leaves no parking. Never the lane being dug (below).
	// PIN: TestGatedDig_BlockerMayGoToAnotherGatedLane

	// Not in front of a bin with a hard claim, whoever holds it: a robot is
	// coming for that bin. One spelling with findStoreSlot's burial clause
	// (helpers.ShallowerInSameLane, SlotsBlockedByHardClaims). Then Hold B: the
	// lanes a robot is inside, read once per pass.
	// PIN: TestFindShuffleSlots_WillNotWallInABinAnOrderHasResolvedOnto
	var occupiedSkipped []*nodes.Node
	// Lanes dropped by the mouth consultation, kept apart because they are two
	// different findings: one is a lane somebody owns, the other is a lane nobody
	// could read. See the consultation in Pass 2.
	var mouthHeld, unseen []*nodes.Node
	occupied, oErr := db.LanesOccupiedInGroup(groupID)
	if oErr != nil {
		// Same disposition as the burial read below: cannot tell who is inside, so
		// cannot safely offer anything. Congestion, which waits and retries.
		return nil, fmt.Errorf("%w: could not read lane occupancy: %v", ErrNoShuffleSlot, oErr)
	}

	blocked, hErr := db.SlotsBlockedByHardClaims(groupID, claimant)
	if hErr != nil {
		// Cannot tell what is protected, so cannot safely offer anything. Reported
		// as congestion (which waits and retries) rather than geometry (which kills
		// the order) — the same disposition every other shortfall here takes.
		return nil, fmt.Errorf("%w: could not read hard claims: %v", ErrNoShuffleSlot, hErr)
	}

	// And not in front of an empty slot somebody is driving to fill: a sealed
	// empty slot stands in nobody's way, so no dig is ever raised against it.
	// PIN: TestFindShuffleSlots_WillNotSealAnEmptySlotSomebodyIsDrivingTo
	entombing, eErr := db.SlotsThatWouldEntombASpokenForSlot(groupID)
	if eErr != nil {
		return nil, fmt.Errorf("%w: could not read spoken-for slots: %v", ErrNoShuffleSlot, eErr)
	}

	// May a bin go on this slot at all, by the claim door's own test
	// (nodes.SlotTakeableSQL), read once per ask on first use. A stranger's
	// pending slot is offered only to a dig whose demand outranks the holder's
	// (DemandRank.Outranks), only after the free slots (rankTakes).
	// Scar: dispatch-parking-asks-the-claim-door
	// PIN: TestC2bPin_AYoungerDigNeverTakesAnOlderWaitersSlot
	var takeable map[int64]nodes.SlotTake
	var askerRank *orders.DemandRank
	isTakeable := func(id int64) (free, takeByRank bool, err error) {
		if takeable == nil {
			t, err := db.TakeableSlotsInGroup(groupID, claimant)
			if err != nil {
				return false, false, err
			}
			takeable = t
		}
		t := takeable[id]
		if t.Free {
			return true, false, nil
		}
		if t.Holder == 0 || rankFor == 0 {
			return false, false, nil
		}
		if askerRank == nil {
			r, err := orders.LoadDemandRank(db.DB, rankFor)
			if err != nil {
				return false, false, err
			}
			askerRank = &r
		}
		return false, askerRank.Outranks(orders.DemandRank{Priority: t.HolderPriority,
			CreatedAt: t.HolderCreatedAt, ID: t.HolderDemand}), nil
	}
	var rankTakes []*nodes.Node

	var available []*nodes.Node

	// An unreadable candidate is skipped and counted: if the pool then falls
	// short, the shortfall is congestion, which waits, not geometry, which
	// fails the order.
	unreadable := 0

	// Pass 1: direct physical children of the group (always accessible).
	// Reverse-iterate so any depth-carrying direct children are visited
	// deepest-first — matches the lane-FIFO invariant maintained in Pass 2.
	for i := len(children) - 1; i >= 0; i-- {
		c := children[i]
		if !c.Enabled || c.IsSynthetic || exclude[c.ID] {
			continue
		}
		ok, byRankOK, tErr := isTakeable(c.ID)
		if tErr != nil {
			return nil, fmt.Errorf("%w: could not read slot availability: %v", ErrNoShuffleSlot, tErr)
		}
		if byRankOK {
			rankTakes = append(rankTakes, c)
		}
		if !ok {
			continue
		}
		available = append(available, c)
		if len(available) >= count {
			return available, nil
		}
	}

	// Pass 2: an empty reachable slot in any lane. ListLaneSlots returns
	// depth ASC; the reverse walk takes the deepest first, because a bin at
	// depth 1 walls every deeper slot.
	for _, c := range children {
		if !c.Enabled || c.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		// Never park a blocker back into the lane it is dug out of: it would
		// still stand in front of the target.
		// PIN: TestNoReturnToADugLane_TheAssertionFires
		if c.ID == laneID {
			continue
		}
		// One robot per lane, asked here too: refused at admission, the dwell
		// would walk on to a shallower slot of the same lane and bury the one
		// it passed.
		// Scar: dispatch-parking-skips-occupied-lanes
		if occupied[c.ID] {
			occupiedSkipped = append(occupiedSkipped, c)
			continue
		}
		// The mouth is asked as well (DigAdmissible, admitMouth's own rule): a
		// lane with an ordinary inbound hold refuses a dig at admission, so
		// offering it costs a worse slot. Skipped on digHeldParking's re-walk.
		if askTheMouth {
			// nil staged-outside: a robot queued at this lane's mark makes it a
			// worse place to park, whether or not it is in the corridor yet.
			admissible, mErr := reservations.DigAdmissible(db.DB, c.ID, asker, nil)
			switch {
			case mErr != nil:
				// A lane whose mouth could not be read is not a candidate, and
				// not "full" either: the shortfall reports it apart.
				unseen = append(unseen, c)
				continue
			case !admissible:
				mouthHeld = append(mouthHeld, c)
				continue
			}
		}
		slots, err := db.ListLaneSlots(c.ID)
		if err != nil {
			unreadable++
			continue
		}
		for i := len(slots) - 1; i >= 0; i-- {
			slot := slots[i]
			if !slot.Enabled || exclude[slot.ID] {
				continue
			}
			// IN FRONT OF A BIN SOMEBODY IS COMING FOR. Strictly shallower is the
			// whole test: deeper slots in the same lane are behind it and cannot
			// bury it, so they stay usable. The set is computed once above, by the
			// same clause the store selector uses.
			if blocked[slot.ID] {
				continue
			}
			// Not in front of an empty slot somebody is driving to fill.
			if entombing[slot.ID] {
				continue
			}
			acc, err := db.IsSlotAccessible(slot.ID)
			if err != nil {
				unreadable++
				continue
			}
			if !acc {
				continue
			}
			// Availability after accessibility, where the per-candidate capacity
			// check used to sit: the set is read at the first candidate that would
			// have paid for that check, so no ask issues more statements than it
			// did.
			ok, byRankOK, tErr := isTakeable(slot.ID)
			if tErr != nil {
				return nil, fmt.Errorf("%w: could not read slot availability: %v", ErrNoShuffleSlot, tErr)
			}
			if byRankOK {
				rankTakes = append(rankTakes, slot)
			}
			if !ok {
				continue
			}
			available = append(available, slot)
			if len(available) >= count {
				return available, nil
			}
		}
	}

	// THE FREE SLOTS FELL SHORT: top up from the promises this dig outranks, in
	// walk order, and say which they are so the claim takes them explicitly.
	for _, s := range rankTakes {
		if len(available) >= count {
			break
		}
		available = append(available, s)
		if byRank != nil {
			byRank[s.ID] = true
		}
	}
	if len(available) < count {
		// Which shortfall? Re-run the walk over the unfiltered group to tell
		// "full" from "room only in a lane right of way removed": different
		// releasers, different causes. Refusal path only.
		if held := digHeldParking(db, laneID, groupID, children, count, len(available), asker, claimant, exclude); held != nil {
			return nil, held
		}
		// And for Hold B: a lane dropped because a robot is inside is a robot
		// about to leave, not a full group.
		if len(occupiedSkipped) > 0 {
			return nil, &LaneOccupiedParkingError{Lane: occupiedSkipped[0].Name, Short: count - len(available)}
		}
		// And the mouth's two, in that order: a lane somebody owns has a named
		// releaser; a lane nobody could read has none.
		if len(mouthHeld) > 0 {
			return nil, &LaneMouthHeldParkingError{
				Lane:  mouthHeld[0].Name,
				Short: count - len(available),
			}
		}
		if len(unseen) > 0 {
			names := make([]string, 0, len(unseen))
			for _, c := range unseen {
				names = append(names, c.Name)
			}
			return nil, &MouthUnreadableError{Lanes: names, Short: count - len(available)}
		}
		detail := ""
		if unreadable > 0 {
			detail = fmt.Sprintf(" (%d candidate(s) unreadable, treated as unusable)", unreadable)
		}
		return nil, fmt.Errorf("%w: need %d shuffle slots but only %d available%s", ErrNoShuffleSlot, count, len(available), detail)
	}
	return available, nil
}

// ErrLaneOccupiedParking is Hold B refusing: the parking this dig needs is in a
// lane a robot is inside. Transient; it clears when that robot drives out. The
// dwell reports it as itself (dig_dwell.go); at plan time plan.DigFits answers
// it as short, since the robot's exit is itself a scan trigger.
// PIN: TestC2aPin_ABuriedRetrieveWaitingForParkingHasOneWait
var ErrLaneOccupiedParking = plan.ErrLaneOccupiedParking

// LaneOccupiedParkingError names the lane that has to clear.
type LaneOccupiedParkingError struct {
	Lane  string
	Short int
}

func (e *LaneOccupiedParkingError) Error() string {
	return fmt.Sprintf("%s: %s is occupied and this dig is %d slot(s) short without it",
		ErrLaneOccupiedParking, e.Lane, e.Short)
}

func (e *LaneOccupiedParkingError) Unwrap() error { return ErrLaneOccupiedParking }

// ErrLaneMouthHeld is the mouth refusing: a lane this dig needs, a parking lane
// (LaneMouthHeldParkingError) or the dug lane itself (plan.DugMouthGrantedError),
// has its entry owned by another order. Transient: it clears when that order
// is done with the lane. Unlike ErrLaneOccupiedParking (a robot inside), the
// owner may not have set off yet.
var ErrLaneMouthHeld = plan.ErrLaneMouthHeld

// LaneMouthHeldParkingError names the lane whose mouth has to free.
type LaneMouthHeldParkingError struct {
	Lane  string
	Short int
}

func (e *LaneMouthHeldParkingError) Error() string {
	return fmt.Sprintf("%s: %s is held at the mouth and this dig is %d slot(s) short without it",
		ErrLaneMouthHeld, e.Lane, e.Short)
}

func (e *LaneMouthHeldParkingError) Unwrap() error { return ErrLaneMouthHeld }

// ErrMouthUnreadable is "cannot see", not "the group is full": a lane's mouth
// could not be read, so the pool could not be counted. Transient, never
// terminal: a failed read is not a fact about the plant's geometry.
// PIN: TestMouthConsultation_CannotSeeIsNotFull
var ErrMouthUnreadable = errors.New("the parking pool could not be counted: a lane's mouth could not be read")

// MouthUnreadableError names the lanes that went unseen.
type MouthUnreadableError struct {
	Lanes []string
	Short int
}

func (e *MouthUnreadableError) Error() string {
	return fmt.Sprintf("%s: %d slot(s) short with %d lane(s) unread (%s) — this is NOT a full group",
		ErrMouthUnreadable, e.Short, len(e.Lanes), strings.Join(e.Lanes, ", "))
}

func (e *MouthUnreadableError) Unwrap() error { return ErrMouthUnreadable }

// ErrDigHoldsTheParking is right of way refusing: this dig could park its
// blockers in a lane another order holds, and may not. The more specific
// sibling of ErrNoShuffleSlot (same wait, different releaser): a caller that
// names a cause to an operator tests this one first, because it names an
// order. The holder may be a dig row that is not an excavation's
// (DigParkingHeldError.HolderIsExcavation; CauseDemandHoldsParking says which).
var ErrDigHoldsTheParking = errors.New("the parking this dig needs is inside a lane another order holds")

// DigParkingHeldError carries who is holding the parking, so the wait can name
// its releaser instead of describing a shortage.
type DigParkingHeldError struct {
	Lane     string // a lane that would have satisfied the count, held by another order
	HolderID int64  // the order holding it, or 0 if it could not be read back
	Short    int    // how many slots short the pool came
	// HolderIsExcavation says which kind of dig row removed the lane: a
	// reshuffle's, or one that is not an excavation's (CauseDemandHoldsParking).
	// PIN: TestRightOfWay_NamesTheKindOfHolderItWasRefusedBy
	HolderIsExcavation bool
}

func (e *DigParkingHeldError) Error() string {
	holder := "a dig"
	if !e.HolderIsExcavation {
		holder = "a demand sourcing from it"
	}
	if e.HolderID != 0 {
		return fmt.Sprintf("%s: %d slot(s) short, and lane %s is held by %s (order %d)",
			ErrDigHoldsTheParking, e.Short, e.Lane, holder, e.HolderID)
	}
	return fmt.Sprintf("%s: %d slot(s) short, and lane %s is held by %s",
		ErrDigHoldsTheParking, e.Short, e.Lane, holder)
}

func (e *DigParkingHeldError) Unwrap() error { return ErrDigHoldsTheParking }

// parkingLaneOf digs the refused lane's name back out for the queue params,
// falling back to the lane being excavated when the error is not the typed one.
//
// The fallback is never silently wrong: a caller only reaches it when the
// outcome already said right of way refused, so a missing name means the typed
// error was lost in a wrap, and naming the dug lane is a poorer message rather
// than an incorrect one.
func parkingLaneOf(err error, fallback string) string {
	var held *DigParkingHeldError
	if errors.As(err, &held) && held.Lane != "" {
		return held.Lane
	}
	return fallback
}

// digHeldParking answers "would the pool have been wide enough without right
// of way", and names the lane the rule removed if so. nil when the group is
// honestly full; the caller then reports ErrNoShuffleSlot. It runs the walk
// (shuffleSlotsFrom) over the unfiltered group: naming any dig-held lane would
// blame right of way for a full group. A read failure loses the better cause
// and nothing else.
func digHeldParking(db *store.DB, laneID, groupID int64, unlocked []*nodes.Node, count, have int, asker reservations.DigAsker, claimant int64, exclude map[int64]bool) error {
	all, err := db.ListChildNodes(groupID)
	if err != nil {
		return nil
	}
	seen := make(map[int64]bool, len(unlocked))
	for _, c := range unlocked {
		seen[c.ID] = true
	}
	var removed []*nodes.Node
	for _, c := range all {
		if seen[c.ID] || c.ID == laneID || !c.Enabled {
			continue
		}
		removed = append(removed, c)
	}
	if len(removed) == 0 {
		return nil // nothing was excluded; the group really is full
	}
	// THE RE-WALK CANNOT RECURSE PAST ONE LEVEL, and that is structural rather than
	// lucky: it is handed `all`, so if it comes up short it re-enters here with
	// unlocked == all, the diff is empty, and this returns at the len(removed)==0
	// line above without walking again.
	if _, wErr := shuffleSlotsFrom(db, laneID, groupID, all, count, asker, asker.OrderID, claimant, skipTheMouth, exclude, nil); wErr != nil {
		return nil // the wider pool comes up short too — right of way is not the reason
	}

	// The pool WAS wide enough. Name a lane the rule removed, and the dig on it.
	c := removed[0]
	holder := int64(0)
	excavation := false
	if holds, hErr := reservations.ActiveMouthRows(db.DB, c.ID); hErr == nil {
		for _, h := range holds {
			if h.Mode == reservations.ModeDig {
				holder = h.OrderID
				excavation = reservations.IsExcavation(h.ReservedBy)
				break
			}
		}
	}
	return &DigParkingHeldError{
		Lane: c.Name, HolderID: holder, Short: count - have, HolderIsExcavation: excavation,
	}
}

// noClaimantYet is the claimant a plan-time ask passes to findShuffleSlots.
// The dig's legs do not exist yet, so no order's own holds are exempt: a slot
// the requester itself has reserved is one its legs' claims would be refused,
// since a slot reservation is exclusive per node and the legs are other orders.
const noClaimantYet int64 = 0

// ErrSlotNotInLane and ErrBlockerAtDisabledNode are configuration faults the
// excavation planner can hit: no amount of waiting resolves them. A slot in no
// lane has no corridor to dig; a blocker on a disabled node is an engineer's
// to move. They are sentinels because every other planUnbury failure is a
// read, which waits: a bare error would read as a stutter and park forever.
var ErrSlotNotInLane = errors.New("target slot is not in a lane")

// ErrBlockerAtDisabledNode — see ErrSlotNotInLane above for why it is a
// sentinel and how its disposition differs from a read failure.
var ErrBlockerAtDisabledNode = errors.New("a bin in front of the target is at a disabled node; an engineer must move it")

// NamelessSlotError is the third configuration fault of the same kind: a dig
// through a slot with no name, which no leg can be sent through (planUnbury).
// Its sentence is the one the advance ends such a leg with, so the demand says
// the same thing whichever of the two catches it, and it names the slot by id
// because a blank is not findable (plan.ConfigFailureID). A type rather than a
// sentinel because it carries the id.
type NamelessSlotError struct {
	SlotID int64
}

func (e *NamelessSlotError) Error() string {
	return plan.ConfigFailureID("name of source node", e.SlotID)
}

// isNamelessSlot reports whether err is a NamelessSlotError.
func isNamelessSlot(err error) bool {
	var nameless *NamelessSlotError
	return errors.As(err, &nameless)
}

// ErrNoShuffleSlot means the reshuffle has nowhere to park its blockers now:
// congestion, not a fault, so the order waits and retries.
// PIN: TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles
var ErrNoShuffleSlot = plan.ErrNoShuffleSlot
