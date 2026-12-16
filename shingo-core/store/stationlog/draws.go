package stationlog

import (
	"fmt"

	"shingo/protocol"
)

// DrawsSQL is the relation of every stroke Core holds that moved a cart's
// count, each once: station_uid, era, id, payload_code, node_id, reason,
// parts (signed as the count moved), applied_at (when Core applied it, on
// Core's clock) and at (when it was made). The readers of strokes over a
// window read it and name their window and reasons in their own WHERE, which
// Postgres should take into each arm: sourcing's and /inventory's rates window
// on applied_at, as the drains beside them do; cycle time windows and orders
// on at, so the strokes of one page keep their own gaps and a page sent after
// an outage puts its strokes over the outage. Nothing writes here.
//   - Before a station's log: the draws history (protocol.LogEraDrawsHistory),
//     the deltas Core's deleted delta applier applied while the station was
//     on the old stream, made when Core applied them. A copy marked
//     before_log false should be a stroke the station's log also holds, and is read there, as CartRowsSQL sets its ledger row aside; a
//     delta an old binary sent from before the log, applied once Core held the
//     log, is read in neither.
//   - The log: each row Core's verdict places on a cart, as CartRowsSQL's log
//     arm reads it: the reason the stroke's side, the parts the verdict's
//     charge, the node the verdict's, applied when Core applied the page. A
//     draw is made at its reading's at (drawReadingSQL: the Edge's clock,
//     protocol.LogTimeLayout); a row no reading made (a capture, a hold
//     carried, a hold's charge) at its apply.
//
// PIN: TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip
// PIN: TestDraws_ALogStrokeIsMadeAtItsReading
// PIN: TestDraws_AReKeyedStrokeIsMadeAtItsOwnReading
func DrawsSQL() string {
	return fmt.Sprintf(`SELECT h.station_uid, h.era, h.id, COALESCE(h.body->>'part', '') AS payload_code,
       (h.body->>'node_id')::bigint AS node_id, COALESCE(h.body->>'reason', '') AS reason,
       (h.body->>'after')::integer - (h.body->>'before')::integer AS parts, h.applied_at, h.applied_at AS at
  FROM station_log h
 WHERE h.era = %[1]d AND h.kind = '%[2]s' AND h.body->'before_log' IS DISTINCT FROM 'false'::jsonb
UNION ALL
SELECT l.station_uid, l.era, l.id, l.payload_code, l.node_id, l.reason, l.parts, l.applied_at,
       COALESCE((SELECT NULLIF(r.body->>'at', '')::timestamptz
                   FROM station_log s JOIN station_log r
                     ON r.station_uid = s.station_uid AND r.era = s.era AND r.id = %[4]s
                  WHERE s.station_uid = l.station_uid AND s.era = l.era AND s.id = l.id AND s.kind = '%[2]s'),
                l.applied_at)
  FROM (%[3]s) l (bin_id, station_uid, era, id, op, source, before_uop, after_uop, parts, payload_code, actor,
       order_id, node_id, loader_id, metadata, reason, applied_at)`,
		protocol.LogEraDrawsHistory, protocol.LogKindDraw, cartLogRowsSQL(), drawReadingSQL("s"))
}

// drawReadingSQL is the id of the reading row that made draw (an alias of a
// station_log draw row), NULL for a draw whose body names none (a hold's
// charge): the nearest reading row before it in its era. Its body's id is not
// read: the Edge's Rekey moves rows with their bodies, so a moved draw names
// its reading's id from before the move. The Edge writes a reading's draws
// after it in one count transaction, under its count lock, with no reading
// between (shingo-edge engine/count_tx.go, appendReading and drawRow; its
// wrongPartRunSQL pairs them the same way). On the primary key, backward.
// PIN: TestDraws_AReKeyedStrokeIsMadeAtItsOwnReading
func drawReadingSQL(draw string) string {
	return `(SELECT r.id FROM station_log r
	          WHERE r.station_uid = ` + draw + `.station_uid AND r.era = ` + draw + `.era AND r.id < ` + draw + `.id
	            AND r.kind = '` + protocol.LogKindReading + `' AND COALESCE((` + draw + `.body->>'reading')::bigint, 0) <> 0
	          ORDER BY r.id DESC LIMIT 1)`
}
