package bins

import (
	"database/sql"
	"fmt"

	"shingocore/store/internal/helpers"
	"shingocore/store/internal/nodetree"
	"shingocore/store/reservations"
)

// drain.go: the carts an unloader's drain boxes may pull out of its inbound
// source; dispatch.DrainLoader names each one it moves.

// ListDrainableInGroup returns the carts in an unloader's inbound source whose
// carrier state is one of ticked (loaders.DrainStates.Ticked), best first, in
// one statement: the empty finders' WHERE asked for no destination
// (EmptyCarrierWhereInGroup), so a cart on a live loader position, an
// unloader's window included, and a bare marker (stage 2's, ListBareInGroup)
// stay put. To that it adds:
//
//   - the state, helpers.CarrierStateSQL = ANY(ticked), so each box pulls its
//     state and no other;
//   - reachable only (helpers.ReachableSQL): the drain names its bin, so a
//     buried cart waits for the mouth rather than become a dig nobody planned;
//   - not in a lane a dig holds (NotForeignDugArm, asked as nobody's dig);
//   - the source node and its subtree, stopping at a group that declares a
//     level (nodetree.NonKanbanDescendantsOf): an unloader does not drain a
//     kanban. Whether the source itself declares one is the caller's re-check
//     (store.DB.DeclaresLevel).
//
// Ranked by accessibleEmptyTerms with no LIMIT: the caller walks the list, one
// cart per free window that admits it. An empty ticked set reads nothing.
// PIN: TestDrainableInGroup_EachBoxPullsItsStateOnly, TestDrain_ABareMarkerIsNeverDrained, TestDrain_NeverFromAKanban
func ListDrainableInGroup(db *sql.DB, groupNodeID int64, ticked []string) ([]*Bin, error) {
	if len(ticked) == 0 {
		return nil, nil
	}
	a := &emptyQueryArgs{vals: []any{groupNodeID, int64(0), ticked}}
	q := nodetree.NonKanbanDescendantsOf(1) + " " + BinJoinQuery + EmptyCarrierWhereInGroup(2, 1) + `
	  AND (b.node_id = $1 OR b.node_id IN (SELECT id FROM plain))
	  AND ` + helpers.CarrierStateSQL("b", "bt") + ` = ANY($3)
	  AND (n.parent_id IS NULL OR n.depth IS NULL OR ` + helpers.ReachableSQL("n") + `)` +
		NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(reservations.Anyone.OrderID), a.add(reservations.Anyone.LaneOwner)) + `
	ORDER BY ` + accessibleEmptyTerms
	rows, err := db.Query(q, a.vals...)
	if err != nil {
		return nil, fmt.Errorf("list drainable carts in group %d: %w", groupNodeID, err)
	}
	defer rows.Close()
	return scanBins(rows)
}
