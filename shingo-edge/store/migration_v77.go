package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 77: orders.delivery_node's comment says what the column is. The
// comment v77 replaces called it a display value for a complex order that
// nothing correctness-critical reads, independent of Core's: the line REQUEST
// guard decides on it (guardLineRequest), and Core's word rewrites it to the
// plan's last set-down (planRowOf). SQLite keeps a column's comment in the
// table's stored CREATE text, so v77 rebuilds orders (rebuildTable) with that
// text, the comment replaced and every other byte kept. A file whose stored
// text does not carry the old comment (one older than the baseline) is left
// as it is. Down rebuilds with the old comment back.
// PIN: TestV77_TheCommentIsReplacedAndEveryOrderStays, TestV77_TheDownStepPutsTheOldCommentBack

// v77OldComment is delivery_node's comment as the baseline carried it to v76.
const v77OldComment = `    -- delivery_node: authoritative for SIMPLE orders (one bin, one destination).
    --
    -- For COMPLEX orders it is effectively a DISPLAY value and nothing
    -- correctness-critical reads it any more. A complex leg has many dropoffs, so
    -- one destination field cannot say where its bin came to rest; auto-confirm
    -- legs store '' outright; and the swap legs that do store something name the
    -- node the ROBOT ends at, not the node the BIN ends at. Every decision that
    -- used to consult it — the delivered gate, the supply/evac classifier, the sim
    -- operator's confirm scope — now reads steps_json (see swap_leg_role.go).
    --
    -- It is NOT the same value as Core's orders.delivery_node. Edge does not send
    -- one: ComplexOrderRequest has no such field, and Core derives its own from
    -- the steps (extractEndpoints). Two columns, one name, independent values.`

// v77NewComment is delivery_node's comment from v77.
const v77NewComment = `    -- delivery_node: where the order ends. For a SIMPLE order (one bin, one
    -- destination) it is the destination. For a COMPLEX order it is where the
    -- robot finishes, as this Edge built the leg ('' on a steady swap's
    -- auto-confirm legs), until Core changes the route: Core's word then
    -- rewrites it to the new plan's last set-down. Decisions read it for both
    -- kinds: the line REQUEST guard (guardLineRequest) refuses a request while
    -- a live order, a complex leg included, names the line's node here. It does
    -- not say where a complex leg's bins rest: that is read off steps_json
    -- (protocol.OrderPlacesBinAt).
    --
    -- It is NOT Core's orders.delivery_node. Edge does not send one:
    -- ComplexOrderRequest has no such field, and Core derives its own from the
    -- steps (extractEndpoints). Never read one side's value for the other's.`

// v77OrdersText is orders' stored CREATE text.
func v77OrdersText(q migrate.Querier) (string, error) {
	var text string
	err := q.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'orders'`).Scan(&text)
	return text, err
}

// v77Swap rebuilds orders with from replaced by to in its stored text, when
// the text carries from; otherwise it changes nothing.
func v77Swap(tx *sql.Tx, from, to string) error {
	text, err := v77OrdersText(tx)
	if err != nil {
		return fmt.Errorf("read orders' stored text: %w", err)
	}
	if !strings.Contains(text, from) {
		return nil
	}
	return rebuildTable(tx, "orders", strings.Replace(text, from, to, 1))
}

func v77Up(tx *sql.Tx) error { return v77Swap(tx, v77OldComment, v77NewComment) }

// v77Verify is false while orders' stored text carries the old comment.
func v77Verify(q migrate.Querier) bool {
	text, err := v77OrdersText(q)
	return err == nil && !strings.Contains(text, v77OldComment)
}

func v77Down(tx *sql.Tx) error { return v77Swap(tx, v77NewComment, v77OldComment) }
