package orders

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
	"shingocore/store/reservations"
)

// trips_out.go: the orders a tap on a cart at a loader's window meets. A cart
// on a window has at most one trip out of it, and a tap finds that trip by its
// cart (tripOutSQL), whoever made it.

// tripOutSQL is the test that an orders row is bin $2's trip out of node $1: a
// plain move from that node which names the bin, was planned for it, carries it
// or holds it. A delivered one has taken the bin where it goes and waits only to
// be confirmed: a bin back at the window owes a trip of its own. The last arm is
// the move an older station files for the full it loaded: it names no bin, and
// where its drop was full Core has recorded none for it. Its part tells it from
// a person's move out of the window.
// EXPIRY: when protocol.BinLoadRequest.CoreSends is gone
// PIN: TestWindowTrip_AnOlderStationsMoveIsTheCartsTrip
// PIN: TestWindowTrip_ADeliveredTripIsOver
const tripOutSQL = `(orders.order_type = 'move' AND orders.parent_order_id IS NULL
	AND orders.status <> '` + string(protocol.StatusDelivered) + `'
	AND EXISTS (SELECT 1 FROM nodes n LEFT JOIN nodes p ON p.id = n.parent_id
		WHERE n.id = $1 AND orders.source_node IN (n.name, COALESCE(p.name || '.', '') || n.name))
	AND (orders.named_bin_id = $2
		OR COALESCE((NULLIF(orders.plan, '')::jsonb->>'bin_id')::bigint = $2, false)
		OR EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id AND ob.bin_id = $2)
		OR EXISTS (SELECT 1 FROM reservations r WHERE r.order_id = orders.id AND r.bin_id = $2)
		OR (orders.named_bin_id IS NULL AND orders.plan = '' AND orders.payload_code <> ''
			AND NOT EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id)
			AND NOT EXISTS (SELECT 1 FROM reservations r WHERE r.order_id = orders.id AND r.bin_id IS NOT NULL))))`

// LockTripsOutTx locks, in one statement and in id order, every live order that
// is bin binID's trip out of node nodeID, with every live order that holds the
// bin softly for something else, and returns the trips, oldest first, as
// locked. It is the first row lock of a tap on the cart but for the shares of
// the stations its count anchors at (reservations.OwnerLiveSQL).
// PIN: TestWindowTrip_ATapAndTheHandNeitherErrs
func LockTripsOutTx(tx *sql.Tx, nodeID, binID int64) ([]*Order, error) {
	rows, err := tx.Query(fmt.Sprintf(`SELECT %s, %s FROM orders
		WHERE status IN (%s) AND (%s
			OR EXISTS (SELECT 1 FROM reservations r WHERE r.order_id = orders.id AND r.bin_id = $2 AND %s))
		ORDER BY id FOR UPDATE OF orders`, SelectCols, tripOutSQL, protocol.NonTerminalStatusSQLList(), tripOutSQL,
		reservations.BlockingStateSQL("r.")), nodeID, binID)
	if err != nil {
		return nil, fmt.Errorf("lock the trips of bin %d out of node %d: %w", binID, nodeID, err)
	}
	defer rows.Close()
	var trips []*Order
	for rows.Next() {
		var trip bool
		o, err := ScanOrder(andThen{rows, &trip})
		if err != nil {
			return nil, fmt.Errorf("lock the trips of bin %d out of node %d: %w", binID, nodeID, err)
		}
		if trip {
			trips = append(trips, o)
		}
	}
	return trips, rows.Err()
}

// andThen scans an order's columns and then one more.
type andThen struct {
	rows *sql.Rows
	more any
}

func (a andThen) Scan(dest ...any) error { return a.rows.Scan(append(dest, a.more)...) }

// AnotherTripOutTx reports whether a live trip of bin binID out of node nodeID
// stands besides mine (0 for none). A tap asks it with the cart's row locked:
// a tap that wrote a trip since this one locked what it found has committed by
// then.
// PIN: TestWindowTrip_ATapThatLookedTooEarlyGoesOnceMore
func AnotherTripOutTx(tx *sql.Tx, nodeID, binID, mine int64) (bool, error) {
	var another bool
	err := tx.QueryRow(fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM orders WHERE status IN (%s) AND id <> $3 AND %s)`,
		protocol.NonTerminalStatusSQLList(), tripOutSQL), nodeID, binID, mine).Scan(&another)
	if err != nil {
		return false, fmt.Errorf("read the trips of bin %d out of node %d: %w", binID, nodeID, err)
	}
	return another, nil
}

// HolderTx is the live order that has bin binID and whether a robot has it for
// that order: a hard claim or a confirmed reservation, against a pending one.
// 0 for none. Read after LockTripsOutTx, in a statement of its own: a lock
// waited for returns the order as its hand left it, and only a later statement
// sees the hold that hand confirmed.
// PIN: TestWindowTrip_ATapAndTheHandNeitherErrs
func HolderTx(tx *sql.Tx, binID int64) (orderID int64, robot bool, err error) {
	err = tx.QueryRow(fmt.Sprintf(`SELECT o.id, h.robot FROM (
			SELECT claimed_by AS id, true AS robot FROM bins WHERE id = $1 AND claimed_by IS NOT NULL
			UNION ALL
			SELECT order_id, state = 'confirmed' FROM reservations WHERE bin_id = $1) h
		JOIN orders o ON o.id = h.id AND o.status IN (%s)
		ORDER BY h.robot DESC, o.id LIMIT 1`, protocol.NonTerminalStatusSQLList()), binID).Scan(&orderID, &robot)
	if err == sql.ErrNoRows { //nolint:errorlint // QueryRow.Scan returns it bare
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read who holds bin %d: %w", binID, err)
	}
	return orderID, robot, nil
}

// LockDeliveredTx locks and returns the order that brought bin binID to node
// nodeID for station and stands there delivered, the oldest, sourced by intent
// (orders.source_intent); nil for none. One Core made for the station is its as
// its own is, since the station has a row of each.
// PIN: TestWindowActs_ThePressIsTheReceipt (www)
func LockDeliveredTx(tx *sql.Tx, station string, nodeID, binID int64, intent string) (*Order, error) {
	o, err := ScanOrder(tx.QueryRow(fmt.Sprintf(`SELECT %s FROM orders
		WHERE status = $5 AND completed_at IS NULL AND order_type IN ($6, $7) AND source_intent = $4
		  AND CASE WHEN station_unaware THEN projects_to_station_uid ELSE station_uid END = $1
		  AND EXISTS (SELECT 1 FROM nodes n LEFT JOIN nodes p ON p.id = n.parent_id
			WHERE n.id = $2 AND orders.delivery_node IN (n.name, COALESCE(p.name || '.', '') || n.name))
		  AND EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = orders.id AND ob.bin_id = $3)
		ORDER BY created_at, id LIMIT 1 FOR UPDATE OF orders`, SelectCols),
		station, nodeID, binID, intent, protocol.StatusDelivered, protocol.OrderTypeRetrieve, protocol.OrderTypeRetrieveEmpty))
	if err == sql.ErrNoRows { //nolint:errorlint // QueryRow.Scan returns it bare
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock the delivery of bin %d at node %d: %w", binID, nodeID, err)
	}
	return o, nil
}
