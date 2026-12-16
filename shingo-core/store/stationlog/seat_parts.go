package stationlog

import (
	"fmt"
	"strconv"

	"shingocore/store/internal/helpers"
)

// seat_parts.go: the parts drawn at a seat on a cart Core did not hold there,
// by the cart Core did, for /inventory's doubt line (SeatParts).

// rowSeatCorrected is the table's row (m6_row) of a draw on a cart Core does
// not hold at the node, with no placement unordered (whoseParts' row 4): its
// verdict keeps Core's cart there in correct_to.
const rowSeatCorrected = 4

// seatPair is the two carts a seat correction names at node: the station's
// seat held seatCart where Core held cart.
type seatPair struct {
	station, node  string
	seatCart, cart int64
}

// SeatParts is the parts of the flagged draws at row rowSeatCorrected, by the
// cart Core held at the node, each after that cart's latest declaration by
// the fold's test (precedes) at its own stay there (coreStaySQL): parts the
// station charged another cart (unplacedParts) that should have come off this
// one. It moves no count. A cart with none is absent; a seat where Core held
// no cart names none. PurgeOldVerdicts drops a draw at its age, counted or
// not. Three statements: the seat corrections, their carts' declarations, and
// the draws of those still open.
// PIN: TestDoubt_ASeatsPartsListOnTheBinCoreHoldsThere, TestDoubt_ASeatsPartsLeaveAtTheBinsNextCount
// PIN: TestDoubt_ASeatWhereCoreHeldNoBinListsNoParts
func SeatParts(q querier) (map[int64]int, error) {
	pairs, decls, err := openSeatPairs(q)
	if err != nil || len(pairs) == 0 {
		return nil, err
	}
	var (
		stations, nodes []string
		seatCarts, to   []int64
	)
	for _, p := range pairs {
		stations, nodes = append(stations, p.station), append(nodes, p.node)
		seatCarts, to = append(seatCarts, p.seatCart), append(to, p.cart)
	}
	// OFFSET 0 should keep the draws a probe per pair on the cart index: a
	// plain join leaves the planner free to hash the whole verdict table.
	rows, err := q.Query(`SELECT p.cart, v.station_uid, v.era, v.id, v.kind, `+coreStaySQL("p", "v.told")+`,
		       (SELECT s.body FROM station_log s WHERE s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id)
		  FROM unnest($1::text[], $2::text[], $3::bigint[], $4::bigint[]) AS p(station_uid, node, seat_cart, cart)
		 CROSS JOIN LATERAL (SELECT d.station_uid, d.era, d.id, d.kind, d.told FROM station_log_verdicts d
		        WHERE d.cart = p.seat_cart AND d.station_uid = p.station_uid AND d.node = p.node
		          AND d.correct_to = p.cart AND d.m6_row = `+strconv.Itoa(rowSeatCorrected)+` AND d.verdict = $5
		          AND `+CountsSQL("d")+` OFFSET 0) v`,
		stations, nodes, seatCarts, to, VerdictFlagged)
	if err != nil {
		return nil, fmt.Errorf("read the parts drawn where Core held another cart: %w", err)
	}
	defer rows.Close()
	parts := map[int64]int{}
	for rows.Next() {
		var (
			cart, era, id, stay int64
			station, kind       string
			body                []byte
		)
		if err := rows.Scan(&cart, &station, &era, &id, &kind, &stay, &body); err != nil {
			return nil, fmt.Errorf("read the parts drawn where Core held another cart: %w", err)
		}
		if from, declared := latestOf(decls[cart]); declared && !from.precedes(station, era, id, stay) {
			continue
		}
		if n := unplacedParts(kind, body); n != 0 {
			parts[cart] += n
		}
	}
	return parts, rows.Err()
}

// openSeatPairs is each pair of carts a seat correction names (none where
// either side is no cart) whose last draw is after Core's cart's latest
// declaration, once each, with those carts' declarations. A correction's
// draws are at or below its last, so one whose last is before that count
// holds none after it, and SeatParts reads no verdict for it. Two statements.
func openSeatPairs(q querier) ([]seatPair, map[int64][]Declaration, error) {
	rows, err := q.Query(`SELECT c.station_uid, c.node, c.seat_cart, c.cart, c.as_of_era, c.as_of, `+
		coreStaySQL("c", `(SELECT l.told FROM station_log_verdicts l WHERE l.station_uid = c.station_uid
			AND l.era = c.as_of_era AND l.id = c.as_of)`)+`
		  FROM station_log_corrections c
		 WHERE c.kind = $1 AND c.seat_cart <> 0 AND c.cart <> 0`, helpers.CorrectionSeat)
	if err != nil {
		return nil, nil, fmt.Errorf("read the seats' two carts: %w", err)
	}
	type last struct {
		seatPair
		era, id, stay int64
	}
	var (
		all   []last
		carts []int64
	)
	for rows.Next() {
		var l last
		if err := rows.Scan(&l.station, &l.node, &l.seatCart, &l.cart, &l.era, &l.id, &l.stay); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("read the seats' two carts: %w", err)
		}
		all, carts = append(all, l), append(carts, l.cart)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(all) == 0 {
		return nil, nil, err
	}
	decls, err := declarationsOf(q, carts)
	if err != nil {
		return nil, nil, err
	}
	var open []seatPair
	seen := map[seatPair]bool{}
	for _, l := range all {
		if from, declared := latestOf(decls[l.cart]); seen[l.seatPair] ||
			declared && !from.precedes(l.station, l.era, l.id, l.stay) {
			continue
		}
		seen[l.seatPair] = true
		open = append(open, l.seatPair)
	}
	return open, decls, nil
}

// coreStaySQL is the stamp the stay of Core's cart at a node began, for a draw
// told stamp told there: the cart's latest arrival at or below told, or its
// upgrade's row, as whoseParts reads the placements before a draw; told with
// none. row is the alias of a row with the cart and node. The verdict keeps
// none for this cart (stay_seq is the charged cart's).
// PIN: TestDoubt_ASeatsPartsListThroughAnUpgradePlacement, TestDoubt_ASeatsPartsLeaveAtTheBinsNextCount
func coreStaySQL(row, told string) string {
	return `COALESCE((SELECT max(a.seq) FROM bin_placements a JOIN nodes n ON n.id = a.to_node_id
		WHERE a.bin_id = ` + row + `.cart AND n.name = ` + row + `.node
		  AND (a.seq <= ` + told + ` OR a.source = '` + helpers.PlacedByUpgrade + `')), ` + told + `, 0)`
}
