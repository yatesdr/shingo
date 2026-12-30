package store

// bin_returns.go — what became of a bin a cancelled or failed order left on a
// robot's deck or short of its last drop, as Core reports it on
// protocol.SubjectBinReturn.
//
// DISPLAY ONLY. One row per bin an ended order left, keyed by the order's
// uuid and the bin's label (Edge v76), read by the orders board and the
// changeover row to print a line per bin. Nothing decides anything from it:
// the order is already terminal here, and this table moves no order status
// and no lineside count.

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"shingo/protocol"
)

// BinReturn is one bin's notice of an ended order, the latest state that
// stood (see BinReturnSupersedes).
type BinReturn struct {
	OrderUUID   string
	BinLabel    string
	PayloadCode string
	State       string // protocol.BinReturnReturning | Returned | Held
	Destination string
	Reason      string
	UpdatedAt   time.Time
}

// BinReturnSupersedes reports whether the incoming notice may replace the
// stored one. THE ONE SPELLING OF THE PRECEDENCE RULE. Notices can arrive out
// of order, so:
//
//   - returned is final, and replaces whatever stands: the bin is back;
//   - between returning and held, the one Core said last stands (UpdatedAt, the
//     notice's own time): a held bin is taken home when there is room for it,
//     and a return that ended without placing its bin is held.
//
// An unknown incoming state never supersedes anything.
// PIN: TestBinReturnSupersedes
// PIN: TestUpsertBinReturn_OutOfOrderArrivalKeepsTheFinalState
func BinReturnSupersedes(stored, incoming BinReturn) bool {
	switch incoming.State {
	case protocol.BinReturnReturned:
		return true
	case protocol.BinReturnReturning, protocol.BinReturnHeld:
		return stored.State != protocol.BinReturnReturned && !incoming.UpdatedAt.Before(stored.UpdatedAt)
	}
	return false
}

// UpsertBinReturn stores r unless the row already standing for its order's
// bin (the order's uuid and the bin's label) stays
// (BinReturnSupersedes): another bin's notice of the same order is its own
// row. Reports whether r was written.
// PIN: TestUpsertBinReturn_EachBinOfAnOrderKeepsItsOwnState
func (db *DB) UpsertBinReturn(r BinReturn) (bool, error) {
	if r.OrderUUID == "" {
		return false, errors.New("bin return: empty order uuid")
	}
	if !BinReturnSupersedes(BinReturn{}, r) {
		return false, fmt.Errorf("bin return: unknown state %q", r.State)
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now()
	}
	wrote := false
	err := db.Transaction(func(tx *sql.Tx) error {
		var (
			stored BinReturn
			at     string
		)
		err := tx.QueryRow(`SELECT state, updated_at FROM bin_returns WHERE order_uuid = ? AND bin_label = ?`,
			r.OrderUUID, r.BinLabel).Scan(&stored.State, &at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		stored.UpdatedAt = binReturnTime(at)
		if err == nil && !BinReturnSupersedes(stored, r) {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO bin_returns
			(order_uuid, bin_label, payload_code, state, destination, reason, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (order_uuid, bin_label) DO UPDATE SET
				payload_code = excluded.payload_code,
				state = excluded.state, destination = excluded.destination,
				reason = excluded.reason, updated_at = excluded.updated_at`,
			r.OrderUUID, r.BinLabel, r.PayloadCode, r.State, r.Destination, r.Reason,
			r.UpdatedAt.UTC().Format(time.RFC3339Nano))
		wrote = err == nil
		return err
	})
	if err != nil {
		return false, fmt.Errorf("write bin return for order %s: %w", r.OrderUUID, err)
	}
	return wrote, nil
}

// binReturnTime reads a stored updated_at; one that does not parse is zero.
func binReturnTime(at string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, at)
	return t
}

// BinReturnsForOrders returns the stored notices of each of uuids that has
// any, keyed by order uuid, one per bin in bin-label order. One read.
func (db *DB) BinReturnsForOrders(uuids []string) (map[string][]BinReturn, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	args := make([]any, len(uuids))
	for i, u := range uuids {
		args[i] = u
	}
	rows, err := db.Query(`SELECT order_uuid, bin_label, payload_code, state, destination, reason, updated_at
		FROM bin_returns WHERE order_uuid IN (?`+strings.Repeat(",?", len(uuids)-1)+`)
		ORDER BY order_uuid, bin_label`, args...)
	if err != nil {
		return nil, fmt.Errorf("read bin returns: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]BinReturn)
	for rows.Next() {
		var (
			r  BinReturn
			at string
		)
		if err := rows.Scan(&r.OrderUUID, &r.BinLabel, &r.PayloadCode, &r.State,
			&r.Destination, &r.Reason, &at); err != nil {
			return nil, fmt.Errorf("scan bin return: %w", err)
		}
		r.UpdatedAt = binReturnTime(at)
		out[r.OrderUUID] = append(out[r.OrderUUID], r)
	}
	return out, rows.Err()
}
