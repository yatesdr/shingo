package reservations

import "fmt"

// "Does a reservation row on this resource make it unavailable?" is spelled in
// this file and composed by every query that asks it.
// PIN: TestBlockingPredicateHasExactlyOneSpelling
//
// Two state forms, two questions. The find side asks state = 'pending': a
// confirmed row moves with a hard bins.claimed_by (the one-tx claim and
// confirm), and every find query already excludes claimed bins. The
// book-keeping side (the steal's victim scan, the reconciliation sweeps, the
// lane cordons) asks whether a row exists in either state, the predicate the
// partial unique indexes carry. The dig-lock question is dig_exclusion.go's;
// occupancy rows are presence, not ownership, and compose only ActiveStateSQL.

// The two state predicates, each spelled once. Unexported: a caller wanting the
// state half alone goes through BlockingStateSQL / ActiveStateSQL, which is what
// makes the qualifier explicit at the call site.
const (
	blockingState = `state = 'pending'`
	activeStates  = `state IN ('pending','confirmed')`
)

// BlockingStateSQL renders "this row makes its resource unavailable", qualified
// for the caller's alias — pass "r." for a subquery aliased r, or "" when the
// column is unambiguous.
func BlockingStateSQL(qualifier string) string { return qualifier + blockingState }

// ActiveStateSQL renders "this row is on the books at all", qualified the same
// way. It is the index predicate, and under the state CHECK it matches every row.
func ActiveStateSQL(qualifier string) string { return qualifier + activeStates }

// BinSpokenForSQL is the whole EXISTS the find side asks: is this bin already
// promised to somebody? It names its alias, bins as `b` (the contract
// BinJoinQuery and BinFromClause set), which makes it a constant that
// BinJoinQuery, itself a const, can compose. Callers negate it themselves
// (`AND NOT ` + BinSpokenForSQL); the projector column needs the positive form.
const BinSpokenForSQL = `EXISTS (SELECT 1 FROM reservations r WHERE r.bin_id = b.id AND r.` + blockingState + `)`

// BinSpokenForByStrangerSQL is BinSpokenForSQL with the owner's own pending row
// not counted: the order named by ownerExpr (a placeholder or a column) may
// source a bin it already holds softly. Owner 0 is nobody, so for it every
// pending row is a stranger's, which is the owner-blind answer. The same rule as
// the group resolver's per-bin reservedByStranger, asked in SQL.
func BinSpokenForByStrangerSQL(ownerExpr string) string {
	return `EXISTS (SELECT 1 FROM reservations r WHERE r.bin_id = b.id AND r.` + blockingState +
		` AND r.order_id <> ` + ownerExpr + `)`
}

// BinSpokenForByOrderSQL is BinSpokenForSQL answered with who: the order holding
// the bin's pending reservation, or NULL when nobody does, over the same row set
// as the EXISTS. The bin projection (bins.BinJoinQuery) reads it to answer an
// owner-aware question the boolean cannot: may this order pick up the bin? Its
// own reservation says yes, a stranger's no. uq_reservations_bin_active admits
// one live reservation per bin; the ORDER BY only makes that explicit.
const BinSpokenForByOrderSQL = `(SELECT r.order_id FROM reservations r WHERE r.bin_id = b.id AND r.` + blockingState + ` ORDER BY r.order_id LIMIT 1)`

// HeldByOwnerSQL is the claim seatbelt's half: does this order hold a live
// reservation on this resource, so that its hard claim may land? Owner-keyed and
// positive, the opposite of BinSpokenForSQL: it is not an availability question
// and must not move when availability does. orderParam and resourceParam are
// 1-based parameter numbers. The bin form needs no resource_kind (bin_id is
// NULL on every other kind, the exactly-one-of CHECK); the slot form does, since
// node_id is shared by slot, mouth and occupancy rows.
func HeldByOwnerSQL(kind Kind, orderParam, resourceParam int) string {
	if kind == KindBin {
		return fmt.Sprintf(`EXISTS (SELECT 1 FROM reservations WHERE order_id=$%d AND bin_id=$%d AND %s)`,
			orderParam, resourceParam, blockingState)
	}
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM reservations WHERE order_id=$%d AND node_id=$%d AND resource_kind='%s' AND %s)`,
		orderParam, resourceParam, string(kind), blockingState)
}

// SlotSpokenForByStrangerSQL is the destination-side question: is this slot on
// somebody else's book? Owner-aware, so a store leg may pick the slot it
// reserved for itself, and both states, since a confirmed slot is one a robot is
// driving to. alias names the subquery's reservations alias; nodeExpr is the
// candidate slot's id expression; ownerExpr is the asking order's id (a bind
// placeholder like "$2", or one the caller's Sprintf renders).
func SlotSpokenForByStrangerSQL(alias, nodeExpr, ownerExpr string) string {
	return SlotSpokenForByStrangerExceptSQL(alias, nodeExpr, ownerExpr, "")
}

// SlotSpokenForByStrangerExceptSQL is SlotSpokenForByStrangerSQL with one
// stranger's PENDING row set aside: pendingHolderExpr's pending reservation on
// the slot does not count, its confirmed one still does. "" sets nothing aside
// and is SlotSpokenForByStrangerSQL. It is the question the dig walk asks of a
// slot it may take by rank (nodes.TakeableSlotsInGroup): would the slot be free
// but for that holder's promise.
func SlotSpokenForByStrangerExceptSQL(alias, nodeExpr, ownerExpr, pendingHolderExpr string) string {
	except := ""
	if pendingHolderExpr != "" {
		except = fmt.Sprintf(`
			   AND NOT (%[1]s.order_id = %[2]s AND %[1]s.%[3]s)`, alias, pendingHolderExpr, blockingState)
	}
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM reservations %[1]s
			 WHERE %[1]s.node_id = %[2]s
			   AND %[1]s.resource_kind = '%[4]s'
			   AND %[1]s.%[5]s
			   AND %[1]s.order_id <> %[3]s%[6]s)`,
		alias, nodeExpr, ownerExpr, string(KindSlot), activeStates, except)
}

// OnTheBooksSQL asks whether a resource carries any active reservation row,
// owned by anybody: the reconciliation sweeps' half of the two-books comparison,
// where a hard claim with no row behind it is drift. Owner-blind is right only
// while uq_reservations_{bin,slot}_active allows one row per resource; narrow
// that index and this must gain the owner, or a stranger's row shields the
// drift. resourceExpr is the bin's or the slot's id expression.
func OnTheBooksSQL(kind Kind, resourceExpr string) string {
	col := "bin_id"
	if kind != KindBin {
		col = "node_id"
	}
	return fmt.Sprintf(`EXISTS (
		      SELECT 1 FROM reservations r
		      WHERE r.resource_kind = '%s' AND r.%s = %s
		        AND r.%s
		    )`, string(kind), col, resourceExpr, activeStates)
}

// SlotInGroupOfLaneSQL renders "the order at orderExpr holds an active slot row
// (paper or armor) on a slot of the node group the lane at laneExpr stands in":
// a slot of any of that group's lanes, or a flat child of the group. With the
// fleet holding the order (the caller's other half) that is a robot dispatched
// to the group's waiting spot or inside one of its lanes: the committed robot of
// "a plan never blocks a committed robot". A gated group drop holds paper until
// release, so a confirmed slot in the lane alone would miss that robot. The
// store selector reads it (nodes.findStoreSlot).
// PIN: TestBurialGuard_APlanNeverBlocksACommittedRobot
func SlotInGroupOfLaneSQL(orderExpr, laneExpr string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM reservations committed_r
		JOIN nodes committed_s ON committed_s.id = committed_r.node_id
		JOIN nodes committed_lane ON committed_lane.id = %[3]s
		LEFT JOIN nodes committed_sl ON committed_sl.id = committed_s.parent_id
		WHERE committed_r.order_id = %[1]s AND committed_r.resource_kind = '%[2]s'
		  AND committed_r.%[4]s
		  AND (committed_s.parent_id = committed_lane.parent_id
		       OR committed_sl.parent_id = committed_lane.parent_id))`,
		orderExpr, string(KindSlot), laneExpr, activeStates)
}
