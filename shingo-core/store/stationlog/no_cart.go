package stationlog

import (
	"fmt"
)

// no_cart.go: the parts a seat's station logged with no cart since Core's
// last cart word at the seat's node, for /inventory's Lines table (design
// M11, "left behind"). Read by stamp and log position, never by a clock.

// Seat names a station and the node of one of its seats.
type Seat struct {
	Station string
	Node    string
}

// NoCartSince is, for each seat's node, the parts of the draws its station
// logged there with no cart (the draw's cart none) since Core's last cart word
// at the node: draws whose told stamp is at or above the latest placement's
// stamp there (every draw with a told stamp when Core holds none at the node).
// A catch-up's parts are its verdict's, the rest of its lump (judgeOne). The
// parts a draw charged the cart that left (chargeGap) are not among them. A
// node whose latest placement set a cart down holds a cart and reads nothing.
// A draw with no told stamp is a seat no cart word ever reached, and is not
// read. Nodes with no such parts are absent. One statement.
// PIN: TestNoCart_TheDrawsSinceTheLastCartWord
// PIN: TestSplit_ABinReleasedEmptyWithNoNextBinLogsTheRestOnNoBin
func NoCartSince(q querier, seats []Seat) (map[string]int, error) {
	// The read starts above the station's applied row the latest placement
	// recorded for its side (from the log's start when that side names no such
	// row): a draw told that placement's stamp or a later one was drawn after
	// the station heard of it, so after every row Core held when it wrote it.
	// That bound is a log position, not a time.
	out := map[string]int{}
	if len(seats) == 0 {
		return out, nil
	}
	stations := make([]string, len(seats))
	nodes := make([]string, len(seats))
	for i, s := range seats {
		stations[i], nodes[i] = s.Station, s.Node
	}
	rows, err := q.Query(`WITH seat AS (
			SELECT DISTINCT s.station_uid, s.node, n.id AS node_id
			  FROM unnest($1::text[], $2::text[]) AS s(station_uid, node)
			  LEFT JOIN nodes n ON n.name = s.node),
		word AS (
			SELECT s.station_uid, s.node, COALESCE(w.seq, 0) AS seq,
			       CASE WHEN w.station_uid = s.station_uid THEN w.era ELSE 0 END AS lo_era,
			       CASE WHEN w.station_uid = s.station_uid THEN w.applied ELSE 0 END AS lo_id
			  FROM seat s
			  LEFT JOIN LATERAL (
			        SELECT p.seq, p.to_node_id IS NOT DISTINCT FROM s.node_id AS arrived,
			               CASE WHEN p.to_node_id = s.node_id THEN p.to_station_uid ELSE p.from_station_uid END AS station_uid,
			               COALESCE(CASE WHEN p.to_node_id = s.node_id THEN p.to_era ELSE p.from_era END, 0) AS era,
			               COALESCE(CASE WHEN p.to_node_id = s.node_id THEN p.to_applied ELSE p.from_applied END, 0) AS applied
			          FROM bin_placements p
			         WHERE p.to_node_id = s.node_id OR p.from_node_id = s.node_id
			         ORDER BY p.seq DESC LIMIT 1) w ON true
			 WHERE NOT COALESCE(w.arrived, false))
		SELECT w.node, COALESCE(sum(CASE WHEN v.cart IS NOT NULL THEN (d.body->'in'->>'parts')::bigint - abs(v.parts)
		                                 WHEN COALESCE(d.body->>'catch_up', '') <> '' THEN abs(v.parts)
		                                 ELSE (d.body->'in'->>'parts')::bigint END), 0)
		  FROM word w
		  JOIN station_log_verdicts v ON v.station_uid = w.station_uid AND (v.era, v.id) > (w.lo_era, w.lo_id)
		   AND v.kind = $3 AND v.node = w.node AND v.told >= w.seq
		  JOIN station_log d ON d.station_uid = v.station_uid AND d.era = v.era AND d.id = v.id
		 WHERE COALESCE((d.body->>'cart')::bigint, 0) = 0 AND `+CountsSQL("v")+`
		 GROUP BY w.node`, stations, nodes, KindDraw)
	if err != nil {
		return nil, fmt.Errorf("read the parts logged with no cart: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			node  string
			parts int
		)
		if err := rows.Scan(&node, &parts); err != nil {
			return nil, fmt.Errorf("read the parts logged with no cart: %w", err)
		}
		if parts != 0 {
			out[node] += parts
		}
	}
	return out, rows.Err()
}
