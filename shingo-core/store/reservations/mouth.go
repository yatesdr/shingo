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
// lane is held exclusively by a reshuffle (admitMouth); an order's source hold,
// a pull's or an in-lane move's, is an outbound row the lane's other orders
// sourcing from it share. The tag says which kind of hold it is, for the
// readers that name the hold to a person (the lane-hold cause classifier, the
// dig clause of a wait's sentence): a source hold reported as an excavation
// sends an engineer looking for a dig that was never planned.
// PIN: TestDigLockTags_MatchTheReservedByTags
const (
	// ByExcavation tags a reshuffle compound working this lane, written by the
	// dig's lane step in the parent's hand (dispatch digLaneTake).
	ByExcavation = "lanelock"
	// BySourceLock tags an order's hold on the lane it sources from, written by
	// the lane gate: its outbound row, shared with the lane's other orders
	// sourcing from it. Not an excavation.
	BySourceLock = "lanegate"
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
//	  dig's row is inserted beside it, two rows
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
// it. The locks are held until the caller commits or rolls back; a crash cannot
// strand them.
func LockLanesTx(tx *sql.Tx, laneIDs ...int64) error {
	for _, lane := range sortedUniqueLanes(laneIDs) {
		// Serializes concurrent acquirers of this lane, and orders every
		// transaction that takes a lane and an order row the same way: the lane
		// first (the hand, dispatch.acquireHand).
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
		// The hold stands. An excavation tag is written over a gate-tagged
		// dig row (a demand digging the lane it holds that way is an
		// excavation; no door writes such a row now); no other tag is written
		// here, so a live dig's legs re-entering leave the row an excavation.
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
		// A dig is not refused by a non-dig row whose owner is in stagedOutside:
		// that robot stands at the lane's mark, outside the corridor. Only an
		// excavation asks with a set (dispatch's digLaneTake). The row stays and
		// still reads "still coming" to the release pass (StagedOutside).
		// PIN: TestDigMarkExemption_StagedDwellerDoesNotRefuseAForeignDig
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
		if ownerHoldsOtherMode == ModeDig {
			// The owner already holds the lane whole (its own dig) and asks a
			// weaker hold, its source hold at the hand: the dig row covers it.
			// PIN: TestAcquireLanesForOrder_OwnDigAdmitsTheDigOwner
			return admitIdempotent, nil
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

// DigHold is one active mouth row of one mode: the lane node and its owning
// order.
type DigHold struct {
	LaneID  int64
	OrderID int64
}

// ListDigHolds returns every active dig mouth hold across all lanes, by lane.
// The dig standoff tripwire reads it (dispatch/dig_standoff_tripwire.go), and
// the floor's sweep over dig rows.
func ListDigHolds(q Queryer) ([]DigHold, error) {
	return listHoldsInMode(q, ModeDig)
}

// ListOutboundHolds returns every active outbound mouth hold across all lanes
// (a pull's shared source hold), by lane: the floor's level-triggered door over
// them (dispatch's sweepSourceRows), as it has one over the dig rows.
// PIN: TestDugLane_APlainRetrieveWhoseBinLeftUnseenLetsGoOnTheFloor
func ListOutboundHolds(q Queryer) ([]DigHold, error) {
	return listHoldsInMode(q, ModeOutbound)
}

// listHoldsInMode is the one read behind ListDigHolds and ListOutboundHolds.
func listHoldsInMode(q Queryer, mode Mode) ([]DigHold, error) {
	rows, err := q.Query(
		`SELECT node_id, order_id FROM reservations
		 WHERE resource_kind='mouth' AND mode=$1 AND state IN ('pending','confirmed')
		 ORDER BY node_id, order_id`, string(mode))
	if err != nil {
		return nil, fmt.Errorf("reservations list-%s-holds: %w", mode, err)
	}
	defer rows.Close()
	var out []DigHold
	for rows.Next() {
		var h DigHold
		if err := rows.Scan(&h.LaneID, &h.OrderID); err != nil {
			return nil, fmt.Errorf("reservations list-%s-holds scan: %w", mode, err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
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

// ReleaseAllOccupancy drops every occupancy row an order holds: an order whose
// robot the fleet refused is inside no lane. A set-down's release is
// store.ReleaseOccupancySetDown, which keeps a lane whose cart is not recorded.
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
// order whose robot never went).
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

// ExcavationOwner returns the order whose excavation holds laneID, or 0 if
// none does. It answers what to call a hold, for the sites that name it to a
// person; DigHoldOwner answers whether anything else may enter, and every
// keep-out decision asks that one. The two differ only on a dig row not tagged
// as an excavation, which no production door writes: the in-lane move's whole
// lane lock was one, until it took the shared source hold a pull takes
// (dispatch resolveOrderLaneHolds). Deciding admission on this would let a
// second order into a lane such a row holds.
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
