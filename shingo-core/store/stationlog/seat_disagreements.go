package stationlog

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// seat_disagreements.go: the seats whose station holds a cart Core does not
// hold there, or holds none where Core holds one, for /inventory's doubt
// line: K7's seat corrections still open.

// SeatDisagreement is a seat whose station holds cart SeatCart (0 for none)
// where Core holds Cart (0 for none), still open: the station's cart's label
// and part, whether Core retired it, and the label and part of Core's cart.
type SeatDisagreement struct {
	Station   string
	Node      string
	Seat      int64
	SeatCart  int64
	Label     string
	Part      string
	Retired   bool
	Cart      int64
	CartLabel string
	CartPart  string
}

// OpenSeatDisagreements is each seat's latest seat correction
// (helpers.WriteSeatCorrectionTx keeps one per disagreement) that is still
// open: no draw has stood at the seat (verdict row 3) and no person has
// counted there since its last row, the writer's own test with no upper row.
// It names a cart the station holds, or, at an empty seat (the station holds
// none, Core holds one), its last row is a flagged draw: row 4, parts drawn
// with no cart to take them (another style's part stands). A correction
// anchored at or above where Core closed its row's era (BelowCloseSQL) is not
// read. Two statements: the seats'
// latest corrections, then which closed (closedSince).
// PIN: TestSeatDisagreements_OpenUntilADrawStandsOrAPersonCounts
// PIN: TestSeatDisagreements_AnEmptySeatWhereCoreHoldsABin
func OpenSeatDisagreements(q querier) ([]SeatDisagreement, error) {
	rows, err := q.Query(`WITH latest AS (
			SELECT DISTINCT ON (r.station_uid, r.node, r.seat) r.station_uid, r.node, r.seat, r.seat_cart, r.cart,
			       r.era, r.id
			  FROM (SELECT c.id AS correction, c.station_uid, c.node, c.seat, c.seat_cart, c.cart,
			               c.as_of_era AS era, c.as_of AS id
			          FROM station_log_corrections c WHERE c.kind = $1) r
			 WHERE `+BelowCloseSQL("r")+`
			 ORDER BY r.station_uid, r.node, r.seat, r.era DESC, r.id DESC, r.correction DESC)
		SELECT l.station_uid, l.node, l.seat, l.seat_cart, COALESCE(b.label, ''), COALESCE(b.payload_code, ''),
		       COALESCE(b.status = 'retired', false), l.cart, COALESCE(c.label, ''), COALESCE(c.payload_code, ''),
		       l.era, l.id
		  FROM latest l
		  LEFT JOIN bins b ON b.id = l.seat_cart
		  LEFT JOIN bins c ON c.id = l.cart
		 WHERE l.seat_cart <> 0
		    OR EXISTS (SELECT 1 FROM station_log_verdicts v WHERE v.station_uid = l.station_uid AND v.era = l.era
		                  AND v.id = l.id AND v.m6_row = 4 AND v.verdict = $2)
		 ORDER BY l.node, l.station_uid, l.seat`, helpers.CorrectionSeat, VerdictFlagged)
	if err != nil {
		return nil, fmt.Errorf("read the seats that disagree with Core: %w", err)
	}
	var all []latestCorrection
	for rows.Next() {
		var c latestCorrection
		var seat sql.NullInt64
		if err := rows.Scan(&c.Station, &c.Node, &seat, &c.SeatCart, &c.Label, &c.Part, &c.Retired, &c.Cart,
			&c.CartLabel, &c.CartPart, &c.era, &c.id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the seats that disagree with Core: %w", err)
		}
		c.Seat, c.seat = seat.Int64, seat
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the seats that disagree with Core: %w", err)
	}
	closed, err := closedSince(q, all)
	if err != nil {
		return nil, err
	}
	var out []SeatDisagreement
	for i, c := range all {
		if !closed[i] {
			out = append(out, c.SeatDisagreement)
		}
	}
	return out, nil
}

// latestCorrection is a seat's latest seat correction: the disagreement, the
// seat as the correction holds it (NULL for a seat the draw did not name),
// and the row it stands at.
type latestCorrection struct {
	SeatDisagreement
	seat    sql.NullInt64
	era, id int64
}

// closedSince is which of cs closed after its row: a draw stood at its seat
// (verdict row 3), or a person counted there (a count, or a bind by count,
// whose by is no Core actor). One statement for them all, each probe bounded
// by its correction's row as a value, so the planner reads each as a range
// of a primary key from that row on rather than the station's whole log.
func closedSince(q querier, cs []latestCorrection) (map[int]bool, error) {
	closed := map[int]bool{}
	if len(cs) == 0 {
		return closed, nil
	}
	var b strings.Builder
	args := []any{protocol.ActorCoreLifecycle}
	for i, c := range cs {
		n := len(args)
		var seat any
		if c.seat.Valid {
			seat = c.seat.Int64
		}
		args = append(args, c.Station, c.era, c.id, c.Node, seat)
		if i > 0 {
			b.WriteString("\n\t\tUNION ALL ")
		}
		fmt.Fprintf(&b, `SELECT %[1]d WHERE EXISTS (SELECT 1 FROM station_log_verdicts v
			WHERE v.station_uid = $%[2]d AND (v.era, v.id) > ($%[3]d, $%[4]d) AND v.m6_row = 3 AND v.node = $%[5]d
			  AND v.seat = COALESCE($%[6]d::bigint, 0))
		   OR EXISTS (SELECT 1 FROM station_log g
			WHERE g.station_uid = $%[2]d AND (g.era, g.id) > ($%[3]d, $%[4]d)
			  AND (g.kind = 'count' OR (g.kind = 'bind' AND g.body->>'reason' = 'count'))
			  AND g.body->'seat' = to_jsonb($%[6]d::bigint) AND COALESCE(g.body->>'by', '') NOT IN ('', $1))`,
			i, n+1, n+2, n+3, n+4, n+5)
	}
	rows, err := q.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("read which seat disagreements closed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			return nil, fmt.Errorf("read which seat disagreements closed: %w", err)
		}
		closed[i] = true
	}
	return closed, rows.Err()
}
