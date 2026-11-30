package plan

import (
	"errors"
	"fmt"

	"shingocore/domain"
)

// dig.go: does this dig fit? The plan-time verdict on an excavation, asked
// before the dig takes a lane, lifts a bin or writes a leg:
// len(blockers) + own <= reachable, with the blockers' slots then held on
// paper, a pool short for any reason answered short, and a lane whose mouth is
// granted to a released placer not diggable. The design is docs/lanes.md,
// "Does this dig fit".
// PIN: TestDigFits_CountsTheDemandsOwnDropLikeABlocker
// PIN: TestC2bPin_TheJamOf959And963 (dispatch)
// PIN: TestC2aPin_ADigIsNotAdmittedOnALaneWhoseMouthIsGranted (dispatch)

// ErrNoShuffleSlot is the verdict "this dig does not fit the group's parking
// now". Dispatch parks the demand under CauseNoShuffleSlot; a slot freeing in
// the group releases it.
var ErrNoShuffleSlot = errors.New("no free shuffle slot")

// ErrLaneOccupiedParking is the shuffle walk's Hold B refusal: the parking a
// dig needs is in a lane a robot is inside. DigFits answers it as short; the
// dwell reads it as itself.
var ErrLaneOccupiedParking = errors.New("the parking this dig needs is in a lane a robot is inside")

// ErrLaneMouthHeld is a lane whose mouth another order holds. The shuffle walk
// says it of a parking lane (dispatch.LaneMouthHeldParkingError); the verdict
// says it of the dug lane itself (DugMouthGrantedError).
var ErrLaneMouthHeld = errors.New("a lane this dig needs has its mouth held by another order")

// DigDB is the verdict's own read: one statement (store.DB.DigFitFacts).
type DigDB interface {
	DigFitFacts(groupID, laneID int64, frontOf int, asker domain.DigAsker, demandID int64) (domain.DigFitFacts, error)
}

// Parking is dispatch's shuffle walk, asked whether need slots are reachable
// now: nil when they are, else why not. It reads; it writes nothing.
type Parking func(need int) error

// DigShortError is a dig that does not fit: what it needed, and the walk's own
// account of the shortfall. It unwraps to ErrNoShuffleSlot and to nothing else,
// so no caller at plan time reads a short pool as one of the walk's narrower
// refusals.
type DigShortError struct {
	Blockers int
	Own      int
	Walk     error
}

func (e *DigShortError) Error() string {
	walk := e.Walk.Error()
	if !errors.Is(e.Walk, ErrNoShuffleSlot) {
		walk = ErrNoShuffleSlot.Error() + ": " + walk
	}
	return fmt.Sprintf("%s (this dig needs %d: %d blocker(s) + %d for the demand's own drop)",
		walk, e.Blockers+e.Own, e.Blockers, e.Own)
}

func (e *DigShortError) Unwrap() error { return ErrNoShuffleSlot }

// DugMouthGrantedError is a dig refused because its own lane's mouth is
// granted to a placer not yet landed. It unwraps to ErrLaneMouthHeld.
type DugMouthGrantedError struct {
	Lane   string
	Slot   string
	Holder int64
}

func (e *DugMouthGrantedError) Error() string {
	return fmt.Sprintf("%s: %s's slot %s is granted to order %d, not yet landed",
		ErrLaneMouthHeld, e.Lane, e.Slot, e.Holder)
}

func (e *DugMouthGrantedError) Unwrap() error { return ErrLaneMouthHeld }

// DigFits answers whether a dig of blockers bins out of lane fits now; frontOf
// is the depth of the deepest of them, behind which a granted slot is the
// dig's purpose, not its hazard. nil
// means it fits. A *DugMouthGrantedError means the lane's mouth is granted to
// another order. A *DigShortError means the group's parking is short. Any
// other error is the walk's narrower refusal (parking another dig or demand
// holds, a mouth held or unread), passed through for its own cause.
func DigFits(db DigDB, groupID int64, lane string, laneID int64, blockers, frontOf int, asker domain.DigAsker, own domain.OwnDrop, parking Parking) (domain.DigFitFacts, error) {
	defer observe(db, "dig-fits")()
	facts, err := db.DigFitFacts(groupID, laneID, frontOf, asker, own.DemandID)
	if err != nil {
		// Cannot tell what is owed or granted, so cannot say the dig fits: a
		// wait, the disposition every other read on this path takes.
		return facts, &DigShortError{Blockers: blockers, Walk: fmt.Errorf("could not read the dig's facts: %w", err)}
	}
	if facts.GrantedTo != 0 {
		return facts, &DugMouthGrantedError{Lane: lane, Slot: facts.GrantedSlot, Holder: facts.GrantedTo}
	}
	mine := own.Owed(facts)
	err = parking(blockers + mine)
	switch {
	case err == nil:
		return facts, nil
	case errors.Is(err, ErrNoShuffleSlot), errors.Is(err, ErrLaneOccupiedParking):
		return facts, &DigShortError{Blockers: blockers, Own: mine, Walk: err}
	}
	return facts, err
}

// DigStillFits is the verdict re-asked in the dig's hand: the facts read again
// on the transaction that starts the dig, against the ones the plan-time
// verdict passed on. nil means nothing it counted has changed against it; a
// *DugMouthGrantedError means the lane's mouth was granted since; a
// *DigShortError means the demand's own drop (own.Owed, counted on both sides)
// needs more room, which happens only if the demand gave up a slot it held in
// the group since the plan. The blockers' parking is not re-asked: the legs'
// pencils hold it in this same transaction, and a slot another dig or a store
// took since the walk refuses the pencil's insert (store.ParkingTakenError).
func DigStillFits(planned, now domain.DigFitFacts, lane string, blockers int, own domain.OwnDrop) error {
	if now.GrantedTo != 0 {
		return &DugMouthGrantedError{Lane: lane, Slot: now.GrantedSlot, Holder: now.GrantedTo}
	}
	was, is := own.Owed(planned), own.Owed(now)
	if is > was {
		return &DigShortError{Blockers: blockers, Own: is, Walk: fmt.Errorf(
			"%w: the demand's own drop needs %d slot(s) in the group, %d more than when this dig was planned",
			ErrNoShuffleSlot, is, is-was)}
	}
	return nil
}
