package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"shingo/protocol"
)

// correction.go: the Edge's receipt of Core's corrections (design M8,
// protocol.LogCorrection). Each one taken is a KindCorrection row, written in
// the transaction of what it sets: a count on the seat holding the cart open,
// or nothing, with why. A copy of one taken writes nothing. No correction
// touches a seat's stop or hold.

// The outcomes of a correction the Edge took (Correction.Outcome).
const (
	// CorrectionApplied: a count set on the seat holding the cart open, as
	// Core's count plus the seat's own rows about the cart after its row.
	CorrectionApplied = "applied"
	// CorrectionSuperseded: a count older than one the seat took for the cart
	// after its row (countSupersedes); nothing set.
	CorrectionSuperseded = "superseded"
	// CorrectionNotAtSeat: the node's seat does not hold the cart open (a
	// count), or the node has no live seat; nothing set.
	CorrectionNotAtSeat = "not_at_seat"
	// CorrectionTwoSeats: the station has more than one live seat on the
	// node, so the correction cannot say which; nothing set.
	CorrectionTwoSeats = "two_seats"
	// CorrectionDiffers: a seat correction the seat still differs from (it
	// does not hold Core's cart); nothing set, and the Edge asks the seat
	// repair, whose answer sets the seat.
	CorrectionDiffers = "differs"
	// CorrectionAgrees: a seat correction the seat already agrees with.
	CorrectionAgrees = "agrees"
)

// Correction is a KindCorrection row's body: one of Core's corrections as the
// Edge took it (Core, its id; the seat it was about, 0 for none found; the
// rest as Core sent it, AsOf the row it is as of), the parts of the seat's own
// rows after AsOf it re-applied, and its outcome. The seat after is set from
// the seat's row (AppendSeat).
type Correction struct {
	Core     int64  `json:"core"`
	Kind     string `json:"kind"`
	Seat     int64  `json:"seat"`
	Node     string `json:"node"`
	Cart     int64  `json:"cart"`
	SeatCart int64  `json:"seat_cart,omitempty"`
	Count    *int   `json:"count,omitempty"`
	AsOf     Ref    `json:"as_of"`
	Parts    int    `json:"parts,omitempty"`
	Outcome  string `json:"outcome"`
}

// Taken is what TakeCorrection did: Repeat for a copy of one taken (nothing
// written), else the row it wrote, its outcome and seat, and on CorrectionApplied
// the count it set and the parts it re-applied.
type Taken struct {
	Repeat  bool
	Row     Ref
	Outcome string
	Seat    int64
	Count   int
	Parts   int
}

// TakeCorrection takes one of Core's corrections in one transaction, writing
// its KindCorrection row; a copy of one taken (same id, row and count:
// correctionTaken) writes nothing. With more than one live seat on the node it
// sets nothing (design M8). A count sets the seat holding the cart open to
// Core's count plus the seat's own rows about the cart after its row
// (applyCount), unless a count the seat took since supersedes it. A seat
// correction sets nothing; holds, the caller's, reads on tx whether the seat
// holds Core's cart. An unknown kind writes nothing and is an error. No
// correction touches a stop or a hold. The caller holds the engine's countMu.
// PIN: TestLogCorrection_ACopyWritesNothing, TestLogCorrection_ACountReappliesTheSeatsRowsAfterItsRow
// PIN: TestLogCorrection_NeverLiftsAStop, TestLogCorrection_TwoLiveSeatsOnTheNodeSetNothing
// PIN: TestLogCorrection_AnOlderCountThanTheSeatTookSinceSetsNothing
func TakeCorrection(db *sql.DB, c protocol.LogCorrection, holds func(tx *sql.Tx, seat int64) (bool, error)) (Taken, error) {
	if c.Kind != protocol.LogCorrectionCount && c.Kind != protocol.LogCorrectionSeat {
		return Taken{}, fmt.Errorf("station log: correction %d at %s: kind %q is not one this build takes", c.ID,
			c.Node, c.Kind)
	}
	if c.Kind == protocol.LogCorrectionCount && c.Count == nil {
		return Taken{}, fmt.Errorf("station log: count correction %d at %s carries no count", c.ID, c.Node)
	}
	tx, err := db.Begin()
	if err != nil {
		return Taken{}, fmt.Errorf("station log: take correction %d: %w", c.ID, err)
	}
	defer func() { _ = tx.Rollback() }()
	asOf := Ref{Era: c.AsOfEra, ID: c.AsOf}
	if taken, err := correctionTaken(tx, c, asOf); err != nil || taken {
		return Taken{Repeat: taken}, err
	}
	seats, err := liveSeatsAt(tx, c.Node)
	if err != nil {
		return Taken{}, err
	}
	body := Correction{Core: c.ID, Kind: c.Kind, Node: c.Node, Cart: c.Cart, SeatCart: c.SeatCart, Count: c.Count,
		AsOf: asOf}
	t := Taken{}
	switch {
	case len(seats) > 1:
		body.Outcome = CorrectionTwoSeats
	case len(seats) == 0:
		body.Outcome = CorrectionNotAtSeat
	case c.Kind == protocol.LogCorrectionSeat:
		body.Seat = seats[0].id
		agrees, err := holds(tx, body.Seat)
		if err != nil {
			return Taken{}, fmt.Errorf("station log: read whether seat %d holds Core's cart: %w", body.Seat, err)
		}
		body.Outcome = CorrectionDiffers
		if agrees {
			body.Outcome = CorrectionAgrees
		}
	case seats[0].open != c.Cart:
		body.Seat, body.Outcome = seats[0].id, CorrectionNotAtSeat
	default:
		body.Seat = seats[0].id
		if err := applyCount(tx, c, &body, &t); err != nil {
			return Taken{}, err
		}
	}
	ref, err := AppendSeat(tx, KindCorrection, body.Seat, body)
	if err != nil {
		return Taken{}, err
	}
	if err := tx.Commit(); err != nil {
		return Taken{}, fmt.Errorf("station log: take correction %d: %w", c.ID, err)
	}
	t.Row, t.Outcome, t.Seat = ref, body.Outcome, body.Seat
	return t, nil
}

// applyCount is a count correction at the seat holding its cart open
// (body.Seat): superseded, or set to Core's count plus the seat's own rows
// about the cart after the correction's row, on body and t. One read of those
// rows and, applied, one write of the seat's count; its stop and hold are not
// touched.
func applyCount(tx *sql.Tx, c protocol.LogCorrection, body *Correction, t *Taken) error {
	parts, superseded, err := SeatPartsAfter(tx, body.Seat, c.Cart, body.AsOf, nil)
	if err != nil {
		return err
	}
	if superseded {
		body.Outcome = CorrectionSuperseded
		return nil
	}
	body.Parts = parts
	count := *c.Count + body.Parts
	res, err := tx.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached = ?, updated_at = datetime('now')
		WHERE process_node_id = ? AND active_bin_id = ?`, count, body.Seat, c.Cart)
	if err != nil {
		return fmt.Errorf("station log: set seat %d's count from correction %d: %w", body.Seat, c.ID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("station log: set seat %d's count from correction %d: %d rows (%v)", body.Seat, c.ID, n, err)
	}
	body.Outcome, t.Count, t.Parts = CorrectionApplied, count, body.Parts
	return nil
}

// correctionTaken reports whether the log holds a row of c taken: a correction
// row after c's row with c's id, row and count. One statement over the rows
// after c's row.
func correctionTaken(tx *sql.Tx, c protocol.LogCorrection, asOf Ref) (bool, error) {
	var count any
	if c.Count != nil {
		count = *c.Count
	}
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM station_log
		 WHERE (era > ? OR (era = ? AND id > ?)) AND kind = ?
		   AND json_extract(body, '$.core') = ? AND json_extract(body, '$.as_of.era') = ?
		   AND json_extract(body, '$.as_of.id') = ? AND json_extract(body, '$.count') IS ?
		 LIMIT 1)`, asOf.Era, asOf.Era, asOf.ID, string(KindCorrection), c.ID, asOf.Era, asOf.ID, count).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("station log: read whether correction %d was taken: %w", c.ID, err)
	}
	return n > 0, nil
}

// seatAt is a live seat on a node: its id and the cart it holds open (0 for
// none).
type seatAt struct {
	id, open int64
}

// liveSeatsAt is the station's live seats on node: its process nodes there not
// deleted, of a process not deleted, with the cart each holds open. One
// statement.
func liveSeatsAt(tx *sql.Tx, node string) ([]seatAt, error) {
	rows, err := tx.Query(`SELECT n.id, COALESCE(s.active_bin_id, 0)
		  FROM process_nodes n
		  JOIN processes p ON p.id = n.process_id AND p.deleted_at IS NULL
		  LEFT JOIN process_node_runtime_states s ON s.process_node_id = n.id
		 WHERE n.core_node_name = ? AND n.deleted_at IS NULL
		 ORDER BY n.id`, node)
	if err != nil {
		return nil, fmt.Errorf("station log: read the live seats at %s: %w", node, err)
	}
	defer rows.Close()
	var out []seatAt
	for rows.Next() {
		var s seatAt
		if err := rows.Scan(&s.id, &s.open); err != nil {
			return nil, fmt.Errorf("station log: read the live seats at %s: %w", node, err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// seatRow is a row about a seat after a correction's row, as a correction
// reads it: its key, kind and body.
type seatRow struct {
	ref  Ref
	kind Kind
	body seatRowBody
}

// seatRowBody is the fields a correction reads of a seat's row: a draw's cart,
// role and outcome; the cart a row names and its seat after; a hold carried's
// count, a capture's parts; why; and a correction's own (Core's id, row,
// kind and outcome).
type seatRowBody struct {
	Cart    int64                  `json:"cart"`
	In      protocol.StrokeInput   `json:"in"`
	Out     protocol.StrokeOutcome `json:"out"`
	Count   *int                   `json:"count"`
	Parts   int64                  `json:"parts"`
	Reason  string                 `json:"reason"`
	After   *Seat                  `json:"after"`
	Kind    string                 `json:"kind"`
	AsOf    *Ref                   `json:"as_of"`
	Outcome string                 `json:"outcome"`
}

// correctionReadKinds are the kinds of a seat's rows a count correction reads
// after its row: the ones that move the cart's count (reapplied) and the ones
// that set it (countSupersedes).
const correctionReadKinds = `'draw', 'hold_carried', 'capture', 'count', 'bind', 'release', 'correction'`

// seatRowsAfter is seat's rows after row asOf of the kinds a count correction
// reads, in key order; seat 0 is every seat's. One statement.
func seatRowsAfter(ex DBTX, seat int64, asOf Ref) ([]seatRow, error) {
	rows, err := ex.Query(`SELECT era, id, kind, body FROM station_log
		 WHERE (era > ? OR (era = ? AND id > ?)) AND kind IN (`+correctionReadKinds+`)
		   AND (? = 0 OR json_extract(body, '$.seat') = ?)
		 ORDER BY era, id`, asOf.Era, asOf.Era, asOf.ID, seat, seat)
	if err != nil {
		return nil, fmt.Errorf("station log: read seat %d's rows after %d/%d: %w", seat, asOf.Era, asOf.ID, err)
	}
	defer rows.Close()
	var out []seatRow
	for rows.Next() {
		var r seatRow
		var kind, body string
		if err := rows.Scan(&r.ref.Era, &r.ref.ID, &kind, &body); err != nil {
			return nil, fmt.Errorf("station log: read seat %d's rows: %w", seat, err)
		}
		r.kind = Kind(kind)
		if err := json.Unmarshal([]byte(body), &r.body); err != nil {
			return nil, fmt.Errorf("station log: read seat %d's row %d/%d: %w", seat, r.ref.Era, r.ref.ID,
				errors.Join(errors.New("its body does not decode"), err))
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SeatPartsAfter is what seat's own rows after row at moved cart's count by,
// signed as Core's fold places them (reapplied), and whether one of them is a
// later count of the cart (countSupersedes), when the parts are not to be
// added, for a count Core declared at row at: made, the count, for one a person
// made (shingoedge/engine countAtRow), nil for a count correction (applyCount).
// One statement.
func SeatPartsAfter(ex DBTX, seat, cart int64, at Ref, made *int) (parts int, superseded bool, err error) {
	rows, err := seatRowsAfter(ex, seat, at)
	if err != nil {
		return 0, false, err
	}
	for i := range rows {
		if countSupersedes(rows, i, cart, at, made) {
			return 0, true, nil
		}
	}
	return reapplied(rows, cart), false, nil
}

// CartPartsAfter is what the station's rows after row at moved cart's count by,
// at whichever seats held it, signed as Core's fold places them (reapplied).
// One statement.
func CartPartsAfter(ex DBTX, cart int64, at Ref) (int, error) {
	rows, err := seatRowsAfter(ex, 0, at)
	return reapplied(rows, cart), err
}

// countSupersedes reports whether rows[i], one of a seat's rows after at, is a
// later count of cart than Core's as of at: a RELEASE of the cart, a bind of it
// by a count or a hand load, a count or a count correction of Core's as of a
// later row, or a count that names no row. A count of Core's as of at itself
// is one too, but for another number than made, which is an older count: Core's
// word comes in the order made. A landing's bind and a repair's are not: their
// count is Core's as it stood, which may predate it.
// PIN: TestSeatPartsAfter_OnlyALaterCountSupersedes
func countSupersedes(rows []seatRow, i int, cart int64, at Ref, made *int) bool {
	b := rows[i].body
	if b.Cart != cart {
		return false
	}
	switch rows[i].kind {
	case KindRelease:
		return true
	case KindCount:
		if b.AsOf == nil || b.AsOf.after(at) {
			return true
		}
		return *b.AsOf == at && (made == nil || b.Count == nil || *b.Count == *made+reapplied(rows[:i], cart))
	case KindBind:
		return b.Reason == "count" || b.Reason == "load"
	case KindCorrection:
		return b.Kind == protocol.LogCorrectionCount && b.Outcome == CorrectionApplied && b.AsOf != nil &&
			b.AsOf.after(at)
	}
	return false
}

// reapplied is what rows, a seat's rows after a count correction's row, moved
// cart's count by, signed as Core's fold places them: a draw on the cart that
// the rule charged it (charged or strict, by its charge: off for a consume
// seat, on otherwise), a hold carried onto it (its count on), a capture from
// it (its parts off): the bin the row names, or the seat's where it names none.
func reapplied(rows []seatRow, cart int64) int {
	n := 0
	for _, r := range rows {
		b := r.body
		switch r.kind {
		case KindDraw:
			if b.Cart != cart || (b.Out.Kind != protocol.StrokeCharged && b.Out.Kind != protocol.StrokeStrict) {
				continue
			}
			if b.In.Role == protocol.ClaimRoleConsume {
				n -= b.Out.Charge
			} else {
				n += b.Out.Charge
			}
		case KindHoldCarried:
			if b.After != nil && b.After.Cart == cart && b.Count != nil {
				n += *b.Count
			}
		case KindCapture:
			from := b.Cart
			if from == 0 && b.After != nil {
				from = b.After.Cart
			}
			if from == cart {
				n -= int(b.Parts)
			}
		}
	}
	return n
}
