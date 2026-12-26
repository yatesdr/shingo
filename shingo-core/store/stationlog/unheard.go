package stationlog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// unheard.go: a count made at Core while a station did not hear it. Core
// anchors such a count at the row it had applied (audit's appendDeclaration),
// so when the station's rows come, the strokes made before the count lie above
// it and would come off it again. As they come, the count moves to the last
// stroke its time puts before it (placeCounts), and its bin is folded from
// there (recountPlaced). Only inside a stretch the station's own link rows, or
// a start it had heard nothing since, say it did not hear Core: a count made
// with the link up stands where it was anchored, whatever the clocks say.
// PIN: TestUnheard_ACountAtCoreStandsWhereItsTimePutsIt
// PIN: TestUnheard_WithTheLinkUpNoClockMovesACount

// coreLinkKinds is the Core link kinds as SQL text, written as
// idx_station_log_core_link's predicate names them.
const coreLinkKinds = `('` + KindCoreHeard + `', '` + KindCoreNotHeard + `')`

// lateAfter is how old a page's newest reading is before the page is taken for
// one of a backlog, whose link rows may be on another page: how long the Edge
// waits for an ack before it says it does not hear Core (shingo-edge
// corecopy.FeedAsOfAfter). A station's clock slow by more costs its pages the
// one read unheardBefore makes, and moves nothing.
const lateAfter = 150 * time.Second

// unheardSince is when, on the station's own clock (protocol.LogTimeLayout),
// the stretch it did not hear Core in began, for a page that ends one, begins
// one or lies inside one; "" for any other. A page with a link row reads its
// first; a page with none and a late newest reading, a backlog's, reads the
// station's log below it (unheardBefore). No statement for a page of the
// ordinary day, else one.
func unheardSince(tx *sql.Tx, p Page, rows []Row) (string, error) {
	newest := ""
	for _, r := range rows {
		switch r.Kind {
		case KindCoreHeard, KindCoreNotHeard:
			var b struct {
				LastAck string `json:"last_ack"`
			}
			if json.Unmarshal(r.Body, &b) == nil && b.LastAck != "" {
				return b.LastAck, nil
			}
			return unheardBefore(tx, p.Station, p.Era, r.ID)
		case protocol.LogKindReading:
			var b struct {
				At string `json:"at"`
			}
			if json.Unmarshal(r.Body, &b) == nil {
				newest = b.At
			}
		}
	}
	if newest == "" || newest > clock.Now().UTC().Add(-lateAfter).Format(protocol.LogTimeLayout) {
		return "", nil
	}
	return unheardBefore(tx, p.Station, p.Era, p.First)
}

// unheardBefore is when the stretch station did not hear Core in, as it stood
// just before row id of era, began: the last answer its latest link row names
// where that row says not heard; else its first start since that row, a run
// that has heard nothing yet; "" where it heard Core. One statement.
func unheardBefore(tx *sql.Tx, station string, era, id int64) (string, error) {
	var since string
	err := tx.QueryRow(`SELECT COALESCE(CASE WHEN l.kind = '`+KindCoreNotHeard+`' THEN l.body->>'last_ack' ELSE (
			SELECT s.body->>'at' FROM station_log s WHERE s.station_uid = $1 AND s.era = $2
			   AND s.kind = '`+protocol.LogKindStart+`' AND s.id < $3 AND s.id > COALESCE(l.id, 0)
			 ORDER BY s.id LIMIT 1) END, '')
		  FROM (SELECT 1) one LEFT JOIN LATERAL (
			SELECT s.id, s.kind, s.body FROM station_log s WHERE s.station_uid = $1 AND s.era = $2
			   AND s.kind IN `+coreLinkKinds+` AND s.id < $3
			 ORDER BY s.id DESC LIMIT 1) l ON true`, station, era, id).Scan(&since)
	if err != nil {
		return "", fmt.Errorf("read since when station %s did not hear Core: %w", station, err)
	}
	return since, nil
}

// placedCount is a count placeCounts moved: its bin, and the node the bin has
// stood at since the count, "" where it has moved.
type placedCount struct {
	cart int64
	node string
}

// placeCounts moves each count a person made at Core for a bin of station's
// while the station did not hear it (since, unheardSince's), the bin's latest
// made at Core, to the last reading or draw among the station's rows through
// last that comes before the first row timed after the count, never back. The
// count's time is Core's (declared_at) read on the station's clock by the
// offset the station measured (edge_registry.clock_offset_ms,
// protocol.EdgeHeartbeat.ClockOffsetMS); a station with none moves nothing. A
// row with no time of its own that follows that draw stays later than the
// count. One statement, a read of each bin's latest such count; none for no
// stretch.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
// PIN: TestScenario_LastCount_AHeartbeatTriedAcrossTheReconnect (integration/scenarios)
// PIN: TestUnheard_AClockOffByMoreThanTheStrokesApartMisplacesThem
func placeCounts(tx *sql.Tx, station string, era, last int64, since string) ([]placedCount, error) {
	if since == "" {
		return nil, nil
	}
	rows, err := tx.Query(`WITH made AS (
			SELECT d.id, d.anchor, to_char((d.declared_at + e.clock_offset_ms * interval '1 millisecond') AT TIME ZONE 'UTC',
			       'YYYY-MM-DD"T"HH24:MI:SS.US"000Z"') AS at
			  FROM bins b CROSS JOIN LATERAL (SELECT * FROM bin_declarations o WHERE o.bin_id = b.id AND NOT o.edge
			         ORDER BY o.id DESC LIMIT 1) d
			  JOIN edge_registry e ON e.station_uid = d.station_uid
			 WHERE d.station_uid = $1 AND d.era = $2 AND d.anchor < $3 AND d.op = $5),
		placed AS (
			SELECT m.id, (SELECT max(s.id) FROM station_log s WHERE s.station_uid = $1 AND s.era = $2
			         AND s.id > m.anchor AND s.id < COALESCE(n.id, $3 + 1)
			         AND s.kind IN ('`+protocol.LogKindReading+`', '`+KindDraw+`')) AS anchor
			  FROM made m LEFT JOIN LATERAL (SELECT min(s.id) AS id FROM station_log s WHERE s.station_uid = $1
			         AND s.era = $2 AND s.id > m.anchor AND s.id <= $3 AND s.body->>'at' > m.at
			         AND s.kind IN ('`+protocol.LogKindReading+`', '`+protocol.LogKindStart+`', '`+KindCoreHeard+`', '`+
		KindCoreNotHeard+`')) n ON true
			 WHERE m.at > $4)
		UPDATE bin_declarations d SET anchor = p.anchor FROM placed p WHERE d.id = p.id AND p.anchor IS NOT NULL
		RETURNING d.bin_id, COALESCE((SELECT n.name FROM bins b JOIN nodes n ON n.id = b.node_id WHERE b.id = d.bin_id
			AND d.stamp = COALESCE((SELECT max(seq) FROM bin_placements WHERE bin_id = d.bin_id), 0)), '')`,
		station, era, last, since, opPersonsCount)
	if err != nil {
		return nil, fmt.Errorf("place the counts made at Core while station %s did not hear it: %w", station, err)
	}
	defer rows.Close()
	var out []placedCount
	for rows.Next() {
		var c placedCount
		if err := rows.Scan(&c.cart, &c.node); err != nil {
			return nil, fmt.Errorf("place station %s's counts: %w", station, err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// opPersonsCount is the op of a person's count of a bin (audit.OpCycleCount,
// which this package cannot import). A load, a clear or a RELEASE made at Core
// is not moved: one a station asked for is declared at Core when the ask
// arrives, which is no time of the station's strokes.
const opPersonsCount = "cycle_count"

// recountPlaced writes each placed count's bin at its count folded from where
// it now stands, and keeps the seat's count correction as of the page's last
// row (recountCarts), after the page's own rows are counted: the rows an
// earlier page counted above it before it moved are taken back. It returns each
// change it made to a bin's count. None for no count placed, else three
// statements, one more where a count changed, and recountCarts'.
func recountPlaced(tx *sql.Tx, station string, era, last int64, placed []placedCount) ([]Counted, error) {
	if len(placed) == 0 {
		return nil, nil
	}
	var (
		carts   []int64
		nodes   []string
		recount = map[int64]string{}
		counted []Counted
	)
	for _, c := range placed {
		carts = append(carts, c.cart)
		if c.node != "" {
			recount[c.cart], nodes = c.node, append(nodes, c.node)
		}
	}
	slices.Sort(carts)
	held, err := lockCarts(tx, carts)
	if err != nil {
		return nil, err
	}
	folds, err := FoldCarts(tx, carts)
	if err != nil {
		return nil, err
	}
	for _, cart := range carts {
		h, ok := held[cart]
		if n := int64(folds[cart].Count); ok && n != h.Count {
			counted = append(counted, Counted{Cart: cart, Payload: h.Payload, Parts: n - h.Count, Count: n, Era: era, ID: last})
			h.Count = n
			held[cart] = h
		}
	}
	if len(counted) > 0 {
		if err := writeCartCounts(tx, station, held, counted); err != nil {
			return nil, err
		}
	}
	return counted, recountCarts(tx, station, era, last, recount, &pageStates{tx: tx, station: station, nodes: nodes},
		"a count made at Core, placed by its time")
}
