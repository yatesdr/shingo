package store

// counter_snapshots.go: the *DB doors onto the counted reads (the station
// log's readings, store/stationlog).

import (
	"time"

	"shingoedge/store/stationlog"
)

// SumCounterDeltaSince sums the strokes the process counted with the PLC on
// catid read at or after sinceMs (unix ms): the log's point readings, the
// history included (stationlog.CountedSince).
func (db *DB) SumCounterDeltaSince(processID int64, catid string, sinceMs int64) (int64, error) {
	return stationlog.CountedSince(db.DB, processID, catid, time.UnixMilli(sinceMs))
}

// LastCountedAt is when the process's latest counted read was read, to the
// millisecond, zero when it has none: the log's point readings, the history
// included (stationlog.LastCounted).
func (db *DB) LastCountedAt(processID int64) (time.Time, error) {
	return stationlog.LastCounted(db.DB, processID)
}

// LatestWrongPartRun is the process's newest counted reads that drew the
// wrong part, on one part (stationlog.LatestWrongPartRun).
func (db *DB) LatestWrongPartRun(processID int64) (stationlog.WrongPartRun, error) {
	return stationlog.LatestWrongPartRun(db.DB, processID)
}
