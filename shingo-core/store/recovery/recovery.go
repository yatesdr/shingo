// Package recovery holds Core's recovery writes: the completion repair, the
// release of a terminal order's bin claim, and the recovery_actions record.
// The two repairs cross orders and bins in one transaction each and live here,
// beside the record of who ran them, rather than in the store package. The
// store package keeps one-line delegates on *store.DB (store/recovery.go,
// store/recovery_actions.go); callers name recovery.Action directly.
package recovery

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"shingo/protocol/clock"
	"shingocore/store/internal/helpers"
)

// Action is the recovery_actions row entity.
type Action struct {
	ID         int64     `json:"id"`
	Action     string    `json:"action"`
	TargetType string    `json:"target_type"`
	TargetID   int64     `json:"target_id"`
	Detail     string    `json:"detail"`
	Actor      string    `json:"actor"`
	CreatedAt  time.Time `json:"created_at"`
}

// RecordAction appends a recovery_actions row; db is the database or the
// transaction the action was made in.
func RecordAction(db interface {
	Exec(query string, args ...any) (sql.Result, error)
}, action, targetType string, targetID int64, detail, actor string) error {
	_, err := db.Exec(`INSERT INTO recovery_actions (action, target_type, target_id, detail, actor) VALUES ($1, $2, $3, $4, $5)`,
		action, targetType, targetID, detail, actor)
	return err
}

// ListActions returns recent recovery_actions rows, newest first.
func ListActions(db *sql.DB, limit int) ([]*Action, error) {
	return listActions(db, `ORDER BY id DESC LIMIT $1`, limit)
}

// ListOrderActions returns the rows of one action on an order, newest first.
func ListOrderActions(db *sql.DB, action string, orderID int64) ([]*Action, error) {
	return listActions(db, `WHERE action=$1 AND target_type='order' AND target_id=$2 ORDER BY id DESC`, action, orderID)
}

func listActions(db *sql.DB, which string, args ...any) ([]*Action, error) {
	rows, err := db.Query(`SELECT id, action, target_type, target_id, detail, actor, created_at FROM recovery_actions `+which, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*Action
	for rows.Next() {
		var a Action
		if err := rows.Scan(&a.ID, &a.Action, &a.TargetType, &a.TargetID, &a.Detail, &a.Actor, &a.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, &a)
	}
	return items, rows.Err()
}

// RepairConfirmedOrderCompletion finalizes an order that is already
// confirmed but missing completed_at, while atomically applying the arrival of
// each of its carts still owed one (places: the caller skips a cart already at
// its drop; none is a completion with nothing left to place).
//
// onPlaced is the landing verb, called in this transaction: a repair may be the
// only record that the carrier arrived, so its seat hears of it like any other
// drop. Nil announces nothing.
func RepairConfirmedOrderCompletion(db *sql.DB, orderID int64, places []RepairPlace, onPlaced helpers.OnPlaced) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE orders
		SET completed_at=NOW(), updated_at=NOW()
		WHERE id=$1 AND status='confirmed' AND completed_at IS NULL`, orderID)
	if err != nil {
		return fmt.Errorf("mark completed: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("order %d is not awaiting completion repair", orderID)
	}
	if _, err := tx.Exec(`INSERT INTO order_history (order_id, status, detail, created_at) VALUES ($1, 'confirmed', 'order completion repaired', $2)`, orderID, clock.Now().UTC()); err != nil {
		return fmt.Errorf("insert history: %w", err)
	}
	// The arrival writers' placement (helpers.PlaceBinTx), a handoff scoped to
	// orderID's own claim that keeps the destination slot's claim
	// (BinPlacement.ReleaseDestinationSlot says why), every cart's stations
	// locked first, after the order row. The scope:
	// PIN: TestRepair_ScopesItsUnclaimAndCouplesTheReservation
	intents := make([]helpers.MoveIntent, len(places))
	for i, p := range places {
		intents[i] = helpers.MoveIntent{BinID: p.BinID, To: p.ToNodeID}
	}
	moves, err := helpers.LockMovesTx(tx, intents...)
	if err != nil {
		return err
	}
	ids := make([]int64, len(places))
	for i, p := range places {
		ids[i] = p.BinID
	}
	if err := moves.PinTx(tx, ids...); err != nil {
		return err
	}
	for _, p := range places {
		placed, err := helpers.PlaceBinTx(tx, helpers.BinPlacement{
			BinID:                  p.BinID,
			ToNodeID:               p.ToNodeID,
			PlacedByOrder:          orderID,
			ReleaseClaim:           true,
			ReleaseDestinationSlot: false,
			Staged:                 p.Staged,
			ExpiresAt:              p.ExpiresAt,
			Source:                 helpers.PlacedByCompletionRepair,
			Moves:                  moves,
		})
		if err != nil {
			return err
		}
		if onPlaced != nil {
			if err := onPlaced(tx, placed); err != nil {
				return err
			}
		}
		for _, ghostID := range placed.Evicted {
			log.Printf("WARN: completion repair for order %d evicted a stale bin record (bin %d) to "+
				"_TRANSIT — the slot it repaired onto already recorded another bin; recover via the "+
				"anomalies page", orderID, ghostID)
		}
	}

	return tx.Commit()
}

// RepairPlace is one cart a completion repair places: the cart, the node its
// order's plan sets it down at last, and whether it lands staged.
type RepairPlace struct {
	BinID     int64
	ToNodeID  int64
	Staged    bool
	ExpiresAt *time.Time
}

// ReleaseTerminalBinClaim clears a bin's claim when the claiming order is
// terminal (completed, cancelled or failed) or gone, and refuses while it is
// live. It returns the claiming order's ID.
// PIN: TestCoverage_ReleaseTerminalBinClaimRejectsActiveOrder
func ReleaseTerminalBinClaim(db *sql.DB, binID int64) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var claimedBy sql.NullInt64
	if err := tx.QueryRow(`SELECT claimed_by FROM bins WHERE id=$1 FOR UPDATE`, binID).Scan(&claimedBy); err != nil {
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("bin %d not found", binID)
		}
		return 0, fmt.Errorf("load bin claim: %w", err)
	}
	if !claimedBy.Valid {
		return 0, fmt.Errorf("bin %d is not claimed", binID)
	}

	var status string
	var completedAt sql.NullTime
	err = tx.QueryRow(`SELECT status, completed_at FROM orders WHERE id=$1`, claimedBy.Int64).Scan(&status, &completedAt)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("load claiming order: %w", err)
	}
	if err == nil && !completedAt.Valid && status != "cancelled" && status != "failed" {
		return 0, fmt.Errorf("bin %d is claimed by active order %d (%s)", binID, claimedBy.Int64, status)
	}

	if _, err := tx.Exec(`UPDATE bins SET claimed_by=NULL, updated_at=NOW() WHERE id=$1`, binID); err != nil {
		return 0, fmt.Errorf("release claim: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return claimedBy.Int64, nil
}
