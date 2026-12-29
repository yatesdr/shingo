package service

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"shingo/protocol"
)

// BoundOrder is a live order bound to a slot a layout change would move: the
// order and the slot, by name.
type BoundOrder struct {
	ID   int64
	Slot string
}

// rowsQuerier is what boundOrders reads through: a *sql.DB or a *sql.Tx.
type rowsQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// spelling is a name an order may know a node by that the node no longer
// has: a renamed lane's old name, or a slot's old PARENT.SLOT. ID 0 matches
// the name only.
type spelling struct {
	ID   int64
	Name string
}

// boundOrdersSQL lists the non-terminal orders bound to a node of $1, by its
// name now, or to a spelling of $2/$3: one whose source or delivery names it,
// bare or as PARENT.NAME under any parent (a name is unique, so the suffix is
// the node; a parent's old name is still caught), or that holds a reservation,
// a slot, mouth or occupancy hold on it, or a claim or a bin reservation on a
// cart standing there.
var boundOrdersSQL = `
WITH m AS (
  SELECT id, name FROM nodes WHERE id = ANY($1::bigint[])
  UNION
  SELECT id, name FROM unnest($2::bigint[], $3::text[]) AS w(id, name)
)
SELECT o.id, m.name
  FROM orders o
  JOIN m ON true
 WHERE o.status IN (` + protocol.NonTerminalStatusSQLList() + `)
   AND (o.source_node = m.name OR o.delivery_node = m.name
        OR right(o.source_node, length(m.name) + 1) = '.' || m.name
        OR right(o.delivery_node, length(m.name) + 1) = '.' || m.name
        OR EXISTS (SELECT 1 FROM reservations r WHERE r.order_id = o.id AND r.node_id = m.id)
        OR EXISTS (SELECT 1 FROM reservations r JOIN bins b ON b.id = r.bin_id
                    WHERE r.order_id = o.id AND b.node_id = m.id)
        OR EXISTS (SELECT 1 FROM bins b WHERE b.claimed_by = o.id AND b.node_id = m.id))
 ORDER BY o.id, m.name`

// boundOrders reads the orders bound to the nodes, by their names now, and to
// the spellings, each order once (its first name).
func boundOrders(q rowsQuerier, nodeIDs []int64, was []spelling) ([]BoundOrder, error) {
	if len(nodeIDs) == 0 && len(was) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(was))
	names := make([]string, len(was))
	for i, s := range was {
		ids[i], names[i] = s.ID, s.Name
	}
	rows, err := q.Query(boundOrdersSQL, nodeIDs, ids, names)
	if err != nil {
		return nil, fmt.Errorf("read the orders bound to the slots: %w", err)
	}
	defer rows.Close()
	var out []BoundOrder
	seen := map[int64]bool{}
	for rows.Next() {
		var b BoundOrder
		if err := rows.Scan(&b.ID, &b.Slot); err != nil {
			return nil, err
		}
		if !seen[b.ID] {
			seen[b.ID] = true
			out = append(out, b)
		}
	}
	return out, rows.Err()
}

// BoundRefusal is the sentence a layout change answers with the orders bound
// to what it moves: each slot once, with its orders.
func BoundRefusal(bound []BoundOrder) string {
	bySlot := map[string][]string{}
	for _, b := range bound {
		bySlot[b.Slot] = append(bySlot[b.Slot], strconv.FormatInt(b.ID, 10))
	}
	slots := make([]string, 0, len(bySlot))
	for s := range bySlot {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	parts := make([]string, len(slots))
	for i, s := range slots {
		word := "Order "
		if len(bySlot[s]) > 1 {
			word = "Orders "
		}
		parts[i] = word + strings.Join(bySlot[s], ", ") + " at " + s
	}
	return strings.Join(parts, "; ") + ": let them finish or cancel them, then move the slot."
}
