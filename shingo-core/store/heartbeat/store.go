package heartbeat

// SQL shell for the production-heartbeat data layer: the reads of Core's copy
// of each station's log (ListEvents, StoredTicks). All analytical math is in
// heartbeat.go's pure functions.

import (
	"database/sql"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
	"shingocore/store/stationlog"
)

// logStamp is t as a reading's at (protocol.LogTimeLayout), at the
// microsecond a timestamptz holds, so a window's bound compares as the
// timestamp did.
func logStamp(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(protocol.LogTimeLayout)
}

// ListEvents returns a station's readings (cellID is its station_uid) with
// their at in [since, until], ascending, from Core's copy of its log: the
// readings history (each tick of a station on the old stream, and v202's 90
// days) before the station's log start, and its live eras' readings from it,
// the ticks that count (logTicks), on idx_station_log_reading_at. It backs
// the analytical queries and the run/stop strip.
// PIN: TestListEvents_ReadsTheCopyAsTheTicks
// PIN: TestListEvents_AnEdgeThatStartsShippingCountsEachTickOnce
func ListEvents(db *sql.DB, cellID string, since, until time.Time) ([]PartEvent, error) {
	return logTicks(db, `station_log s WHERE s.station_uid = $1 AND s.body->>'at' >= $2 AND s.body->>'at' <= $3`,
		cellID, logStamp(since), logStamp(until))
}

// StoredTicks returns the ticks that count (logTicks) among the rows ids of
// era that a page of station's log stored (stationlog.Result.Stored): the
// cells pages' live pulse for a log page, read as ListEvents reads them.
// PIN: TestHandleLogPage_AStoredTickPulsesTheCells
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func StoredTicks(db *sql.DB, station string, era int64, ids []int64) ([]PartEvent, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return logTicks(db, `unnest($3::bigint[]) k(id)
		 CROSS JOIN LATERAL (`+stationlog.ByKeySQL("station_log", "$1", "$2::bigint", "k.id")+`) s WHERE true`, station, era, ids)
}

// logTicks is the readings among the rows of Core's copy that from names (a
// FROM item s and its WHERE, with args), below where Core closed their era, if
// it did (stationlog.BelowCloseSQL), that are ticks
// (helpers.StationLogTickSQL), ascending by at. An event's ID and
// EdgeSnapshotID are its id in the copy.
func logTicks(db *sql.DB, from string, args ...any) ([]PartEvent, error) {
	rows, err := db.Query(
		`SELECT s.id, s.station_uid, (s.body->>'at')::timestamptz, s.id, (s.body->>'value')::bigint,
		        (s.body->>'delta')::bigint, COALESCE(s.body->>'anomaly', ''), (s.body->>'process')::bigint,
		        (s.body->>'style')::bigint
		 FROM `+from+` AND s.kind = '`+protocol.LogKindReading+`' AND `+stationlog.BelowCloseSQL("s")+`
		   AND `+helpers.StationLogTickSQL("s")+`
		 ORDER BY s.body->>'at', s.era, s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PartEvent
	for rows.Next() {
		var e PartEvent
		if err := rows.Scan(&e.ID, &e.StationUID, &e.RecordedAt, &e.EdgeSnapshotID,
			&e.CountValue, &e.Delta, &e.Anomaly, &e.ProcessID, &e.StyleID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
