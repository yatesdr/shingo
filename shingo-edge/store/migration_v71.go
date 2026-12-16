package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/migrate"
)

// Migration 71: the readings history. Each counter_snapshots row the Edge
// keeps (its 14 days) becomes a reading row in the readings history era
// (protocol.LogEraReadingsHistory) at its snapshot id, so the Edge's readers
// of counted reads can read the log alone. Applied by key: a second run
// writes nothing. station_log_history_sent holds where the history's stream
// starts (v71Up). And each reporting point's row carries the log key of its
// newest counted reading (v71Counted), where the readers of counted reads
// start. The down step deletes all three and nothing else (v71Down).
// PIN: TestV71_TheSnapshotsBecomeTheReadingsHistoryOnceAndGoWithTheDownStep
// PIN: TestV71_AnEdgeAlreadyWritingTheLogTakesOnlyTheSnapshotsBeforeIt
// PIN: TestV71_EachPointCarriesItsNewestCountedReadingAsTheLastCountWas

// v71HistoryKeep is how far back the history goes: the snapshots the Edge
// kept (14 days by recorded_at, the retention the release before ran).
const v71HistoryKeep = 14 * 24 * time.Hour

// v71HasTable reports whether station_log_history_sent is there.
func v71HasTable(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'station_log_history_sent'`).Scan(&n)
	return n > 0, err
}

// v71Up writes each row's body as the reading Engine.countRead writes beside
// its snapshot, to the millisecond; a row from before the stamp columns takes
// its point's process, style 0 and its recorded_at. It stops before the
// readings the log already holds (v71HistoryEnd). The stream starts above the
// newest history row, not at the old tick shipper's cursor, and walks down: a
// tick the old Edge published (a drain is not a consume) may never have
// reached Core, so logship.Shipper.shipHistory sends every row the old shipper
// would have sent, newest first (decision D24), and Core, which takes the
// history era by key, stores exactly the ones it lacks (R2). It is written
// only when there is a history: a born database holds none.
func v71Up(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS station_log_history_sent (
		id      INTEGER PRIMARY KEY CHECK (id = 1),
		through INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("create station_log_history_sent: %w", err)
	}
	end, err := v71HistoryEnd(tx)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-v71HistoryKeep).UTC().Format("2006-01-02 15:04:05")
	if _, err := tx.Exec(`INSERT OR IGNORE INTO station_log (era, id, kind, body)
		SELECT ?, cs.id, ?, json_remove(json_object(
			'process', COALESCE(cs.process_id, st.process_id, 0),
			'point', cs.reporting_point_id,
			'style', COALESCE(cs.style_id, 0),
			'catid', cs.catid,
			'value', cs.count_value,
			'delta', cs.delta,
			'anomaly', cs.anomaly,
			'at', strftime('%Y-%m-%dT%H:%M:%f', COALESCE(cs.recorded_ms / 1000.0, cs.recorded_at),
				CASE WHEN cs.recorded_ms IS NULL THEN '+0 seconds' ELSE 'unixepoch' END) || '000000Z'),
			CASE WHEN cs.catid = '' THEN '$.catid' ELSE '$.none' END,
			CASE WHEN cs.anomaly IS NULL THEN '$.anomaly' ELSE '$.none' END)
		  FROM counter_snapshots cs
		  LEFT JOIN reporting_points rp ON rp.id = cs.reporting_point_id
		  LEFT JOIN styles st ON st.id = rp.style_id
		 WHERE cs.recorded_at >= ? AND cs.id <= ?
		 ORDER BY cs.id`, protocol.LogEraReadingsHistory, protocol.LogKindReading, cutoff, end); err != nil {
		return fmt.Errorf("copy counter_snapshots into the readings history: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO station_log_history_sent (id, through)
		SELECT 1, MAX(id) + 1 FROM station_log WHERE era = ? HAVING COUNT(*) > 0`, protocol.LogEraReadingsHistory); err != nil {
		return fmt.Errorf("start the readings history's stream: %w", err)
	}
	return v71Counted(tx)
}

// v71HasCounted reports whether reporting_points has last_counted_era and
// last_counted_id.
func v71HasCounted(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('reporting_points')
		WHERE name IN ('last_counted_era', 'last_counted_id')`).Scan(&n)
	return n == 2, err
}

// v71Counted adds reporting_points.last_counted_era and last_counted_id, the
// log key of the point's newest counted reading (a delta above zero) since its
// last re-point or move to another process, NULL for none: the counted poll
// sets them (counters.UpdateReportingPointCounted), a re-point or a move clears
// them (counters.UpdateReportingPoint, processes.UpdateStyle), a re-key moves
// them (stationlog.Rekey), and stationlog.LastCounted and LatestWrongPartRun
// start from them. Once, with the columns, in one pass over the log's readings,
// the history included: each point starts at its newest counted reading read
// for its process now.
// PIN: TestV71_EachPointCarriesItsNewestCountedReadingAsTheLastCountWas
func v71Counted(tx *sql.Tx) error {
	has, err := v71HasCounted(tx)
	if err != nil || has {
		return err
	}
	for _, col := range []string{"last_counted_era", "last_counted_id"} {
		if _, err := tx.Exec(`ALTER TABLE reporting_points ADD COLUMN ` + col + ` INTEGER`); err != nil {
			return fmt.Errorf("add reporting_points.%s: %w", col, err)
		}
	}
	if _, err := tx.Exec(`WITH counted AS (
			SELECT json_extract(body, '$.point') AS point, json_extract(body, '$.process') AS process, era, id,
			       row_number() OVER (PARTITION BY json_extract(body, '$.point'), json_extract(body, '$.process')
			                          ORDER BY era DESC, id DESC) AS n
			  FROM station_log
			 WHERE kind = ? AND json_extract(body, '$.point') IS NOT NULL AND json_extract(body, '$.delta') > 0)
		UPDATE reporting_points SET last_counted_era = c.era, last_counted_id = c.id
		  FROM counted c JOIN styles st ON st.process_id = c.process
		 WHERE c.n = 1 AND c.point = reporting_points.id AND st.id = reporting_points.style_id`,
		protocol.LogKindReading); err != nil {
		return fmt.Errorf("start each reporting point at its newest counted reading: %w", err)
	}
	return nil
}

// v71HistoryEnd is the highest snapshot id the history takes. On an Edge whose
// log holds no reading of a reporting point (every Edge upgraded from a release
// before the log), every snapshot. On one already writing the log, the
// snapshots before the one its oldest point reading was written with: the
// poll writes the two in one transaction, with the reading's time the
// snapshot's to the nanosecond, so the snapshots from that one on are the
// log's own readings and the history does not repeat them. Where no snapshot
// matches (it was purged), the snapshots read before that reading's time.
func v71HistoryEnd(tx *sql.Tx) (int64, error) {
	var point, value int64
	var at string
	err := tx.QueryRow(`SELECT json_extract(body, '$.point'), json_extract(body, '$.value'), json_extract(body, '$.at')
		FROM station_log WHERE era > 0 AND kind = ? AND json_extract(body, '$.point') IS NOT NULL
		ORDER BY era, id LIMIT 1`, protocol.LogKindReading).Scan(&point, &value, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return 1<<63 - 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("the log's oldest reading: %w", err)
	}
	t, err := time.Parse(protocol.LogTimeLayout, at)
	if err != nil {
		return 0, fmt.Errorf("the log's oldest reading's time %q: %w", at, err)
	}
	var first sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(id) FROM counter_snapshots WHERE reporting_point_id = ? AND count_value = ? AND recorded_ms = ?`,
		point, value, t.UnixMilli()).Scan(&first); err != nil {
		return 0, fmt.Errorf("the snapshot of the log's oldest reading: %w", err)
	}
	if first.Valid {
		return first.Int64 - 1, nil
	}
	var before sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(id) FROM counter_snapshots WHERE recorded_ms < ?`, t.UnixMilli()).Scan(&before); err != nil {
		return 0, fmt.Errorf("the snapshots before the log's oldest reading: %w", err)
	}
	return before.Int64, nil
}

// v71Verify holds while station_log_history_sent and reporting_points'
// last_counted_era and last_counted_id are there. A history era that has aged
// out is not drift, so the rows are not what it reads. A file that ran v71
// before the columns came runs it again, which adds them (v71Counted) and
// writes no history row twice.
func v71Verify(q migrate.Querier) bool {
	has, err := v71HasTable(q)
	if err != nil || !has {
		return false
	}
	has, err = v71HasCounted(q)
	return err == nil && has
}

// v71Down deletes the readings history era's rows and station_log_history_sent,
// and drops reporting_points' last_counted_era and last_counted_id: nothing but
// v71Up writes the first two, the release before reads none of them, and it
// would take a history row for its log's head (stationlog.Head read every era
// before it read the live eras only).
func v71Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`DELETE FROM station_log WHERE era = ?`, protocol.LogEraReadingsHistory); err != nil {
		return fmt.Errorf("delete the readings history: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS station_log_history_sent`); err != nil {
		return fmt.Errorf("drop station_log_history_sent: %w", err)
	}
	for _, col := range []string{"last_counted_era", "last_counted_id"} {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('reporting_points') WHERE name = ?`, col).Scan(&n); err != nil {
			return fmt.Errorf("find reporting_points.%s: %w", col, err)
		}
		if n == 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE reporting_points DROP COLUMN ` + col); err != nil {
			return fmt.Errorf("drop reporting_points.%s: %w", col, err)
		}
	}
	return nil
}
