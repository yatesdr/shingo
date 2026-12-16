package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v205 makes a seat correction one row per disagreement, sent once.
// station_log_corrections.seat_cart is the cart the station's seat held where
// Core holds cart (a seat correction; 0 on a count's), which the seat writer
// matches a later draw on (helpers.WriteSeatCorrectionTx); sent_at is when the
// sender marked the row sent (stationlog.MarkCorrectionsSent), NULL while it
// is due (stationlog.DueCorrections). Up reads seat_cart from the cause v203's
// writer gave each seat row, then keeps of each disagreement only the row of
// its last draw (v205CollapseSQL). Down drops the two columns and their
// indexes; the rows up collapsed stay collapsed.
// PIN: TestV205_UpCollapsesEachDisagreementToOneRow

// v205CollapseSQL deletes every seat correction but the last of its
// disagreement: rows at one seat (station, node, seat) in log order, a run of
// the same two carts with no draw standing at the seat (verdict row 3) and no
// person's count at the seat (a count row, or a bind by count, whose by is
// neither empty nor Core's lifecycle) between two of them. The rule as
// helpers.WriteSeatCorrectionTx spells it at this version, frozen here.
const v205CollapseSQL = `WITH seat AS (
	SELECT c.id, c.station_uid, c.node, c.seat, c.seat_cart, c.cart, c.as_of_era, c.as_of,
	       lag(c.seat_cart) OVER w AS prev_seat_cart, lag(c.cart) OVER w AS prev_cart,
	       lag(c.as_of_era) OVER w AS prev_era, lag(c.as_of) OVER w AS prev_as_of
	  FROM station_log_corrections c WHERE c.kind = 'seat'
	WINDOW w AS (PARTITION BY c.station_uid, c.node, c.seat ORDER BY c.as_of_era, c.as_of, c.id)),
opens AS (
	SELECT s.id, s.station_uid, s.node, s.seat, s.as_of_era, s.as_of,
	       CASE WHEN s.prev_cart IS NULL OR s.prev_seat_cart <> s.seat_cart OR s.prev_cart <> s.cart
	              OR EXISTS (SELECT 1 FROM station_log_verdicts v WHERE v.station_uid = s.station_uid
	                    AND (v.era, v.id) > (s.prev_era, s.prev_as_of) AND (v.era, v.id) < (s.as_of_era, s.as_of)
	                    AND v.m6_row = 3 AND v.node = s.node AND v.seat = COALESCE(s.seat, 0))
	              OR EXISTS (SELECT 1 FROM station_log g WHERE g.station_uid = s.station_uid
	                    AND (g.era, g.id) > (s.prev_era, s.prev_as_of) AND (g.era, g.id) < (s.as_of_era, s.as_of)
	                    AND (g.kind = 'count' OR (g.kind = 'bind' AND g.body->>'reason' = 'count'))
	                    AND g.body->'seat' = to_jsonb(s.seat) AND COALESCE(g.body->>'by', '') NOT IN ('', 'core'))
	            THEN 1 ELSE 0 END AS opens
	  FROM seat s),
spans AS (
	SELECT o.id, o.station_uid, o.node, o.seat, o.as_of_era, o.as_of,
	       sum(o.opens) OVER (PARTITION BY o.station_uid, o.node, o.seat ORDER BY o.as_of_era, o.as_of, o.id) AS span
	  FROM opens o),
ranked AS (
	SELECT s.id, row_number() OVER (PARTITION BY s.station_uid, s.node, s.seat, s.span
	                                ORDER BY s.as_of_era DESC, s.as_of DESC, s.id DESC) AS from_last
	  FROM spans s)
DELETE FROM station_log_corrections d USING ranked r WHERE d.id = r.id AND r.from_last > 1`

// v205Up is migration 205's apply function.
func v205Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE station_log_corrections ADD COLUMN IF NOT EXISTS seat_cart bigint NOT NULL DEFAULT 0`,
		`ALTER TABLE station_log_corrections ADD COLUMN IF NOT EXISTS sent_at timestamptz`,
		`COMMENT ON COLUMN station_log_corrections.seat_cart IS 'The cart the station''s seat held on a seat ` +
			`correction''s draws, where Core holds cart (v205); 0 for none, and on a count correction. A later ` +
			`draw at the seat with the same two carts, and no draw standing there or person''s count there since ` +
			`the row''s last row, moves this row instead of making one.'`,
		`COMMENT ON COLUMN station_log_corrections.sent_at IS 'When the sender marked the correction sent (v205); ` +
			`NULL while it is to be sent. Moving the row in place leaves it, so a correction is sent once.'`,
		`COMMENT ON COLUMN station_log_corrections.made_at IS 'When Core made the row or last moved it in place ` +
			`(v205): the age the 90-day purge reads, so an open disagreement is kept while its draws go on.'`,
		`COMMENT ON TABLE station_log_corrections IS 'Each correction Core built for a station''s seat (v203, ` +
			`v205): the cart at the seat (kind seat, 0 for none; one row per disagreement, its as_of the last ` +
			`draw''s row) or that cart''s count (kind count) as of the station''s row as_of, why, and its state: ` +
			`held (to be sent; sent_at once sent) or listed (never sent: the station has more than one live seat ` +
			`on the node).'`,
		`UPDATE station_log_corrections
			SET seat_cart = COALESCE(substring(cause from 'the seat held cart ([0-9]+) where')::bigint, 0)
			WHERE kind = 'seat' AND seat_cart = 0`,
		v205CollapseSQL,
		`CREATE INDEX IF NOT EXISTS idx_station_log_corrections_seat ON station_log_corrections
			(station_uid, node, seat, as_of_era, as_of) WHERE kind = 'seat'`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_corrections_due ON station_log_corrections (station_uid, id)
			WHERE sent_at IS NULL AND state = 'held'`,
	} {
		if err := migrationExec(tx, "v205", q); err != nil {
			return err
		}
	}
	return nil
}

// v205Verify is v205's post-condition: the two columns are there. Catalog
// reads only.
func v205Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "station_log_corrections", "seat_cart") &&
		schema.ColumnExists(q, "station_log_corrections", "sent_at")
}

// v205Down drops the two columns with their indexes and puts back v203's
// comment on the table.
func v205Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP INDEX IF EXISTS idx_station_log_corrections_due`,
		`DROP INDEX IF EXISTS idx_station_log_corrections_seat`,
		`ALTER TABLE station_log_corrections DROP COLUMN IF EXISTS sent_at`,
		`ALTER TABLE station_log_corrections DROP COLUMN IF EXISTS seat_cart`,
		`COMMENT ON COLUMN station_log_corrections.made_at IS NULL`,
		`COMMENT ON TABLE station_log_corrections IS 'Each correction Core built for a station''s seat (v203): the ` +
			`cart at the seat (kind seat, 0 for none) or that cart''s count (kind count) as of the station''s row ` +
			`as_of, why, and ` +
			`its state: held (built, not sent) or listed (never sent: the station has more than one live seat on ` +
			`the node).'`,
	} {
		if err := migrationExec(tx, "v205 down", q); err != nil {
			return err
		}
	}
	return nil
}
