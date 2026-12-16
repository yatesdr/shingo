package stationlog

import (
	"fmt"

	"shingo/protocol"
)

// cart_rows.go: what happened to each cart, read once. A cart's history is in
// Core's ledger (bin_uop_ledger: every action on it, and every stroke Core
// applied from a station's delta stream) and in Core's copy of each station's
// log, whose verdicts place the log's strokes on carts. While a station both
// ships its log and sends deltas, its stroke is in both, so a reader of a
// cart's rows should read them through CartRowsSQL. The per-bin timeline
// (audit.ListBinUOPByBin, a page of it: CartPageSQL) and cmd/soakstat do.

// StrokeOp is the op every stroke row of CartRowsSQL carries, whichever source
// it is read from: the ledger's op of an applied bin delta
// (audit.OpBinUOPDelta; audit imports this package).
// PIN: TestCartRows_EachStrokeIsReadFromOneSource
const StrokeOp = "bin_uop_delta"

// LedgerEra is the era CartRowsSQL gives a row read from the ledger, its id
// the ledger's. It is below every live era (counted up from 1), so at one
// instant the ledger's rows come first, in the ledger's own id order.
// PIN: TestCartRows_EachStrokeIsReadFromOneSource
const LedgerEra int64 = 0

// LogSource is the source column of a stroke row CartRowsSQL reads from a
// station's log.
const LogSource = "station_log"

// CartRowsSQL is the relation of every cart's rows, each once: bin_id,
// station_uid, era, id, op, source, before_uop, after_uop, parts,
// payload_code, actor, order_id, node_id, loader_id, metadata, reason and
// applied_at. A reader names its carts and window in its own WHERE, which
// Postgres should take into each arm, and orders by applied_at, era, id (at
// one instant the ledger's rows, then the log's, as K10 ordered them). A
// stroke is read from the log once Core holds its station's log, and from the
// ledger before; K12's flip stops the ledger's strokes for such a station, so
// the relation holds the same rows after it. Nothing writes a ledger row here.
//   - The ledger's rows, era LedgerEra: every row but a stroke Core applied
//     while it held a live era for the station, which is a stroke the log
//     also holds. That is a StrokeOp row whose copy in the draws history
//     (protocol.LogEraDrawsHistory, keyed by the ledger id) is marked
//     before_log false (helpers.OldStreamSQL at the apply, D15). A stroke with
//     no copy predates the copy and is read here. So the strokes read from the
//     ledger are the before-the-log history; no other row of the copy's two
//     history eras is a cart's. Only a station off the old stream now can
//     hold such a copy (its applied era should never return to 0), so the
//     copies are looked up for those stations alone: at a plant with none
//     the rule should cost next to nothing.
//   - The log's rows: each row Core's verdict places on a cart (stands or
//     charged_to, parts not 0) that counts (CountsSQL), as the fold reads
//     them (Fold); Core judges only a live era's rows. op StrokeOp, source
//     LogSource; parts the verdict's (signed as the count moves); reason the
//     stroke's side (consume_tick or produce_tick by the draw's role;
//     capture_reduction for a capture; produce_tick for a hold carried onto
//     a cart); the count after it the seat's as the row left it, where the
//     seat's cart is the verdict's, and before it that less parts; NULL both
//     where the verdict placed the row on another cart (row 5, or a
//     catch-up's one arrival at row 2). node_id is the verdict's node.
//
// PIN: TestCartRows_EachStrokeIsReadFromOneSource
// PIN: TestCartRows_TheSameRowsBeforeAndAfterTheFlip (cmd/soakstat: the timeline and soakstat)
func CartRowsSQL() string {
	return cartLedgerRowsSQL() + "\nUNION ALL\n" + cartLogRowsSQL()
}

// CartPageSQL is a page of one cart's rows of CartRowsSQL, selecting cols: cart
// $1's rows newest first (applied_at, era, id, descending), $2 of them after
// the first $3. Each arm is ordered and cut at $2 + $3 rows before the two are
// merged, so the read stops at the page: the ledger's rows by its (bin_id,
// applied_at, id) index (its era is LedgerEra throughout), the log's by its
// verdicts' (cart, decided_at, era, id) index. A verdict is decided in the
// transaction that stores its row (judgeRows), so its decided_at is its row's
// applied_at and the log's cut keeps the page's rows.
// PIN: TestCartRows_ATimelinePageIsASliceOfTheWholeTimeline
func CartPageSQL(cols string) string {
	return `SELECT ` + cols + ` FROM (
	(SELECT * FROM (` + cartLedgerRowsSQL() + `) l WHERE l.bin_id = $1
	  ORDER BY l.applied_at DESC, l.id DESC LIMIT $2::bigint + $3::bigint)
	UNION ALL
	(` + cartLogRowsSQL() + ` AND v.cart = $1
	  ORDER BY v.decided_at DESC, v.era DESC, v.id DESC LIMIT $2::bigint + $3::bigint)) r
 ORDER BY applied_at DESC, era DESC, id DESC LIMIT $2 OFFSET $3`
}

// cartLedgerRowsSQL is CartRowsSQL's ledger arm.
func cartLedgerRowsSQL() string {
	return fmt.Sprintf(`SELECT l.bin_id, l.station_uid, %[1]d::bigint AS era, l.id, l.op, l.source, l.before_uop,
       l.after_uop, l.after_uop - l.before_uop AS parts, l.payload_code, l.actor, l.order_id, l.node_id, l.loader_id,
       COALESCE(l.metadata, l.detail) AS metadata, l.reason, l.applied_at
  FROM bin_uop_ledger l
 WHERE NOT EXISTS (SELECT 1 FROM station_log_applied a
          JOIN station_log hist ON hist.station_uid = a.station_uid AND hist.era = %[3]d
        WHERE a.era > 0 AND a.station_uid = l.station_uid AND l.op = '%[2]s' AND hist.id = l.id
          AND hist.body->'before_log' = 'false'::jsonb)`,
		LedgerEra, StrokeOp, protocol.LogEraDrawsHistory)
}

// cartLogRowsSQL is CartRowsSQL's log arm.
func cartLogRowsSQL() string {
	return fmt.Sprintf(`SELECT v.cart, v.station_uid, v.era, v.id, '%[1]s'::text, '%[2]s'::text, (%[3]s) - v.parts, %[3]s,
       v.parts, COALESCE(s.body->'in'->>'part', s.body->>'part', '')::text, ''::text, NULL::bigint, n.id, NULL::bigint,
       jsonb_build_object('reason', %[4]s, 'delta', v.parts, 'kind', v.kind, 'verdict', v.verdict, 'm6_row', v.m6_row,
         'seat', v.seat, 'node', v.node), %[4]s, s.applied_at
  FROM station_log_verdicts v
  JOIN station_log s ON s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id
  LEFT JOIN nodes n ON n.name = v.node
 WHERE v.cart IS NOT NULL AND v.verdict IN ('%[5]s', '%[6]s') AND v.parts <> 0 AND %[7]s`,
		StrokeOp, LogSource, logRowAfterSQL, logRowReasonSQL, VerdictStands, VerdictChargedTo, CountsSQL("v"))
}

// logRowAfterSQL is the count a log row (verdict v, row s) left its cart at:
// the seat's count after the row, where the seat's cart after it is the
// verdict's and the count a number; else NULL.
const logRowAfterSQL = `CASE WHEN s.body->'after'->>'cart' = v.cart::text
  AND jsonb_typeof(s.body->'after'->'count') = 'number' THEN (s.body->'after'->>'count')::integer END`

// logRowReasonSQL is a log row's reason as the delta stream named its side:
// a capture takes parts off its cart, a hold carried onto a cart was made
// there, and a draw is its role's.
var logRowReasonSQL = fmt.Sprintf(`(CASE v.kind WHEN '%s' THEN '%s' WHEN '%s' THEN '%s'
	ELSE CASE WHEN s.body->'in'->>'role' = '%s' THEN '%s' ELSE '%s' END END)::text`,
	KindCapture, protocol.ReasonCaptureReduction, KindHoldCarried, protocol.ReasonProduceTick,
	protocol.ClaimRoleConsume, protocol.ReasonConsumeTick, protocol.ReasonProduceTick)
