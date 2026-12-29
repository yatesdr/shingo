package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
	"shingocore/store/schema"
)

// v202 copies the last 90 days into the history eras of Core's copy of each
// station's log (protocol.IsLogHistoryEra, design M13): each cell_part_events
// row as a reading keyed by its snapshot id, each applied bin delta
// (bin_uop_ledger op bin_uop_delta) as a draw keyed by its ledger id, from
// before the log and standing; applied_at is the source's time, so the copy's
// purge (stationlog.PurgeOld) ages it out with its source. A reused snapshot
// id's earlier readings are kept too (v202EarlierReadingsSQL); a key Core
// holds is skipped, so a second run writes nothing. Then the copy's readers'
// indexes. One transaction, no statement timeout. Down drops the indexes and
// deletes both history eras whole: up's rows and what was written there since.
// PIN: TestV202_CopiesTheLastNinetyDaysOnceAndDownRemovesThem

// v202HistoryDays is how far back up copies: the copy's retention
// (stationLogRetentionDays in messaging), as it stood at this version.
const v202HistoryDays = 90

// v202ReadingBody is a cell_part_events row c as a reading's body: the live
// reading's keys.
const v202ReadingBody = `jsonb_strip_nulls(jsonb_build_object('process', c.process_id, 'style', c.style_id,
         'value', c.count_value, 'delta', c.delta, 'anomaly', NULLIF(c.anomaly, ''),
         'at', to_char(c.recorded_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US') || '000Z'))`

// v202ReadingsSQL is the readings history: one row per cell_part_events row
// of the last v202HistoryDays, keyed (station, LogEraReadingsHistory, old
// snapshot id), its body v202ReadingBody; of two rows with one id, the later
// (the earlier: v202EarlierReadingsSQL).
var v202ReadingsSQL = fmt.Sprintf(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
SELECT DISTINCT ON (c.station_uid, c.edge_snapshot_id) c.station_uid, %d, c.edge_snapshot_id, '%s',
       %s,
       c.recorded_at
  FROM cell_part_events c
 WHERE c.recorded_at >= now() - make_interval(days => %d)
 ORDER BY c.station_uid, c.edge_snapshot_id, c.recorded_at DESC
ON CONFLICT (station_uid, era, id) DO UPDATE SET body = EXCLUDED.body, applied_at = EXCLUDED.applied_at
 WHERE station_log.applied_at < EXCLUDED.applied_at`,
	protocol.LogEraReadingsHistory, protocol.LogKindReading, v202ReadingBody, v202HistoryDays)

// v202EarlierReadingsSQL is the rest of the readings history: each row of a
// reused snapshot id but its latest, as an Edge restored from an older backup
// leaves them. The release before kept every one (its key held the tick's
// time). Each is keyed at its cell_part_events id negated: a station's own
// history pages carry its snapshot ids (the Edge's v71), all above 0, so none
// meets it.
var v202EarlierReadingsSQL = fmt.Sprintf(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
SELECT c.station_uid, %d, -c.id, '%s', %s, c.recorded_at
  FROM (SELECT *, row_number() OVER (PARTITION BY station_uid, edge_snapshot_id ORDER BY recorded_at DESC) AS nth
          FROM cell_part_events WHERE recorded_at >= now() - make_interval(days => %d)) c
 WHERE c.nth > 1
ON CONFLICT (station_uid, era, id) DO NOTHING`,
	protocol.LogEraReadingsHistory, protocol.LogKindReading, v202ReadingBody, v202HistoryDays)

// v202DrawsSQL is the draws history: one row per applied bin delta of the
// last v202HistoryDays, keyed (station, LogEraDrawsHistory, ledger id), its
// body the cart, node, part, reason, count before and after, the units its
// next message healed, and the marks of a draw from before the log that
// stands.
var v202DrawsSQL = fmt.Sprintf(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
SELECT l.station_uid, %d, l.id, '%s',
       jsonb_strip_nulls(jsonb_build_object('before_log', true, 'verdict', 'stands', 'cart', l.bin_id,
         'node_id', l.node_id, 'part', l.payload_code, 'reason', COALESCE(NULLIF(l.reason, ''), l.metadata->>'reason', ''),
         'before', l.before_uop, 'after', l.after_uop,
         'healed', CASE WHEN jsonb_typeof(l.metadata->'healed') = 'number'
                        THEN NULLIF((l.metadata->>'healed')::numeric, 0) END)),
       l.applied_at
  FROM bin_uop_ledger l
 WHERE l.op = 'bin_uop_delta' AND l.station_uid <> ''
   AND l.applied_at >= now() - make_interval(days => %d)
 ORDER BY l.id
ON CONFLICT (station_uid, era, id) DO NOTHING`,
	protocol.LogEraDrawsHistory, protocol.LogKindDraw, v202HistoryDays)

// v202Indexes are the copy's readers' indexes: readings by station and time
// (the reading's at, protocol.LogTimeLayout, which sorts as text), draws by
// cart, and each station's start rows, whose first is its log start
// (stationlog.CountsSQL).
var v202Indexes = []struct{ name, def string }{
	{"idx_station_log_reading_at", fmt.Sprintf(`(station_uid, (body->>'at')) WHERE kind = '%s'`, protocol.LogKindReading)},
	{"idx_station_log_draw_cart", fmt.Sprintf(`((body->>'cart'), applied_at) WHERE kind = '%s'`, protocol.LogKindDraw)},
	{"idx_station_log_start", fmt.Sprintf(`(station_uid, era, id) WHERE kind = '%s'`, protocol.LogKindStart)},
}

// v202Up is migration 202's apply function. A re-run on a database past v211,
// which drops cell_part_events, copies no readings: the first run copied them.
func v202Up(tx *sql.Tx) error {
	steps := []string{`SET LOCAL statement_timeout = 0`}
	if schema.TableExists(tx, "cell_part_events") {
		steps = append(steps, v202ReadingsSQL, v202EarlierReadingsSQL)
	}
	steps = append(steps, v202DrawsSQL)
	for _, ix := range v202Indexes {
		steps = append(steps, `CREATE INDEX IF NOT EXISTS `+ix.name+` ON station_log `+ix.def)
	}
	for _, q := range steps {
		if err := migrationExec(tx, "v202", q); err != nil {
			return err
		}
	}
	return nil
}

// v202Verify is v202's post-condition: the readers' indexes are there.
// Catalog reads only.
func v202Verify(q schema.Querier) bool {
	there := true
	for _, ix := range v202Indexes {
		there = there && schema.IndexExists(q, ix.name)
	}
	return there
}

// v202Down drops the indexes and deletes the history eras' rows, set aside
// ones included.
func v202Down(tx *sql.Tx) error {
	steps := []string{`SET LOCAL statement_timeout = 0`}
	for _, ix := range v202Indexes {
		steps = append(steps, `DROP INDEX IF EXISTS `+ix.name)
	}
	eras := fmt.Sprintf(`era IN (%d, %d)`, protocol.LogEraReadingsHistory, protocol.LogEraDrawsHistory)
	steps = append(steps, `DELETE FROM station_log WHERE `+eras, `DELETE FROM station_log_exceptions WHERE `+eras)
	for _, q := range steps {
		if err := migrationExec(tx, "v202 down", q); err != nil {
			return err
		}
	}
	return nil
}
