package helpers

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
)

// corrections.go: what Core tells a station of its seats. A correction names
// a seat's node and says only which cart is at the seat (CorrectionSeat; cart
// 0 for none; one row per disagreement, WriteSeatCorrectionTx) or that cart's
// count as of a row of the station's log (CorrectionCount). It is held, to be
// sent once (stationlog.DueCorrections), or listed and never to be sent where
// the station has more than one seat on the node: Core cannot say which seat
// it is about.
// PIN: TestCorrection_ANodeWithTwoSeatsIsListedNotHeld

// The corrections' kinds and states (station_log_corrections). A kind is the
// wire's (protocol.LogCorrection.Kind).
const (
	CorrectionSeat  = protocol.LogCorrectionSeat
	CorrectionCount = protocol.LogCorrectionCount

	CorrectionHeld   = "held"
	CorrectionListed = "listed"
)

// Correction is one correction Core built for a station's seat at Node: Seat
// is the Edge's seat id where a draw named it (0 for one Core does not know);
// State is CorrectionHeld or CorrectionListed, as CorrectionStatesTx reads it.
type Correction struct {
	Station string
	Seat    int64
	Node    string
	Kind    string
	Cart    int64
	Count   *int
	AsOfEra int64
	AsOf    int64
	Cause   string
	State   string
}

// Execer is the statement door the correction writer takes: a *sql.Tx or a
// *sql.DB.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// CorrectionStateSQL is a correction's state, for the station and node the
// expressions station and node name: listed (the expression listed) where the
// station has more than one seat on the node (processes of the station
// claiming it, by a style's claim or a position), held (held) otherwise.
func CorrectionStateSQL(station, node, listed, held string) string {
	return `CASE WHEN (SELECT count(DISTINCT p.process_id) FROM (
	                    SELECT sc.process_id FROM style_claims sc
	                      JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
	                     WHERE ` + node + ` IN (sc.core_node_name, sc.paired_core_node) AND ps.station_uid = ` + station + `
	                    UNION
	                    SELECT pp.process_id FROM process_positions pp
	                      JOIN process_styles ps ON ps.process_id = pp.process_id
	                     WHERE pp.core_node_name = ` + node + ` AND ps.station_uid = ` + station + `) p) > 1
	            THEN ` + listed + ` ELSE ` + held + ` END`
}

// CorrectionStatesTx is a correction's state at each of nodes for station
// (CorrectionStateSQL), read in one statement, so a writer of several takes
// it as a value.
// PIN: TestCorrection_APageAtANodeWithTwoSeatsListsItsCorrections
func CorrectionStatesTx(q RowsQuerier, station string, nodes []string) (map[string]string, error) {
	rows, err := q.Query(`SELECT n.node, `+CorrectionStateSQL("$1", "n.node", "$3", "$4")+`
		  FROM unnest($2::text[]) AS n(node)`, station, nodes, CorrectionListed, CorrectionHeld)
	if err != nil {
		return nil, fmt.Errorf("read station %s's seats at %v: %w", station, nodes, err)
	}
	defer rows.Close()
	out := make(map[string]string, len(nodes))
	for rows.Next() {
		var node, state string
		if err := rows.Scan(&node, &state); err != nil {
			return nil, fmt.Errorf("read station %s's seats at %v: %w", station, nodes, err)
		}
		out[node] = state
	}
	return out, rows.Err()
}

// checkState refuses a correction whose State is neither held nor listed.
func checkState(c Correction) error {
	if c.State != CorrectionHeld && c.State != CorrectionListed {
		return fmt.Errorf("station %s's %s correction at %s: state %q is neither %s nor %s", c.Station, c.Kind, c.Node,
			c.State, CorrectionHeld, CorrectionListed)
	}
	return nil
}

// WriteCorrectionTx keeps c (a cart's count as of a row) in c.State. The
// cart's latest correction of c's kind at the node (the newest at its row),
// while unsent and at or below c's row, moves in place to c: count, row,
// cause, made_at and state, never sent_at. Otherwise c is a row of its own,
// at a sent one's row too (the key, station_log_corrections_unsent_once, holds
// one unsent correction at a row), so an Edge that takes each count sent as of
// its row, and re-applies its own rows after it, ends on Core's count.
// One statement, its read of the latest bounded by c's values.
// PIN: TestCorrection_ACountMovesInPlaceUntilItIsSent
// PIN: TestScenario_StationLog_ASecondCountAtCoreAtOneRowReachesTheEdge
func WriteCorrectionTx(ex Execer, c Correction) error {
	if err := checkState(c); err != nil {
		return err
	}
	var seat any
	if c.Seat != 0 {
		seat = c.Seat
	}
	if _, err := ex.Exec(`WITH latest AS (
			SELECT id FROM station_log_corrections
			 WHERE station_uid = $1 AND kind = $4 AND node = $3 AND cart = $5
			 ORDER BY as_of_era DESC, as_of DESC, id DESC LIMIT 1),
		moved AS (
			UPDATE station_log_corrections c SET count = $6, as_of_era = $7, as_of = $8, cause = $9, made_at = now(),
			       state = $10::text
			  FROM latest l WHERE c.id = l.id AND c.sent_at IS NULL AND (c.as_of_era, c.as_of) <= ($7, $8)
			RETURNING c.id)
		INSERT INTO station_log_corrections
			(station_uid, seat, node, kind, cart, count, as_of_era, as_of, cause, state)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text
		 WHERE NOT EXISTS (SELECT 1 FROM moved)
		ON CONFLICT (station_uid, kind, node, cart, as_of_era, as_of) WHERE sent_at IS NULL DO NOTHING`,
		c.Station, seat, c.Node, c.Kind, c.Cart, c.Count, c.AsOfEra, c.AsOf, c.Cause, c.State); err != nil {
		return fmt.Errorf("keep station %s's %s correction at %s: %w", c.Station, c.Kind, c.Node, err)
	}
	return nil
}

// PersonCountSQL picks the rows of station_log a person counted a seat by: a
// count, or a bind by count, whose by is no Core actor. It is written as
// idx_station_log_person_count's predicate, which a plan must match to use it.
// PIN: TestV220_UpAndDown
const PersonCountSQL = `(kind = 'count' OR kind = 'bind' AND body->>'reason' = 'count')
			AND COALESCE(body->>'by', '') NOT IN ('', '` + protocol.ActorCoreLifecycle + `')`

// SeatClosedSQL is whether a disagreement at seat (NULL for one its draw did
// not name) of node closed in station's log between two rows, each written as
// its era and its id: a draw stood there (verdict row 3), or a person counted
// there. Each part takes the first row after the earlier one in the order of
// its own index, and only that row is held to the later one: Postgres judges a
// range of (era, id) by the era alone, and takes it for a few rows. The key's
// first column has a bound of its own, as a scan ends on no other.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func SeatClosedSQL(station, node, seat, after, before string) string {
	closed := func(table, key, at, where string) string {
		return `EXISTS (SELECT 1 FROM (SELECT era, id FROM ` + table + ` WHERE station_uid = ` + station + ` AND ` + where + `
			   AND ` + key + ` <= ` + at + ` AND (` + key + `, era, id) > (` + at + `, ` + after + `)
			 ORDER BY ` + key + `, era, id LIMIT 1) c WHERE (c.era, c.id) < (` + before + `))`
	}
	stood := func(kind string) string {
		return closed("station_log_verdicts", "node", node, "kind = '"+kind+"' AND m6_row = 3 AND seat = COALESCE("+seat+", 0)")
	}
	// hold_carried is stationlog's KindHoldCarried, the other kind judged row 3.
	return `(` + stood(protocol.LogKindDraw) + ` OR ` + stood("hold_carried") + `
			OR ` + closed("station_log", "(body->'seat')", "to_jsonb("+seat+")", PersonCountSQL) + `)`
}

// WriteSeatCorrectionTx keeps row 4's seat correction c (Core's cart c.Cart
// at seat c.Seat of c.Node, on the draw c.AsOf, in c.State) where the seat
// held seatCart: one row per disagreement. The seat's latest correction is
// open while it names the same two carts and no draw has stood at the seat
// (verdict row 3) and no person's count has been made there (a count row, or a
// bind by count, whose by is a person: protocol.IsLifecycleActor) since its
// last row. A draw on it moves its last row, cause, state and made_at (never
// sent_at, so a row sent stays sent); one at or below that row writes nothing;
// any other opens a row. At most two statements: the latest, then the write
// with what closed it (SeatClosedSQL).
// PIN: TestCorrection_ADisagreementKeepsOneSeatCorrection, TestCorrection_APersonsCountAtTheSeatClosesADisagreement
// PIN: TestCorrection_ACorrectionIsDueOnce
func WriteSeatCorrectionTx(tx *sql.Tx, c Correction, seatCart int64) error {
	if err := checkState(c); err != nil {
		return err
	}
	var seat any
	if c.Seat != 0 {
		seat = c.Seat
	}
	var l struct{ id, seatCart, cart, era, asOf int64 }
	err := tx.QueryRow(`SELECT id, seat_cart, cart, as_of_era, as_of FROM station_log_corrections
		 WHERE station_uid = $1 AND kind = '`+CorrectionSeat+`' AND node = $2 AND seat IS NOT DISTINCT FROM $3::bigint
		 ORDER BY as_of_era DESC, as_of DESC, id DESC LIMIT 1`, c.Station, c.Node, seat).
		Scan(&l.id, &l.seatCart, &l.cart, &l.era, &l.asOf)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read station %s's latest seat correction at %s: %w", c.Station, c.Node, err)
	}
	if found && (l.era > c.AsOfEra || (l.era == c.AsOfEra && l.asOf >= c.AsOf)) {
		return nil
	}
	var open any
	if found && l.cart == c.Cart && l.seatCart == seatCart {
		open = l.id
	}
	if _, err := tx.Exec(`WITH open AS (
			SELECT $10::bigint AS id
			 WHERE $10::bigint IS NOT NULL
			   AND NOT `+SeatClosedSQL("$1", "$3", "$2::bigint", "$11::bigint, $12::bigint", "$6::bigint, $7::bigint")+`),
		moved AS (
			UPDATE station_log_corrections c SET as_of_era = $6, as_of = $7, cause = $8, made_at = now(), state = $9::text
			  FROM open o WHERE c.id = o.id RETURNING c.id)
		INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, seat_cart, as_of_era, as_of, cause, state)
		SELECT $1, $2::bigint, $3, '`+CorrectionSeat+`', $4, $5, $6, $7, $8, $9::text
		 WHERE NOT EXISTS (SELECT 1 FROM moved)
		ON CONFLICT (station_uid, kind, node, cart, as_of_era, as_of) WHERE sent_at IS NULL DO NOTHING`,
		c.Station, seat, c.Node, c.Cart, seatCart, c.AsOfEra, c.AsOf, c.Cause, c.State, open, l.era, l.asOf); err != nil {
		return fmt.Errorf("keep station %s's seat correction at %s: %w", c.Station, c.Node, err)
	}
	return nil
}
