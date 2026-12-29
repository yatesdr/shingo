package helpers

// The history eras of Core's copy of each station's log are in the shape v202
// copied the last 90 days in (store's v202ReadingsSQL, frozen there). Since
// the delta applier and the tick handler were deleted, Core writes no history
// row of its own: the readings history takes only a station's own pages, and
// the draws history nothing. Their rows are read (stationlog.DrawsSQL,
// heartbeat.ListEvents).

// OldStreamSQL is the predicate of a station, named by the SQL expression uid,
// on the old stream: Core has never held a live era for it (no
// station_log_applied row above era 0), whatever its last heartbeat carried.
// A log Edge's heartbeat names no log while it boots, so the beat's
// edge_registry.log_era is no test of the stream.
// PIN: TestLogHeartbeat_ABootBeatWithNoLogLeavesTheStationOnTheLog
func OldStreamSQL(uid string) string {
	return `NOT EXISTS (SELECT 1 FROM station_log_applied held_era WHERE held_era.station_uid = ` + uid + ` AND held_era.era > 0)`
}

// StationLogTickSQL is the predicate of a reading of Core's copy, named by
// alias, that is a tick as the old stream shipped one (the Edge's
// stationlog.HistoryShippable: a reporting point's read that moved the count
// under a style). A history era (below 0, protocol.IsLogHistoryEra) holds only such
// ticks. A live era's reading is one when it names a point, its delta is above
// 0 and its style is not 0: a station counter's read is not, nor a read that
// moved nothing.
// PIN: TestListEvents_ReadsTheCopyAsTheTicks
func StationLogTickSQL(alias string) string {
	return `(` + alias + `.era < 0 OR (COALESCE((` + alias + `.body->>'point')::bigint, 0) <> 0 AND (` + alias +
		`.body->>'delta')::bigint > 0 AND (` + alias + `.body->>'style')::bigint <> 0))`
}
