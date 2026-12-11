// Package nodetree holds the node-tree recursive walks, as composable SQL. It
// sits under store/internal because several store aggregates compose them
// (bins, nodes, orders and the store package itself): a store sub-package may
// not import a sibling aggregate (depguard's store-sub-pkg-isolation), and
// store/internal is that rule's exemption for code with no aggregate of its
// own.
package nodetree

import (
	"fmt"

	"shingocore/store/internal/helpers"
)

// The node tree, as SQL: one definition of each walk, composed by every query
// that needs one. The walks answer different questions, so each has a name:
//
//	DescendantsOf           everything BELOW a node.         Self EXCLUDED.
//	NonKanbanDescendantsOf  the same, stopping at a group
//	                        that declares a level.           Self EXCLUDED.
//	AncestorsOf             a node and its parent chain.     Self INCLUDED, carries depth.
//	AncestorsWithinDepth    AncestorsOf, bounded.            Self INCLUDED, carries hops.
//
// Below-a-node and a-node-and-below differ: the group-scoped empty finders
// leave the synthetic group node out. The parameter is an index, not a string,
// so nothing but a positional placeholder reaches the SQL. Each returns the
// whole WITH RECURSIVE clause, ready to prefix a SELECT. Only
// AncestorsWithinDepth is cycle-safe; nodes.CheckParentage refuses a cycle on
// every parent write.

// DescendantsOf names every node BELOW the one at the given parameter index.
// THE NODE ITSELF IS EXCLUDED.
//
// The CTE is named `descendants` and exposes one column, `id`.
func DescendantsOf(nodeParam int) string {
	return fmt.Sprintf(`WITH RECURSIVE descendants(id) AS (
			SELECT id FROM nodes WHERE parent_id = $%d
			UNION ALL
			SELECT n2.id FROM nodes n2 JOIN descendants d ON n2.parent_id = d.id
		)`, nodeParam)
}

// NonKanbanDescendantsOf names every node BELOW the one at the given parameter
// index that stands in no kanban below it: the walk stops at a descendant that
// declares a level (helpers.DeclaresLevelSQL), which is left out with
// everything under it. THE NODE ITSELF IS EXCLUDED, as DescendantsOf's; whether
// it declares a level is its caller's question. The CTE is `plain`, one
// column, `id`. Its reader is the drain's population (bins.ListDrainableInGroup):
// an unloader does not drain a kanban, and a group inside its inbound source
// that declares a level is one. A kanban is flat (the level save refuses lanes
// and nested groups), but the walk does not lean on it.
func NonKanbanDescendantsOf(nodeParam int) string {
	return fmt.Sprintf(`WITH RECURSIVE plain(id) AS (
			SELECT n1.id FROM nodes n1 WHERE n1.parent_id = $%d AND NOT %s
			UNION ALL
			SELECT n2.id FROM nodes n2 JOIN plain u ON n2.parent_id = u.id WHERE NOT %s
		)`, nodeParam, helpers.DeclaresLevelSQL("n1.id"), helpers.DeclaresLevelSQL("n2.id"))
}

// AncestorsOf names the node at the given parameter index and its parent chain
// up to the root. Self is included at depth 0.
//
// The CTE is named `ancestors` and exposes `id`, `parent_id`, `depth`. Depth is
// what the inheritance lookups order by — "the nearest ancestor that has any
// rows" is `ORDER BY depth ASC LIMIT 1`.
func AncestorsOf(nodeParam int) string {
	return fmt.Sprintf(`WITH RECURSIVE ancestors AS (
			SELECT id, parent_id, 0 AS depth FROM nodes WHERE id = $%d
			UNION ALL
			SELECT n.id, n.parent_id, a.depth + 1 FROM nodes n
			JOIN ancestors a ON n.id = a.parent_id
		)`, nodeParam)
}

// AncestorsWithinDepth is AncestorsOf with the recursion BOUNDED: it stops
// after maxHopsParam steps, so it ends on a database that already holds a
// cycle. It is the walk of nodes.CheckParentage, the guard on every parent
// write, which must not hang on the corruption it exists to prevent. It is not
// for the other walks: truncating an inheritance lookup would answer the wrong
// ancestor rather than fail. Its counter is `hops`, not `depth`: nodes.depth
// is a slot's position in its lane, and a comparison against a node's depth is
// what the lane-reachability drift guard reads as a second definition of
// buried.
// PIN: TestReachabilityHasExactlyOneSpelling
func AncestorsWithinDepth(nodeParam, maxHopsParam int) string {
	return fmt.Sprintf(`WITH RECURSIVE ancestors AS (
			SELECT id, parent_id, 0 AS hops FROM nodes WHERE id = $%d
			UNION ALL
			SELECT n.id, n.parent_id, a.hops + 1 FROM nodes n
			JOIN ancestors a ON n.id = a.parent_id
			WHERE a.hops < $%d
		)`, nodeParam, maxHopsParam)
}
