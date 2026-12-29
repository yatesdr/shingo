package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// HeldPickupExchange is one same-part claim exchange at a dig
// (dispatch/claim_exchange.go): the holder gives up the mouth bin it
// hard-claims for a pickup its robot has not reached, and takes the bin behind
// it; the digger, not yet dispatched, takes a hold on the mouth bin. Every
// field is what the decision read; the transaction re-checks each under locks.
type HeldPickupExchange struct {
	HolderID, DiggerID      int64
	MouthBin, DeepBin       int64
	MouthNodeID, DeepNodeID int64
	HolderWaitIndex         int
	HolderUpdatedAt         time.Time
	HolderStepsWas          string
	HolderStepsNow          string
	DiggerStepsWas          string
	DiggerStepsNow          string
	HolderNote, DiggerNote  string
	MouthNote, DeepNote     string
}

// claimExchangeActor names the exchange on the reservation rows and the ledger.
const claimExchangeActor = "claim-exchange"

// ErrExchangeRefused is an exchange whose re-check failed: nothing is written,
// and the caller parks the digger as it would have. The wrapped text says
// which re-check.
var ErrExchangeRefused = errors.New("claim exchange refused")

// ExchangeHeldPickup writes a claim exchange in ONE transaction, or nothing.
// It returns false and an error wrapping ErrExchangeRefused when a re-check
// refuses it:
//
//   - the holder is still at the wait index, plan and updated_at the decision
//     read (a release whose append CAS landed in between bumped updated_at,
//     orders.ClaimAppend), and non-terminal;
//   - the digger is still acquiring with the plan the decision read;
//   - the mouth bin is still at its slot, unlocked, claimed by the holder, and
//     held by no other order; the deep bin still at its slot, unlocked,
//     unclaimed, and held by nobody but the digger.
//
// Then the holder's claim and hold move from the mouth bin to the deep bin, the
// digger holds the mouth bin pending, both plans and the holder's row are
// re-pointed, and one claim_exchanged audit_log row is written per order and
// bin (not order_history, where a `staged` row would read as a new staging).
func (db *DB) ExchangeHeldPickup(ex HeldPickupExchange) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, fmt.Errorf("claim exchange: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := exchangeHeldPickupTx(tx, ex); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("claim exchange: commit: %w", err)
	}
	return true, nil
}

func exchangeHeldPickupTx(tx *sql.Tx, ex HeldPickupExchange) error {
	now := clock.Now().UTC()
	refused := func(why string) error { return fmt.Errorf("%w: %s", ErrExchangeRefused, why) }
	one := func(why, q string, args ...any) error {
		res, err := tx.Exec(q, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return refused(why)
		}
		return nil
	}

	if err := one("the holder changed since the decision read it", fmt.Sprintf(`UPDATE orders SET steps_json=$1, updated_at=$2
		WHERE id=$3 AND wait_index=$4 AND updated_at=$5 AND steps_json=$6 AND status NOT IN (%s)`,
		protocol.TerminalStatusSQLList()),
		ex.HolderStepsNow, now, ex.HolderID, ex.HolderWaitIndex, ex.HolderUpdatedAt, ex.HolderStepsWas); err != nil {
		return err
	}
	if err := one("the digger changed since the decision read it", fmt.Sprintf(`UPDATE orders SET steps_json=$1, updated_at=$2
		WHERE id=$3 AND steps_json=$4 AND %s`, orders.AcquiringSQL("")),
		ex.DiggerStepsNow, now, ex.DiggerID, ex.DiggerStepsWas); err != nil {
		return err
	}

	var mouthOK, deepOK bool
	if err := tx.QueryRow(`SELECT
		  bool_or(id=$1 AND node_id=$3 AND NOT locked AND claimed_by=$5),
		  bool_or(id=$2 AND node_id=$4 AND NOT locked AND claimed_by IS NULL)
		FROM (SELECT id, node_id, locked, claimed_by FROM bins WHERE id IN ($1,$2) ORDER BY id FOR UPDATE) b`,
		ex.MouthBin, ex.DeepBin, ex.MouthNodeID, ex.DeepNodeID, ex.HolderID).Scan(&mouthOK, &deepOK); err != nil {
		return err
	}
	if !mouthOK || !deepOK {
		return refused("a bin moved, locked or changed hands")
	}
	var strangers int
	if err := tx.QueryRow(`SELECT count(*) FROM reservations
		WHERE resource_kind=$1 AND `+reservations.ActiveStateSQL("")+`
		  AND ((bin_id=$2 AND order_id<>$4) OR (bin_id=$3 AND order_id<>$5))`,
		string(reservations.KindBin), ex.MouthBin, ex.DeepBin, ex.HolderID, ex.DiggerID).Scan(&strangers); err != nil {
		return err
	}
	if strangers != 0 {
		return refused("another order holds one of the bins")
	}

	if err := one("the mouth bin's claim moved", `UPDATE bins SET claimed_by=NULL, updated_at=$3 WHERE id=$1 AND claimed_by=$2`,
		ex.MouthBin, ex.HolderID, now); err != nil {
		return err
	}
	if err := reservations.ReleaseByBinForOrder(tx, ex.MouthBin, ex.HolderID); err != nil {
		return err
	}
	if err := reservations.Release(tx, ex.DiggerID, ex.DeepBin); err != nil {
		return err
	}
	if err := reservations.Acquire(tx, ex.HolderID, ex.HolderID, ex.DeepBin, claimExchangeActor); err != nil {
		return refusedOr(err, refused)
	}
	if err := bins.ClaimTx(tx, ex.DeepBin, ex.HolderID); err != nil {
		return refused(err.Error())
	}
	if err := reservations.Confirm(tx, ex.HolderID, ex.DeepBin); err != nil {
		return err
	}
	if err := reservations.Acquire(tx, ex.DiggerID, ex.DiggerID, ex.MouthBin, claimExchangeActor); err != nil {
		return refusedOr(err, refused)
	}
	if _, err := tx.Exec(`UPDATE order_bins SET bin_id=$3 WHERE order_id=$1 AND bin_id=$2`,
		ex.HolderID, ex.MouthBin, ex.DeepBin); err != nil {
		return err
	}
	for _, row := range []struct {
		entity string
		id     int64
		note   string
	}{
		{"order", ex.HolderID, ex.HolderNote}, {"order", ex.DiggerID, ex.DiggerNote},
		{"bin", ex.MouthBin, ex.MouthNote}, {"bin", ex.DeepBin, ex.DeepNote},
	} {
		if _, err := tx.Exec(`INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor)
			VALUES ($1, $2, 'claim_exchanged', '', $3, $4)`, row.entity, row.id, row.note, claimExchangeActor); err != nil {
			return err
		}
	}
	return nil
}

// refusedOr reads a reservation refusal (a conflict, an owner gone, a dug
// lane) as a refused exchange, and anything else as the error it is.
func refusedOr(err error, refused func(string) error) error {
	if errors.Is(err, reservations.ErrReservationConflict) || errors.Is(err, reservations.ErrOwnerEnded) ||
		errors.Is(err, reservations.ErrLaneDugByAnother) || errors.Is(err, reservations.ErrNotTheNamedBin) {
		return refused(err.Error())
	}
	return err
}

// HeldPickupReaim is a waiting pull re-aimed at the cart in front of its own
// in the same lane (dispatch.reaimAtFront): nothing holds the front cart, so
// the pull's cart waits for a dig while the front cart waits for nobody. The
// pull gives up its cart and takes the front one; its plan is re-pointed by
// the gate's release (rebindGatedPickup), which resolves the pickup by cart.
// Every field is what the decision read; the transaction re-checks each under
// locks.
type HeldPickupReaim struct {
	OrderID, LaneOwner int64
	WaitIndex          int
	UpdatedAt          time.Time
	From, To           int64
	FromNodeID         int64
	ToNodeID           int64
	OrderNote          string
	FromNote, ToNote   string
}

// ReaimHeldPickup writes a re-aim in ONE transaction, or nothing, as
// ExchangeHeldPickup does with two orders. It returns false and an error
// wrapping ErrExchangeRefused when a re-check refuses it: the order is still
// at the wait index and updated_at the decision read, and non-terminal; its
// cart is still at its slot, unlocked and claimed by it; the front cart is
// still at its slot, unlocked, unclaimed, and held by no other order. Then
// the order's claim, hold and cart row move to the front cart, and one
// pickup_reaimed audit_log row is written for the order and each bin.
// PIN: TestReaim_CancellingTheFrontOrderReaimsTheWaitingPullAtTheFrontCart (dispatch)
func (db *DB) ReaimHeldPickup(r HeldPickupReaim) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, fmt.Errorf("pickup re-aim: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := reaimHeldPickupTx(tx, r); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("pickup re-aim: commit: %w", err)
	}
	return true, nil
}

func reaimHeldPickupTx(tx *sql.Tx, r HeldPickupReaim) error {
	now := clock.Now().UTC()
	refused := func(why string) error { return fmt.Errorf("%w: %s", ErrExchangeRefused, why) }
	res, err := tx.Exec(fmt.Sprintf(`UPDATE orders SET updated_at=$1
		WHERE id=$2 AND wait_index=$3 AND updated_at=$4 AND status NOT IN (%s)`, protocol.TerminalStatusSQLList()),
		now, r.OrderID, r.WaitIndex, r.UpdatedAt)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return refused("the order changed since the decision read it")
	}
	var fromOK, toOK bool
	if err := tx.QueryRow(`SELECT
		  bool_or(id=$1 AND node_id=$3 AND NOT locked AND claimed_by=$5),
		  bool_or(id=$2 AND node_id=$4 AND NOT locked AND claimed_by IS NULL)
		FROM (SELECT id, node_id, locked, claimed_by FROM bins WHERE id IN ($1,$2) ORDER BY id FOR UPDATE) b`,
		r.From, r.To, r.FromNodeID, r.ToNodeID, r.OrderID).Scan(&fromOK, &toOK); err != nil {
		return err
	}
	if !fromOK || !toOK {
		return refused("a cart moved, locked or changed hands")
	}
	var strangers int
	if err := tx.QueryRow(`SELECT count(*) FROM reservations
		WHERE resource_kind=$1 AND `+reservations.ActiveStateSQL("")+` AND bin_id IN ($2,$3) AND order_id<>$4`,
		string(reservations.KindBin), r.From, r.To, r.OrderID).Scan(&strangers); err != nil {
		return err
	}
	if strangers != 0 {
		return refused("another order holds one of the carts")
	}
	if _, err := tx.Exec(`UPDATE bins SET claimed_by=NULL, updated_at=$3 WHERE id=$1 AND claimed_by=$2`,
		r.From, r.OrderID, now); err != nil {
		return err
	}
	if err := reservations.ReleaseByBinForOrder(tx, r.From, r.OrderID); err != nil {
		return err
	}
	if err := reservations.Acquire(tx, r.OrderID, r.LaneOwner, r.To, pickupReaimActor); err != nil {
		return refusedOr(err, refused)
	}
	if err := bins.ClaimTx(tx, r.To, r.OrderID); err != nil {
		return refused(err.Error())
	}
	if err := reservations.Confirm(tx, r.OrderID, r.To); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE order_bins SET bin_id=$3 WHERE order_id=$1 AND bin_id=$2`,
		r.OrderID, r.From, r.To); err != nil {
		return err
	}
	for _, row := range []struct {
		entity string
		id     int64
		note   string
	}{{"order", r.OrderID, r.OrderNote}, {"bin", r.From, r.FromNote}, {"bin", r.To, r.ToNote}} {
		if _, err := tx.Exec(`INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor)
			VALUES ($1, $2, 'pickup_reaimed', '', $3, $4)`, row.entity, row.id, row.note, pickupReaimActor); err != nil {
			return err
		}
	}
	return nil
}

// pickupReaimActor names the re-aim on the reservation rows and the ledger.
const pickupReaimActor = "pickup-reaim"
