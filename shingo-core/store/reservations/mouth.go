package reservations

import (
	"database/sql"
	"fmt"
	"slices"

	"shingo/protocol/clock"
)

// Mode is a mouth reservation's work direction, the reservations.mode column.
// Only mouth rows carry a mode; bin and slot rows leave it NULL.
//
//	inbound  — the owner drops into the lane (its in-lane blocks are dropoffs)
//	outbound — the owner picks from the lane (its in-lane blocks are pickups)
//	dig      — the owner holds the lane exclusively: a dig admits no other
//	           holder and no other holder admits a dig
//
// PIN: TestMouth_DigExcludesEveryone
type Mode string

const (
	ModeInbound  Mode = "inbound"
	ModeOutbound Mode = "outbound"
	ModeDig      Mode = "dig"
)

// The reserved_by tags a lane's rows carry. A mode='dig' mouth row means the
// lane is held exclusively, by a reshuffle or by a demand's source hold, and
// both exclude alike (admitMouth). The tag says which it is, for the readers
// that name the hold to a person (the lane-hold cause classifier, admission's
// refusal): a source hold reported as an excavation sends an engineer looking
// for a dig that was never planned.
// PIN: TestDigLockTags_MatchTheReservedByTags
const (
	// ByExcavation tags a reshuffle compound working this lane, written by the
	// dig's lane step in the parent's hand (dispatch digLaneTake).
	ByExcavation = "lanelock"
	// BySourceLock tags a demand's source hold: an ordinary demand owns the lane
	// it resolved onto. Exclusive, and not an excavation. Written by the lane gate.
	BySourceLock = "lanegate"
	// ByDigHandoff tags the outbound row a finished dig hands to the bin's
	// collector (HandOffLaneToPicker). Never a dig row.
	ByDigHandoff = "dighandoff"
	// ByDigParking tags a dig leg's parking slot, pencilled at its dig's birth
	// (a slot row, not a mouth row; store.pencilParkingTx).
	ByDigParking = "digParking"
)

// IsExcavation reports whether a mouth row's reserved_by tag says a reshuffle
// owns the lane, as opposed to a source hold. An untagged row is not an
// excavation: every caller only names a refusal already made elsewhere, and
// "source lock" on an unknown tag costs a reader a question, never a robot.
// PIN: TestLaneHoldKind_ASourceLockIsNotAnExcavation
func IsExcavation(reservedBy string) bool { return reservedBy == ByExcavation }

// MouthHold is one active mouth row on a lane: the owning order, its mode, and
// the tag saying which kind of hold it is (see IsExcavation).
type MouthHold struct {
	OrderID    int64
	Mode       Mode
	ReservedBy string
}

// AcquireLanes takes a mode-tagged mouth hold on each lane for owner, all or
// nothing: AcquireLanesFor with no beneficiary and no staged set, the
// owner-blind rule (a test door, shared/scripts/repolint/test-only-doors.txt).
// Admission, per lane, against the other owners' active mouth rows (admitMouth):
//
//	free (no other rows)                       → admit (insert a row)
//	held, all same mode, neither side dig      → admit, share (insert a row)
//	held different-mode, or dig on either side → ErrReservationConflict
//
// Every lane yields a row, a single-slot one included: a dig parks blockers in
// single-slot lanes. PIN: TestMouth_Depth1IsGatedLikeAnyOtherLane
// A mouth row is inserted 'confirmed' (no paired hard-claim step). On
// ErrReservationConflict the caller requeues; any other error is transient.
func AcquireLanes(db *sql.DB, owner int64, mode Mode, reservedBy string, laneIDs ...int64) error {
	// Anyone and a nil staged set: a caller with no order in hand exempts nobody.
	return AcquireLanesFor(db, owner, mode, Anyone, nil, reservedBy, laneIDs...)
}

// AcquireLanesFor is AcquireLanes for a hold taken on behalf of another order:
// beneficiary's own mouth rows do not refuse it, and nobody else's are excused.
// A dig is raised to rescue a demand that often holds the very lane the dig must
// take; owner-blind, the rescue is refused by the order it rescues.
// PIN: TestMouth_BeneficiaryOwnHoldDoesNotRefuseItsOwnDig
//
//	service dig (owner ≠ beneficiary): the dweller's row is skipped and the
//	  dig's row is inserted beside it, two rows (HandOffLaneToPicker expects it)
//	plain dig (owner == beneficiary): the owner's weaker row is upgraded to
//	  dig, one owner, one row (PIN: TestMouth_PlainDigUpgradesTheOwnersOwnHold)
//
// Each lane is locked (LockLanesTx) and admitted in one transaction, so a
// conflict on any lane rolls every lane back.
// PIN: TestMouth_AllOrNothingMultiLane
// The row does not record its beneficiary, so the exemption runs one way: the
// dweller re-asking for its own outbound hold is refused by the dig.
func AcquireLanesFor(db *sql.DB, owner int64, mode Mode, beneficiary DigAsker, stagedOutside StagedOutsideByLane, reservedBy string, laneIDs ...int64) error {
	if len(sortedUniqueLanes(laneIDs)) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("reservations acquire-lanes: begin: %w", err)
	}
	defer tx.Rollback() // no-op once committed; the rollback makes it all-or-nothing
	// Each lane is locked just before it is admitted, so a conflict on an early
	// lane returns without locking the later ones.
	for _, lane := range sortedUniqueLanes(laneIDs) {
		if err := LockLanesTx(tx, lane); err != nil {
			return err
		}
		if err := admitLockedLane(tx, lane, owner, mode, beneficiary, stagedOutside, reservedBy); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reservations acquire-lanes: commit: %w", err)
	}
	return nil
}

// LockLanesTx takes each lane's transaction-scoped advisory lock on the
// caller's transaction, in ascending id order with duplicates removed, so two
// multi-lane lockers cannot deadlock; two acquirers of one lane serialize on it.
// PIN: TestMouth_ConcurrentRaceOneWinner
// AcquireLanesFor, dispatch.acquireHand (its lanes' locks first, before the
// order row, then AdmitLockedLanesTx) and store's compound writers lock through
// it; HandOffLaneToPicker takes its one lane's lock itself. The locks are held
// until the caller commits or rolls back; a crash cannot strand them.
func LockLanesTx(tx *sql.Tx, laneIDs ...int64) error {
	for _, lane := range sortedUniqueLanes(laneIDs) {
		// Serializes concurrent acquirers of this lane, and orders every
		// transaction that takes a lane and an order row the same way: the lane
		// first (HandOffLaneToPicker, the hand).
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, lane); err != nil {
			return fmt.Errorf("reservations acquire-lanes: lock lane %d: %w", lane, err)
		}
	}
	return nil
}

// AdmitLockedLanesTx is AcquireLanesFor's admission and mouth writes on the
// caller's transaction, for lanes whose advisory locks the caller already holds
// (LockLanesTx). It takes no lock of its own: a lock taken early is not taken
// again. For dispatch.acquireHand the transaction is the whole hand, so the lane
// is decided together with the slot, the bins and the status, and a refusal
// anywhere in the hand leaves no mouth row behind.
//
// ErrReservationConflict is returned without undoing earlier lanes in the same
// call; the caller's rollback does that.
func AdmitLockedLanesTx(tx *sql.Tx, owner int64, mode Mode, beneficiary DigAsker, stagedOutside StagedOutsideByLane, reservedBy string, laneIDs ...int64) error {
	for _, lane := range sortedUniqueLanes(laneIDs) {
		if err := admitLockedLane(tx, lane, owner, mode, beneficiary, stagedOutside, reservedBy); err != nil {
			return err
		}
	}
	return nil
}

// admitLockedLane admits owner to one lane whose advisory lock this transaction
// holds, and writes its mouth row.
func admitLockedLane(tx *sql.Tx, lane, owner int64, mode Mode, beneficiary DigAsker, stagedOutside StagedOutsideByLane, reservedBy string) error {
	// PER LANE, not once for the call: "standing outside" is true of one
	// corridor at a time. See StagedOutsideByLane.
	verdict, err := admitMouth(tx, lane, owner, mode, beneficiary, stagedOutside.On(lane))
	if err != nil {
		return err
	}
	switch verdict {
	case admitIdempotent:
		// The hold stands. An excavation tag is written over a source-lock
		// one (a demand digging the lane it already holds is an excavation);
		// no other tag is written here, so a live dig's legs re-entering
		// through the lane gate leave the row an excavation.
		// PIN: TestLaneHoldKind_ASourceLockIsNotAnExcavation
		if IsExcavation(reservedBy) {
			// A row lock on the owner's own mouth row: the owner test comes
			// first in the statement (OwnerLiveSQL's lock-order rule).
			var live bool
			if err := tx.QueryRow(
				`WITH live AS (SELECT `+OwnerLiveSQL(2)+` AS ok),
				 upd AS (UPDATE reservations SET reserved_by=$1
				  WHERE order_id=$2 AND resource_kind='mouth' AND node_id=$3
				    AND state IN ('pending','confirmed')
				    AND COALESCE(reserved_by, '') <> $1
				    AND (SELECT ok FROM live)
				  RETURNING 1)
				 SELECT (SELECT ok FROM live), (SELECT count(*) FROM upd)`,
				reservedBy, owner, lane,
			).Scan(&live, new(int)); err != nil {
				return fmt.Errorf("reservations acquire-lanes: promote lane %d: %w", lane, err)
			}
			if !live {
				return ErrOwnerEnded
			}
		}
		return nil // owner already holds this lane in this mode
	case admitConflict:
		return ErrReservationConflict
	case admitUpgrade:
		// The owner holds this lane in a weaker mode and is now digging it for
		// itself. UPDATE rather than INSERT: one owner on one lane is one row.
		var live bool
		if err := tx.QueryRow(
			`WITH live AS (SELECT `+OwnerLiveSQL(3)+` AS ok),
			 upd AS (UPDATE reservations SET mode=$1, reserved_by=$2
			  WHERE order_id=$3 AND resource_kind='mouth' AND node_id=$4
			    AND state IN ('pending','confirmed')
			    AND (SELECT ok FROM live)
			  RETURNING 1)
			 SELECT (SELECT ok FROM live), (SELECT count(*) FROM upd)`,
			string(mode), reservedBy, owner, lane,
		).Scan(&live, new(int)); err != nil {
			return fmt.Errorf("reservations acquire-lanes: upgrade lane %d: %w", lane, err)
		}
		if !live {
			return ErrOwnerEnded
		}
	case admitFresh:
		res, err := tx.Exec(
			`INSERT INTO reservations (order_id, resource_kind, node_id, state, reserved_by, mode, created_at)
			 SELECT $1, 'mouth', $2, 'confirmed', $3, $4, $5 WHERE `+OwnerLiveSQL(1),
			owner, lane, reservedBy, string(mode), clock.Now().UTC(),
		)
		if err != nil {
			return fmt.Errorf("reservations acquire-lanes: insert lane %d: %w", lane, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrOwnerEnded // the whole call rolls back: nothing is held for an ended order
		}
	}
	return nil
}

type mouthVerdict int

const (
	admitFresh mouthVerdict = iota
	admitIdempotent
	admitUpgrade
	admitConflict
)

// admitMouth reads the lane's active mouth rows and applies the admission rule
// for (owner, mode), on behalf of beneficiary. It must be called with the lane's
// advisory lock held. Pass Anyone for a hold taken for nobody in particular,
// which is the owner-blind rule this had before beneficiaries existed.
func admitMouth(tx *sql.Tx, laneID, owner int64, mode Mode, beneficiary DigAsker, stagedOutside StagedOutside) (mouthVerdict, error) {
	holders, err := activeMouthRows(tx, laneID)
	if err != nil {
		return admitConflict, err
	}
	ownerHolds := false
	ownerHoldsOtherMode := Mode("")
	for _, h := range holders {
		if h.OrderID == owner {
			if h.Mode == mode {
				ownerHolds = true
				continue // our own row — idempotent
			}
			// An order holds one mode per lane. Decided after the loop: a
			// foreign conflict is the stronger refusal and wins whichever row
			// activeMouthRows returns first.
			ownerHoldsOtherMode = h.Mode
			continue
		}
		if beneficiary.Owns(h.OrderID) {
			// The order this hold is taken for: its own row does not refuse
			// its own rescue (AcquireLanesFor).
			continue
		}
		// A dig is not refused by a non-dig row whose owner is staged at this
		// lane's mark: that robot is outside the corridor. The row stays and
		// still reads "still coming" to the release pass (StagedOutside).
		// PIN: TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder
		if mode == ModeDig && h.Mode != ModeDig && stagedOutside.Has(h.OrderID) {
			continue
		}
		// A different owner holds the lane. dig excludes everyone (either side);
		// otherwise only an exact same-mode share is admitted.
		if mode == ModeDig || h.Mode == ModeDig || h.Mode != mode {
			return admitConflict, nil
		}
	}
	if ownerHoldsOtherMode != "" {
		if mode == ModeDig && beneficiary.Owns(owner) {
			// The owner digs the lane for itself while holding it in a weaker
			// mode (the plain dig): upgrade the row it has.
			return admitUpgrade, nil
		}
		// A caller bug: surfaced rather than inserting a second row.
		return admitConflict, fmt.Errorf(
			"reservations acquire-lanes: order %d already holds lane %d as %s, cannot also hold as %s",
			owner, laneID, ownerHoldsOtherMode, mode)
	}
	if ownerHolds {
		return admitIdempotent, nil
	}
	return admitFresh, nil
}

// DigAdmissible reports whether a dig could take laneID right now: the cheap
// pre-check for the question admitMouth answers under the lane's advisory lock,
// asked of the same rows (activeMouthRows) with the same beneficiary and mark
// exemptions, so a caller does not pay for an order row to learn the answer. A
// dig excludes every other owner, so any other active mouth row refuses it. A
// read error reports not admissible. Pass Anyone for a dig serving nobody in
// particular.
// PIN: TestDigAdmissible_AgreesWithTheAcquireAboutTheBeneficiary
func DigAdmissible(q Queryer, laneID int64, beneficiary DigAsker, stagedOutside StagedOutside) (bool, error) {
	holders, err := activeMouthRows(q, laneID)
	if err != nil {
		return false, err
	}
	for _, h := range holders {
		if beneficiary.Owns(h.OrderID) {
			continue
		}
		// admitMouth's mark exemption (StagedOutside): a pre-check that
		// answers differently from the acquire churns order rows.
		if h.Mode != ModeDig && stagedOutside.Has(h.OrderID) {
			continue
		}
		return false, nil
	}
	return true, nil
}

// activeMouthRows returns the active (pending or confirmed) mouth holds on laneID.
func activeMouthRows(q Queryer, laneID int64) ([]MouthHold, error) {
	rows, err := q.Query(
		`SELECT order_id, mode, COALESCE(reserved_by, '') FROM reservations
		 WHERE resource_kind='mouth' AND node_id=$1 AND state IN ('pending','confirmed')
		 ORDER BY order_id`,
		laneID,
	)
	if err != nil {
		return nil, fmt.Errorf("reservations active-mouth-rows: %w", err)
	}
	defer rows.Close()
	var out []MouthHold
	for rows.Next() {
		var h MouthHold
		var mode sql.NullString
		if err := rows.Scan(&h.OrderID, &mode, &h.ReservedBy); err != nil {
			return nil, fmt.Errorf("reservations active-mouth-rows scan: %w", err)
		}
		h.Mode = Mode(mode.String)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ActiveMouthRows returns the active mouth holds on laneID: who holds the lane,
// in what mode, under which tag. Safe to call outside the acquire tx.
func ActiveMouthRows(q Queryer, laneID int64) ([]MouthHold, error) {
	return activeMouthRows(q, laneID)
}

// ReleaseLane deletes owner's mouth row on laneID, whatever its mode: the
// per-visit release, and LaneLock.Unlock's end of a dig. A release aimed with
// the wrong owner deletes nothing. Idempotent.
// PIN: TestMouth_ReleaseIsOwnerScoped
func ReleaseLane(db Execer, owner, laneID int64) error {
	_, err := db.Exec(
		`DELETE FROM reservations WHERE order_id=$1 AND resource_kind='mouth' AND node_id=$2`,
		owner, laneID,
	)
	if err != nil {
		return fmt.Errorf("reservations release-lane: %w", err)
	}
	return nil
}

// ReleaseLaneHandoff is ReleaseLane for the per-block early handoff: it deletes
// owner's mouth row on laneID unless that row is a dig claim. A plain order's
// hold ends when its bin has cleared the lane; a dig's spans the whole
// reshuffle, and laneOwnerFor routes a child leg's block progress to the
// compound parent, so a mode-blind delete here would drop the parent's dig row
// at its first leg's pickup. The mode test is in the DELETE, so nothing comes
// between deciding and deleting. Ending a dig is ReleaseLane's job.
// PIN: TestDigRow_SurvivesChildPickup
func ReleaseLaneHandoff(db Execer, owner, laneID int64) error {
	_, err := db.Exec(
		`DELETE FROM reservations
		 WHERE order_id=$1 AND resource_kind='mouth' AND node_id=$2
		   AND COALESCE(mode, '') <> $3`,
		owner, laneID, string(ModeDig),
	)
	if err != nil {
		return fmt.Errorf("reservations release-lane-handoff: %w", err)
	}
	return nil
}

// ReleaseLanesByOwner deletes all of owner's mouth rows (any mode, any lane),
// LaneLock.UnlockByOwner's cleanup, and returns the lane node ids it freed, in
// no particular order. A release is a lane-clearing event an order dwelling at
// the lane's mark waits on, so the caller needs the lanes to wake their
// dwellers; one DELETE ... RETURNING keeps the set released and the set
// reported the same. A caller with nothing to wake ignores them. Idempotent.
func ReleaseLanesByOwner(db Queryer, owner int64) ([]int64, error) {
	rows, err := db.Query(
		`DELETE FROM reservations WHERE order_id=$1 AND resource_kind='mouth' RETURNING node_id`, owner)
	if err != nil {
		return nil, fmt.Errorf("reservations release-lanes-by-owner: %w", err)
	}
	defer rows.Close()

	var freed []int64
	for rows.Next() {
		var laneID int64
		if err := rows.Scan(&laneID); err != nil {
			return nil, fmt.Errorf("reservations release-lanes-by-owner scan: %w", err)
		}
		freed = append(freed, laneID)
	}
	return freed, rows.Err()
}

// LanesHeldByOwner returns the lane node ids this order holds a mouth row on,
// in no particular order: the snapshot half of a teardown. TerminalizeOrder
// deletes an order's reservations with its status write, so a caller that must
// wake whoever waited behind the lanes asks this before the disposition.
func LanesHeldByOwner(q Queryer, owner int64) ([]int64, error) {
	rows, err := q.Query(
		`SELECT node_id FROM reservations WHERE order_id=$1 AND resource_kind='mouth'`, owner)
	if err != nil {
		return nil, fmt.Errorf("reservations lanes-held-by-owner: %w", err)
	}
	defer rows.Close()

	var held []int64
	for rows.Next() {
		var laneID int64
		if err := rows.Scan(&laneID); err != nil {
			return nil, fmt.Errorf("reservations lanes-held-by-owner scan: %w", err)
		}
		held = append(held, laneID)
	}
	return held, rows.Err()
}

// DigHold is one active dig mouth row: the lane node and its owning order.
type DigHold struct {
	LaneID  int64
	OrderID int64
}

// ListDigHolds returns every active dig mouth hold across all lanes, by lane.
// The dig standoff tripwire reads it (dispatch/dig_standoff_tripwire.go).
func ListDigHolds(q Queryer) ([]DigHold, error) {
	rows, err := q.Query(
		`SELECT node_id, order_id FROM reservations
		 WHERE resource_kind='mouth' AND mode=$1 AND state IN ('pending','confirmed')
		 ORDER BY node_id`, string(ModeDig))
	if err != nil {
		return nil, fmt.Errorf("reservations list-dig-holds: %w", err)
	}
	defer rows.Close()
	var out []DigHold
	for rows.Next() {
		var h DigHold
		if err := rows.Scan(&h.LaneID, &h.OrderID); err != nil {
			return nil, fmt.Errorf("reservations list-dig-holds scan: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// LanesHeldByHandoff returns the distinct lane nodes carrying an active mouth
// row tagged ByDigHandoff: the lanes the lane liveness floor visits. It is keyed
// on the row, not on who waits: the orders behind a stranded handoff are demands
// the resolver turned away, not gate dwellers or held legs, so a waiter-derived
// lane set would not hold the lane. Normally empty, at one indexed query.
// PIN: TestStrandedHandoff_TheFloorReleasesAQuiescedLane
func LanesHeldByHandoff(q Queryer) ([]int64, error) {
	rows, err := q.Query(
		`SELECT DISTINCT node_id FROM reservations
		 WHERE resource_kind='mouth' AND reserved_by=$1 AND state IN ('pending','confirmed')
		 ORDER BY node_id`, ByDigHandoff)
	if err != nil {
		return nil, fmt.Errorf("reservations lanes-held-by-handoff: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var laneID int64
		if err := rows.Scan(&laneID); err != nil {
			return nil, fmt.Errorf("reservations lanes-held-by-handoff scan: %w", err)
		}
		out = append(out, laneID)
	}
	return out, rows.Err()
}

// HandOff is what HandOffLaneToPicker did, decided inside its advisory-locked
// transaction, so it is a settled fact rather than a snapshot. "There was
// nothing to convert" is not "this lane is yours to release": two blocker-out
// events on one lane can both reach the hand-off (its caller runs outside the
// lane evaluator's mutex), and a mode-blind release after the second would
// delete the outbound row the first just created.
// PIN: TestSelfHandoff_ASecondReleaseKeepsTheRowTheFirstOneCreated
type HandOff int

const (
	// HandOffNoDigRow: no dig row was there to convert; a concurrent conversion
	// or release already resolved this lane under the same lock and did its own
	// waking. The caller does nothing: not convert, not release, not wake. It is
	// the zero value, so an error return carries the answer that touches nothing.
	HandOffNoDigRow HandOff = iota
	// HandOffConverted: the corridor is now the picker's outbound hold, which
	// the picker's per-visit release and terminalization end. Not the caller's
	// to release.
	HandOffConverted
	// HandOffPickerNotCollector: the dig row is gone and nobody took the lane,
	// either because the picker holds it inbound (it drops into the lane, so it
	// is not the bin's collector, and its inbound row stays) or because the
	// picker has ended. Nothing must be released: a mode-blind release would
	// take the picker's own row. The inbound case should not arise (an owner
	// holds one row per lane; admitMouth upgrades rather than doubles).
	HandOffPickerNotCollector
)

// HandOffLaneToPicker converts the dig hold on laneID into picker's outbound
// hold under the lane's advisory lock, and reports the HandOff outcome. After
// an excavation the slots in front of the bin it exposed are the cheapest
// shuffle candidates; an outbound hold excludes exactly a drop (inbound, dig)
// and the picker's own outbound acquire then finds its row, idempotent.
//
// The row ends with the picker: its per-visit release, its terminalization, or
// a pair leg's releaseLegHoldings. A picker whose bin already cleared the lane
// would keep it until terminal, so handOffDugLane calls this only for a
// coordinated, gate-staged holder not committed to the fleet and not faulted.
// PIN: TestSelfHandoff_ACollectedDemandReleasesInsteadOfConverting
func HandOffLaneToPicker(db *sql.DB, laneID, digOwner, picker int64, reservedBy string) (HandOff, error) {
	tx, err := db.Begin()
	if err != nil {
		return HandOffNoDigRow, fmt.Errorf("reservations hand-off-lane: begin: %w", err)
	}
	defer tx.Rollback() // no-op once committed

	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, laneID); err != nil {
		return HandOffNoDigRow, fmt.Errorf("reservations hand-off-lane: lock lane %d: %w", laneID, err)
	}
	res, err := tx.Exec(
		`DELETE FROM reservations
		  WHERE order_id=$1 AND resource_kind='mouth' AND node_id=$2 AND mode=$3`,
		digOwner, laneID, string(ModeDig))
	if err != nil {
		return HandOffNoDigRow, fmt.Errorf("reservations hand-off-lane: drop dig row: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Someone else resolved this lane, and committed, under this lock.
		return HandOffNoDigRow, tx.Commit()
	}

	// The picker may already hold the lane (gate-staged at the mouth with its
	// own outbound row while the dig worked behind it): reuse it rather than
	// put one owner on one lane twice.
	holders, err := activeMouthRows(tx, laneID)
	if err != nil {
		return HandOffNoDigRow, err
	}
	for _, h := range holders {
		if h.OrderID != picker {
			continue
		}
		if h.Mode == ModeOutbound {
			return HandOffConverted, tx.Commit() // already holds it the right way round
		}
		// It holds the lane inbound: not the bin's collector. Its row stays.
		return HandOffPickerNotCollector, tx.Commit()
	}
	ins, err := tx.Exec(
		`INSERT INTO reservations (order_id, resource_kind, node_id, state, reserved_by, mode, created_at)
		 SELECT $1, 'mouth', $2, 'confirmed', $3, $4, $5 WHERE `+OwnerLiveSQL(1),
		picker, laneID, reservedBy, string(ModeOutbound), clock.Now().UTC())
	if err != nil {
		return HandOffNoDigRow, fmt.Errorf("reservations hand-off-lane: insert outbound row: %w", err)
	}
	if n, _ := ins.RowsAffected(); n == 0 {
		// The picker has ended: the dig row is gone and nobody takes the lane.
		return HandOffPickerNotCollector, tx.Commit()
	}
	return HandOffConverted, tx.Commit()
}

// AcquireOccupancy records that owner is inside nodeID (the lane), and reports
// whether this call inserted the row (took=false: it was already there). It
// de-dupes one order's repeat takes and says nothing about another order on the
// node: admission arbitrates at-most-one-inside by reading these rows, so a
// failed take returns its error. Presence starts when Core dispatches an order
// into the lane, the one entry Core can know (docs/lanes.md, "Occupancy is a
// separate fact"). The gated append's failure rollback gives back only a row it
// took; the insert's own row count is the answer no other writer can race.
func AcquireOccupancy(db RowExecer, owner, nodeID int64) (bool, error) {
	var live bool
	var n int
	err := db.QueryRow(
		`WITH live AS (SELECT `+OwnerLiveSQL(1)+` AS ok),
		 ins AS (
		   INSERT INTO reservations (order_id, resource_kind, node_id, state, reserved_by, created_at)
		   SELECT $1, `+OccupancyKindSQL()+`, $2, 'confirmed', $3, $4
		   FROM live WHERE live.ok AND NOT EXISTS (
		     SELECT 1 FROM reservations
		     WHERE order_id=$1 AND resource_kind=`+OccupancyKindSQL()+` AND node_id=$2
		       AND state IN ('pending','confirmed')
		   )
		   RETURNING 1
		 )
		 SELECT (SELECT ok FROM live), (SELECT count(*) FROM ins)`,
		owner, nodeID, "lane-occupancy", clock.Now().UTC(),
	).Scan(&live, &n)
	if err != nil {
		return false, fmt.Errorf("reservations acquire-occupancy: %w", err)
	}
	if !live {
		return false, ErrOwnerEnded
	}
	return n > 0, nil
}

// ReleaseOccupancy records that owner has left nodeID. Owner-scoped and
// idempotent: a release that arrives twice, or for an order that never entered,
// is a no-op.
func ReleaseOccupancy(db Execer, owner, nodeID int64) error {
	_, err := db.Exec(
		`DELETE FROM reservations WHERE order_id=$1 AND resource_kind=`+OccupancyKindSQL()+` AND node_id=$2`,
		owner, nodeID,
	)
	if err != nil {
		return fmt.Errorf("reservations release-occupancy: %w", err)
	}
	return nil
}

// ReleaseAllOccupancy drops every occupancy row an order holds: an order that
// has ended is inside no lane.
func ReleaseAllOccupancy(db Execer, owner int64) error {
	_, err := db.Exec(
		`DELETE FROM reservations WHERE order_id=$1 AND resource_kind=`+OccupancyKindSQL(), owner)
	if err != nil {
		return fmt.Errorf("reservations release-all-occupancy: %w", err)
	}
	return nil
}

// ReleaseOccupancyForLane drops owner's occupancy on one lane, as its robot
// leaves that corridor. An order can be inside two corridors across its plan,
// and leaving one says nothing about the other (ReleaseAllOccupancy is for an
// order finished with every lane).
func ReleaseOccupancyForLane(db Execer, owner, laneID int64) error {
	_, err := db.Exec(
		`DELETE FROM reservations
		 WHERE order_id=$1 AND resource_kind=`+OccupancyKindSQL()+` AND node_id=$2`, owner, laneID)
	if err != nil {
		return fmt.Errorf("reservations release-occupancy-for-lane: %w", err)
	}
	return nil
}

// OccupantsOf returns the orders currently inside nodeID, ascending: the read
// behind "is anyone in this lane" and admission's at-most-one-inside.
func OccupantsOf(q Queryer, nodeID int64) ([]int64, error) {
	rows, err := q.Query(
		`SELECT order_id FROM reservations
		 WHERE resource_kind=`+OccupancyKindSQL()+` AND node_id=$1 AND state IN ('pending','confirmed')
		 ORDER BY order_id`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("reservations occupants-of: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("reservations occupants-of scan: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ExcavationOwner returns the order whose excavation holds laneID, or 0 if the
// lane's dig rows are all source locks (or there are none). It answers what to
// call a hold, for the sites that name it to a person; DigHoldOwner answers
// whether anything else may enter, and every keep-out decision asks that one,
// since a source lock excludes as hard as a reshuffle. Deciding admission on
// this would let a second order into a lane a demand owns.
// PIN: TestLaneHoldKind_ASourceLockIsNotAnExcavation
func ExcavationOwner(q Queryer, laneID int64) (int64, error) {
	holders, err := activeMouthRows(q, laneID)
	if err != nil {
		return 0, err
	}
	for _, h := range holders {
		if h.Mode == ModeDig && IsExcavation(h.ReservedBy) {
			return h.OrderID, nil
		}
	}
	return 0, nil
}

// DigHoldOwner returns the order holding a dig on laneID (the lowest id if
// several), or 0 if none: the single-lane read behind LaneLock.DigOwner,
// IsLocked and LockedBy. Scanning callers filter dig-held lanes out of their
// candidate query instead.
func DigHoldOwner(q Queryer, laneID int64) (int64, error) {
	rows, err := q.Query(
		`SELECT order_id FROM reservations
		 WHERE resource_kind='mouth' AND node_id=$1 AND mode=$2 AND state IN ('pending','confirmed')
		 ORDER BY order_id
		 LIMIT 1`, laneID, string(ModeDig))
	if err != nil {
		return 0, fmt.Errorf("reservations dig-hold-owner: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err() // no dig on this lane
	}
	var owner int64
	if err := rows.Scan(&owner); err != nil {
		return 0, fmt.Errorf("reservations dig-hold-owner scan: %w", err)
	}
	return owner, rows.Err()
}

// sortedUniqueLanes returns the lane ids ascending with duplicates removed: the
// deadlock-free lock order LockLanesTx takes them in.
func sortedUniqueLanes(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	cp := append([]int64(nil), ids...)
	slices.Sort(cp)
	return slices.Compact(cp)
}
