package orders

import (
	"database/sql"
	"fmt"
)

// HoldAtRest is one order that is waiting while it holds something hard.
type HoldAtRest struct {
	OrderID int64
	Status  string
	Bins    int // bins.claimed_by = this order
	Slots   int // nodes.claimed_by = this order
	// Confirmed reservation rows, by kind. A pending reservation is a soft hold
	// and does not count.
	SlotRes   int // resource_kind 'slot'
	Mouths    int // resource_kind 'mouth', except a dig lock (DigLocksAtRestSQL)
	Occupancy int // resource_kind 'occupancy'
}

// Line renders the hold in the one form every reader prints.
func (h HoldAtRest) Line() string {
	return fmt.Sprintf("order %d is %s holding %d bin(s), %d slot(s), %d confirmed slot reservation(s), "+
		"%d confirmed mouth(s), %d confirmed occupancy row(s)",
		h.OrderID, h.Status, h.Bins, h.Slots, h.SlotRes, h.Mouths, h.Occupancy)
}

// HoldsAtRestSQL selects every top-level order at rest before the fleet
// (PreDispatchSQL: no ask open; one Core is asking for holds hard for the
// create) that holds something hard: (id, status, bins, slots, slot
// reservations, mouths, occupancy). Hard is a claim column (bins.claimed_by,
// nodes.claimed_by) or a confirmed slot, mouth or occupancy row (the kinds are
// literals of reservations.KindSlot, KindMouth, KindOccupancy); a pending row
// is the soft hold a waiting order keeps, and a dig lock is DigLocksAtRestSQL's.
// It should return nothing: a hard hold is taken for the fleet call, and one a
// waiting order keeps is withheld from every other order. Compound legs are
// left out (a leg takes its claim at its handover, store.ClaimCompoundLegBinTx).
// PIN: TestHoldsAtRest_OrdinaryTrafficHoldsNothingWhileWaiting
// PIN: TestLedger_ReadingsEqualTheSQL
func HoldsAtRestSQL() string {
	return fmt.Sprintf(`
		SELECT o.id, o.status,
		       (SELECT COUNT(*) FROM bins b WHERE b.claimed_by = o.id),
		       (SELECT COUNT(*) FROM nodes n WHERE n.claimed_by = o.id),
		       (SELECT COUNT(*) FROM reservations r WHERE %[2]s AND r.resource_kind = 'slot'),
		       (SELECT COUNT(*) FROM reservations r WHERE %[2]s AND r.resource_kind = 'mouth' AND NOT %[3]s),
		       (SELECT COUNT(*) FROM reservations r WHERE %[2]s AND r.resource_kind = 'occupancy')
		FROM orders o
		WHERE %[1]s
		  AND o.parent_order_id IS NULL
		  AND (EXISTS (SELECT 1 FROM bins b WHERE b.claimed_by = o.id)
		    OR EXISTS (SELECT 1 FROM nodes n WHERE n.claimed_by = o.id)
		    OR EXISTS (SELECT 1 FROM reservations r WHERE %[2]s
		               AND (r.resource_kind IN ('slot', 'occupancy')
		                    OR (r.resource_kind = 'mouth' AND NOT %[3]s))))
		ORDER BY o.id`, PreDispatchSQL("o"), confirmedResOf, digLockRow)
}

// DigLockTags are the reserved_by tags of a dig lock's mouth rows:
// reservations.ByExcavation (the dig's lane step in the parent's hand), as a
// literal held equal to that constant.
// PIN: TestDigLockTags_MatchTheReservedByTags
var DigLockTags = []string{"lanelock"}

// digLockRow is the mouth-row filter for a dig lock.
const digLockRow = `COALESCE(r.reserved_by, '') = 'lanelock'`

// DigLockAtRest is one order that is waiting while it holds a dig lock.
type DigLockAtRest struct {
	OrderID int64
	Status  string
	Lanes   int // confirmed mouth rows tagged as a dig lock
}

// Line renders the hold in the one form every reader prints.
func (h DigLockAtRest) Line() string {
	return fmt.Sprintf("order %d is %s holding a dig lock on %d lane(s)", h.OrderID, h.Status, h.Lanes)
}

// DigLocksAtRestSQL selects every order in HoldsAtRestSQL's population that holds
// a confirmed dig-lock mouth: (id, status, lanes). soakstat reports it beside
// HoldsAtRestSQL and gates nothing on it. A dig parent in `reshuffling` is not
// pre-dispatch, so it is not in the population; a demand back from its own dig
// is, holding its dug lane until its pickup, so the count is dug lanes waiting
// on an order not yet sent. A lock whose order has nothing left in the lane is
// dropped by the lane floor's sweep over dig rows.
// PIN: TestDigParent_TakesTheLaneInItsHandAndKeepsItUntilItsPickup
func DigLocksAtRestSQL() string {
	return fmt.Sprintf(`
		SELECT o.id, o.status,
		       (SELECT COUNT(*) FROM reservations r WHERE %[2]s AND r.resource_kind = 'mouth' AND %[3]s)
		FROM orders o
		WHERE %[1]s
		  AND o.parent_order_id IS NULL
		  AND EXISTS (SELECT 1 FROM reservations r WHERE %[2]s AND r.resource_kind = 'mouth' AND %[3]s)
		ORDER BY o.id`, PreDispatchSQL("o"), confirmedResOf, digLockRow)
}

// ListDigLocksAtRest runs DigLocksAtRestSQL.
func ListDigLocksAtRest(db *sql.DB) ([]DigLockAtRest, error) {
	rows, err := db.Query(DigLocksAtRestSQL())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigLockAtRest
	for rows.Next() {
		var h DigLockAtRest
		if err := rows.Scan(&h.OrderID, &h.Status, &h.Lanes); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// confirmedResOf is the reservation-row filter every column above shares.
const confirmedResOf = `r.order_id = o.id AND r.state = 'confirmed'`

// ListHoldsAtRest runs HoldsAtRestSQL.
func ListHoldsAtRest(db *sql.DB) ([]HoldAtRest, error) {
	rows, err := db.Query(HoldsAtRestSQL())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HoldAtRest
	for rows.Next() {
		var h HoldAtRest
		if err := rows.Scan(&h.OrderID, &h.Status, &h.Bins, &h.Slots, &h.SlotRes, &h.Mouths, &h.Occupancy); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
