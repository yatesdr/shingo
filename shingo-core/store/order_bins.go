package store

// Delegate file: order_bins junction CRUD lives in store/orders/.
// ApplyMultiBinArrival stays here as cross-aggregate composition because it
// mutates both the bins and order_bins tables in a single transaction.

import (
	"database/sql"
	"fmt"
	"time"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/orders"
)

// ReplaceOrderBins makes an order's carts say exactly what the current
// allocation claimed, in one statement — the set is replaced, not merged into.
// See the orders-package doc for the stale-row failure this closes.
func (db *DB) ReplaceOrderBins(orderID int64, rows []orders.OrderBinRow) error {
	return orders.ReplaceOrderBins(db.DB, orderID, rows)
}

// ListOrderBins returns an order's rows in plan order.
func (db *DB) ListOrderBins(orderID int64) ([]*orders.OrderBin, error) {
	return orders.ListOrderBins(db.DB, orderID)
}

// ShiftOrderBinSteps moves an order's rows with its plan after a transform
// inserted steps into it.
func (db *DB) ShiftOrderBinSteps(orderID int64, shift map[int]int) error {
	return orders.ShiftOrderBinSteps(db.DB, orderID, shift)
}

// BinPlacement re-exports helpers.BinPlacement so the service layer can name the
// primitive's arguments. service/ cannot import store/internal.
type BinPlacement = helpers.BinPlacement

// PlaceBinTx is the *store.DB entry point to the one placement
// (helpers.PlaceBinTx), for service.BinService's writers. It is a thin delegate
// on purpose: every writer runs the same code, so this adds and decides nothing.
func (db *DB) PlaceBinTx(tx *sql.Tx, p BinPlacement) (Placed, error) {
	return helpers.PlaceBinTx(tx, p)
}

// Placed, OnPlaced, Left and OnLeft re-export the placement's result, the
// landing hook and their departure twins (helpers.Placed, helpers.OnPlaced,
// helpers.Left, helpers.OnLeft) for the service layer, which owns the cart
// word (service.BinService.sendCartWord) and cannot import store/internal.
type (
	Placed   = helpers.Placed
	OnPlaced = helpers.OnPlaced
	Left     = helpers.Left
	OnLeft   = helpers.OnLeft
)

// ApplyMultiBinArrival moves multiple bins to their per-step destinations and
// unclaims them in one transaction, from the caller's arrival instructions,
// every bin's stations locked first, in station order (helpers.LockMovesTx).
// Each instruction is one helpers.PlaceBinTx, the placement every writer runs,
// so a compound child's unclaim is scoped here too (the engine's refuseArrival
// waves compound children past its ownership check). Returns the ids of any
// evicted ghosts for the caller to alert. placedByOrder owns every instruction
// in the call. onPlaced, the landing verb, runs once per bin in this
// transaction, so every bin a settle sets down at a seat is announced; nil
// announces nothing.
// PIN: TestMultiBinSettle_CompoundChildScopesItsUnclaim
func (db *DB) ApplyMultiBinArrival(placedByOrder int64, instructions []orders.BinArrivalInstruction, onPlaced OnPlaced) ([]int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	intents := make([]helpers.MoveIntent, len(instructions))
	for i, inst := range instructions {
		intents[i] = helpers.MoveIntent{BinID: inst.BinID, To: inst.ToNodeID}
	}
	moves, err := helpers.LockMovesTx(tx, intents...)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(instructions))
	for i, inst := range instructions {
		ids[i] = inst.BinID
	}
	if err := moves.PinTx(tx, ids...); err != nil {
		return nil, err
	}
	var evictedGhosts []int64
	for _, inst := range instructions {
		// ONE PLACEMENT. This loop used to spell the whole arrival itself —
		// eviction, the node_id write, the unclaim, the reservation, the slot,
		// the staging state — and every drift between it and the single-bin
		// writer lived in that duplication. See helpers.PlaceBinTx.
		placed, err := helpers.PlaceBinTx(tx, helpers.BinPlacement{
			BinID:                  inst.BinID,
			ToNodeID:               inst.ToNodeID,
			PlacedByOrder:          placedByOrder,
			ReleaseClaim:           true, // a settle is a handoff
			ReleaseDestinationSlot: true,
			Staged:                 inst.Staged,
			ExpiresAt:              inst.ExpiresAt,
			Moves:                  moves,
		})
		if err != nil {
			return nil, err
		}
		if onPlaced != nil {
			if err := onPlaced(tx, placed); err != nil {
				return nil, err
			}
		}
		evictedGhosts = append(evictedGhosts, placed.Evicted...)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit multi-bin arrival: %w", err)
	}
	return evictedGhosts, nil
}

// OrderOwnsNoCargo answers "does this order move a bin of its own?" — the one
// question, through the one spelling (helpers.OwnsNoCargoSQL).
//
// True means a coordinator: it owns legs, and carrying no cart is correct.
// False means an ordinary order, for which carrying no cart is a fault. It costs
// a read, since the answer lives in the child rows; its callers are per-order
// decisions. A read failure answers false ("an ordinary order", every guard's
// existing behaviour) with the error for the caller to log.
// PIN: TestCompletionAnomalies_ACompoundParentIsNotAMissingBin
func (db *DB) OrderOwnsNoCargo(orderID int64) (bool, error) {
	var owns bool
	if err := db.QueryRow(
		`SELECT `+helpers.OwnsNoCargoSQL("o")+` FROM orders o WHERE o.id = $1`, orderID,
	).Scan(&owns); err != nil {
		return false, fmt.Errorf("order %d owns-no-cargo: %w", orderID, err)
	}
	return owns, nil
}

// RecordAppendedLift writes the row of a lift the order's plan grew after its
// rows were written (orders.RecordAppendedLift).
func (db *DB) RecordAppendedLift(o *orders.Order, binID int64, pick int) error {
	return orders.RecordAppendedLift(db.DB, o, binID, pick)
}

// StepNodeSQL is where plan step i of order o happens, in SQL
// (helpers.StepNodeSQL, the twin of domain.StepNode): for readers outside the
// store that read an order's rows as nodes.
func StepNodeSQL(o, i string) string { return helpers.StepNodeSQL(o, i) }

// SourceNodeSQL is where order o lifts from, in SQL (helpers.SourceNodeSQL), for
// the same readers.
func SourceNodeSQL(o string) string { return helpers.SourceNodeSQL(o) }

// OrderTrips is where each order's bin is on its trip (domain.Trip): the one
// question a door asks before it ends a live order. A row answers it when it
// reads delivered or later or carries no cart (Order.TripFromRow); the rest are
// asked of their bins in one statement whatever their number (OrderCartTrips),
// and none when every row answers, then composed (domain.TripOf). Every order
// given has an answer. Carried wins over set down, so a door may still stop a
// robot holding a bin the order claims.
func (db *DB) OrderTrips(list []*orders.Order) (map[int64]domain.Trip, error) {
	trips := make(map[int64]domain.Trip, len(list))
	var ask []int64
	for _, o := range list {
		t, ok := o.TripFromRow()
		trips[o.ID] = t
		if !ok {
			ask = append(ask, o.ID)
		}
	}
	carts, err := db.cartTrips(ask)
	if err != nil {
		return nil, err
	}
	for _, id := range ask {
		trips[id] = domain.TripOf(carts[id])
	}
	return trips, nil
}

// OrderCartTrips is where each bin of each order is on its trip, for every bin
// an order has a row for (helpers.OrderCartTripSQL): one statement whatever the
// number of orders, live or ended. An order with no rows has no entry.
// PIN: TestOrderCartTrips_EachBinsAnswer
func (db *DB) OrderCartTrips(list []*orders.Order) (map[int64][]domain.CartTrip, error) {
	ids := make([]int64, 0, len(list))
	for _, o := range list {
		ids = append(ids, o.ID)
	}
	return db.cartTrips(ids)
}

// EndedWithARelaySince is orders.EndedWithARelaySince: the orders the stranded
// sweep asks OrderCartTrips of for a bin set down short.
func (db *DB) EndedWithARelaySince(since time.Time) ([]*orders.Order, error) {
	return orders.EndedWithARelaySince(db.DB, since)
}

// cartTrips runs helpers.OrderCartTripSQL over ids; none for no ids.
func (db *DB) cartTrips(ids []int64) (map[int64][]domain.CartTrip, error) {
	out := map[int64][]domain.CartTrip{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Query(helpers.OrderCartTripSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("where the bins of orders %v are: %w", ids, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var c domain.CartTrip
		var carried, atLast, short bool
		if err := rows.Scan(&id, &c.BinID, &carried, &atLast, &short); err != nil {
			return nil, fmt.Errorf("where the bins of orders %v are: scan: %w", ids, err)
		}
		switch {
		case carried:
			c.Trip = domain.TripCarried
		case atLast:
			c.Trip = domain.TripSetDown
		case short:
			c.Trip = domain.TripSetDownShort
		}
		out[id] = append(out[id], c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("where the bins of orders %v are: %w", ids, err)
	}
	return out, nil
}
