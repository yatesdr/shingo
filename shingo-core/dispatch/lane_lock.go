package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// LaneLock asks and changes the dig hold on a lane. The durable row is the
// lock: a lane is held iff a dig-mode mouth reservation row exists for it, and
// the grant is AcquireLanes' transaction, under a transaction-scoped advisory
// lock on the lane. It lives in dispatch, not binresolver, because it writes
// rows. A production dig takes its lane in the parent's hand (digLaneTake).
// DigOwner, IsLocked and LockedBy ask whether the lane is held exclusively,
// which an order's shared outbound source hold answers no to; ExcavationOwner
// asks whether a reshuffle holds it (reservations.IsExcavation). A dig is
// refused by any other owner's hold, and a single-slot lane takes a row like
// any other.
type LaneLock struct {
	db *sql.DB
}

// NewLaneLockWithDB constructs the lane lock. The db is not optional — the rows
// ARE the lock, so there is nothing for a memory-only variant to be.
func NewLaneLockWithDB(db *sql.DB) *LaneLock {
	return &LaneLock{db: db}
}

// mirrorReservedBy tags the dig mouth rows the lane lock writes, the record of
// which kind of order wrote a dig row (reservations.IsExcavation reads it).
// Every production dig takes its lane through digLaneTake, so every dig row a
// door writes carries it.
const mirrorReservedBy = reservations.ByExcavation

// digLaneTake is a dig's lane, taken in the parent's hand: the dig-mode mouth
// row is written in the transaction that writes the legs (store.OpenCompoundTx),
// so a dig starts whole or not at all. The planner's DigAdmissible is the
// pre-check; the lane's advisory lock and admitMouth in this transaction are
// the arbiter, so of two digs planned against one lane exactly one commits
// (digLaneRefused). asker is the order the dig is raised for (its own holds
// are upgraded, not refused) and staged the orders at the lane's group marks.
// aim, when not zero, is the bin a coordinated demand's own dig uncovers
// (aimForDig), soft-reserved by the demand in the same transaction.
type digLaneTake struct {
	laneID int64
	asker  reservations.DigAsker
	staged reservations.StagedOutside
	aim    int64
}

// inTx is the lane step for ownerID's hand; nil for a nil take (a test
// fixture's compound). The lane is locked before the parent's row and admitted
// after it (store.CompoundLanes). The aim is the demand's own soft hold one pass
// early (the row its next pass writes anyway): it is the bin the dig row is
// kept for until that bin leaves the lane (holderComingForABinIn): a soft
// hold walls nothing from a committed robot (helpers.ComingForBinCommittedSQL).
// A conflict on it is not a refusal of the dig. When fit is not nil the
// plan-time verdict is re-asked on this transaction (plan.DigStillFits): +1
// SELECT per dig start.
func (t *digLaneTake) inTx(ownerID int64, fit *DigFit) *store.CompoundLanes {
	if t == nil {
		return nil
	}
	return &store.CompoundLanes{LaneIDs: []int64{t.laneID}, Admit: func(tx *sql.Tx) error {
		if fit != nil {
			now, err := store.DigFitFactsTx(tx, fit.GroupID, fit.LaneID, fit.FrontOf, fit.Asker, fit.Own.DemandID)
			if err != nil {
				return &plan.DigShortError{Blockers: fit.Blockers,
					Walk: fmt.Errorf("could not read the dig's facts in its hand: %w", err)}
			}
			if err := plan.DigStillFits(fit.Facts, now, fit.Lane, fit.Blockers, fit.Own); err != nil {
				return err
			}
		}
		if err := reservations.AdmitLockedLanesTx(tx, ownerID, reservations.ModeDig, t.asker,
			reservations.StagedOutsideByLane{t.laneID: t.staged}, mirrorReservedBy, t.laneID); err != nil {
			return err
		}
		if t.aim == 0 {
			return nil
		}
		if err := reservations.Acquire(tx, ownerID, ownerID, t.aim, "reserveForDispatch"); err != nil &&
			!errors.Is(err, reservations.ErrReservationConflict) {
			return err
		}
		return nil
	}}
}

// aimForDig is the bin a dig raised for requester should soft-reserve in the
// requester's name: binID for a coordinated demand that has not been sent, 0
// otherwise. A plain buried retrieve carries its aim on its row and its fetch is
// one of its own legs; a gate-staged requester has been sent and holds what its
// hand took.
func aimForDig(requester *orders.Order, binID int64) int64 {
	if requester == nil || !IsCoordinated(requester) || IsGateStaged(requester) {
		return 0
	}
	return binID
}

// digLaneRefused reports a dig whose lane step refused: another holder owns the
// lane, or the parent ended under it. Nothing was written. Any other error out
// of the compound write is the store's (a blocker refusal, a fault).
func digLaneRefused(err error) bool {
	return errors.Is(err, reservations.ErrReservationConflict) || errors.Is(err, reservations.ErrOwnerEnded)
}

// TryLock attempts to lock a lane for a given order. Returns false if the lane
// is already held — by another dig, or by an ordinary order's mouth hold.
//
// A read/write error also returns false: FAIL CLOSED. Refusing to start a dig is
// recoverable (the caller queues and retries); starting one on a lane whose
// state could not be established is not.
func (l *LaneLock) TryLock(laneID, orderID int64) bool {
	// nil beside Anyone, and for the same reason: no asker, so no exemption. A
	// fixture parking a foreign dig means the owner-blind question.
	return l.TryLockFor(laneID, orderID, reservations.Anyone, nil)
}

// TryLockFor is TryLock for a dig raised to rescue a particular order:
// beneficiary's own mouth holds do not refuse it.
//
// NO PRODUCTION DIG COMES THROUGH HERE ANY MORE: a dig takes its lane in the
// parent's hand, with its legs (digLaneTake), carrying the same asker. This is
// the standalone form a test fixture uses to park a dig on a lane; TryLock above
// is its beneficiary-less form.
//
// The rule and its limits live on reservations.AcquireLanesFor; this only
// carries the asker down to it.
func (l *LaneLock) TryLockFor(laneID, orderID int64, beneficiary reservations.DigAsker, stagedOutside reservations.StagedOutside) bool {
	// Single-lane by construction, so the by-lane map is this one entry. Keeping
	// the flat set in this signature is deliberate: a caller that has one lane in
	// hand should not have to build a map to say something about it.
	err := reservations.AcquireLanesFor(l.db, orderID, reservations.ModeDig, beneficiary,
		reservations.StagedOutsideByLane{laneID: stagedOutside}, mirrorReservedBy, laneID)
	if err == nil {
		return true
	}
	if !errors.Is(err, reservations.ErrReservationConflict) && !errors.Is(err, reservations.ErrOwnerEnded) {
		log.Printf("lanelock: acquire failed for lane %d order %d: %v (treated as held)", laneID, orderID, err)
	}
	return false
}

// Unlock releases the lane if it is held by orderID: ReleaseLane's WHERE names
// the owner, so a release aimed at another order's lane deletes nothing. It is
// the one path that drops a dig claim; the per-block handoff
// (ReleaseLaneHandoff) exempts the dig mode.
func (l *LaneLock) Unlock(laneID, orderID int64) {
	if err := reservations.ReleaseLane(l.db, orderID, laneID); err != nil {
		log.Printf("lanelock: release failed for lane %d order %d: %v", laneID, orderID, err)
	}
}

// UnlockByOwner releases every lane held by the given order, looked up by
// owner, and returns the lanes it freed (none on a failure). The owner is the
// whole key: deriving the lane from the order's children or a plan named a
// superseded lane after a re-plan and leaked the rest. The returned lanes are
// the caller's to re-evaluate: a dropped dig lock is a lane-clearing event
// nothing else produces.
func (l *LaneLock) UnlockByOwner(orderID int64) []int64 {
	freed, err := reservations.ReleaseLanesByOwner(l.db, orderID)
	if err != nil {
		log.Printf("lanelock: release-by-owner failed for order %d: %v", orderID, err)
		return nil
	}
	return freed
}

// LanesHeldBy snapshots the lanes this order holds, for a caller that will tear
// the order down and then needs to wake whoever was waiting behind those lanes.
//
// TAKE IT BEFORE THE TEARDOWN. Terminalizing an order deletes its reservations
// in the same transaction as the status write, so this read is empty for any
// order that has already been failed or confirmed — and an empty answer there
// is indistinguishable from "held nothing", which is how a dropped lane silently
// wakes nobody.
//
// A read failure returns nothing, which costs a wake-up rather than correctness.
func (l *LaneLock) LanesHeldBy(orderID int64) []int64 {
	held, err := reservations.LanesHeldByOwner(l.db, orderID)
	if err != nil {
		log.Printf("lanelock: lanes-held read failed for order %d: %v", orderID, err)
		return nil
	}
	return held
}

// DigOwner returns the order ID holding the dig on this lane, 0 if unheld, and
// the read error UNANSWERED. One row read, and the only one: IsLocked and
// LockedBy are dispositions over this, not second spellings of the query.
//
// It exists because the two dispositions below disagree, on purpose, and a
// caller that can PROPAGATE the failure wants neither of them. The lane-gate
// retrieve classifier is that caller: its own error return already means "leave
// the order parked", so handing it a fabricated answer would replace a correct
// disposition with a guess.
func (l *LaneLock) DigOwner(laneID int64) (int64, error) {
	return reservations.DigHoldOwner(l.db, laneID)
}

// ExcavationOwner returns the order whose excavation holds this lane, or 0 when
// none does. Not a keep-out read: DigOwner answers whether anything may enter,
// and a dig row not tagged as an excavation excludes as hard. This names a hold
// to a person (digWaitFor's clause, blockerIsWalledByThisDig's verdict). Its
// read error is returned.
func (l *LaneLock) ExcavationOwner(laneID int64) (int64, error) {
	return reservations.ExcavationOwner(l.db, laneID)
}

// IsLocked reports whether a dig holds this lane.
//
// FAILS CLOSED: an unreadable lane reports LOCKED. Every caller uses this to
// decide whether to keep out, and "I could not tell" must not read as "go
// ahead". The scanning callers do not come through here — they filter dig-held
// lanes out of their candidate query instead, so this is only ever asked about
// one lane the caller already has in hand.
func (l *LaneLock) IsLocked(laneID int64) bool {
	owner, err := l.DigOwner(laneID)
	if err != nil {
		log.Printf("lanelock: dig-hold read failed for lane %d: %v (treated as held)", laneID, err)
		return true
	}
	return owner != 0
}

// CanTake reports whether TryLock would currently succeed for this lane: the
// pre-check a caller needs before durable work, which IsLocked is not
// (IsLocked asks only whether a dig holds the lane; TryLock refuses any other
// owner's row). It fails closed on a read error, and it is not a claim:
// AcquireLanes under the advisory lock still arbitrates.
// PIN: TestWindow3_OrdinaryMouthHoldRefusesTheHealBeforeMintingAParent
func (l *LaneLock) CanTake(laneID int64) bool {
	// nil beside Anyone — see TryLock. The pre-check and the acquire keep the
	// same pairing in their blind forms as in their aware ones.
	return l.CanTakeFor(laneID, reservations.Anyone, nil)
}

// CanTakeFor is CanTake for a dig raised to rescue a particular order: the
// pre-check paired with the dig's lane step (digLaneTake), with the same
// exemption, so the pre-check does not refuse digs the acquire would admit.
// stagedOutside is a parameter so both halves use the one set the caller
// computed.
func (l *LaneLock) CanTakeFor(laneID int64, beneficiary reservations.DigAsker, stagedOutside reservations.StagedOutside) bool {
	ok, err := reservations.DigAdmissible(l.db, laneID, beneficiary, stagedOutside)
	if err != nil {
		log.Printf("lanelock: dig-admissible read failed for lane %d: %v (treated as held)", laneID, err)
		return false
	}
	return ok
}

// LockedBy returns the order ID holding the dig, or 0 if unheld.
//
// Unlike IsLocked this returns 0 on a read error, because its callers compare
// the result against a specific order id and a fabricated non-zero owner would
// be a wrong ANSWER rather than a cautious one. A 0 fails those comparisons,
// which is the cautious outcome there.
func (l *LaneLock) LockedBy(laneID int64) int64 {
	owner, err := l.DigOwner(laneID)
	if err != nil {
		log.Printf("lanelock: dig-hold read failed for lane %d: %v (reporting unheld)", laneID, err)
		return 0
	}
	return owner
}
