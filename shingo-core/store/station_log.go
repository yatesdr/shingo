package store

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
	"shingocore/store/stationlog"
)

// Delegate file: Core's copy of each station's Edge log lives in
// store/stationlog/; each method here is a thin delegate whose twin carries the
// contract.

// ApplyLogPage applies one log page (stationlog.ApplyPage).
func (db *DB) ApplyLogPage(p stationlog.Page, beforeCommit func(*sql.Tx) error) (stationlog.Result, error) {
	return stationlog.ApplyPage(db.DB, p, beforeCommit)
}

// PurgeOldStationLog is the station log's retention (stationlog.PurgeOld).
func (db *DB) PurgeOldStationLog(keepDays int, now time.Time) (int64, error) {
	return stationlog.PurgeOld(db.DB, keepDays, now)
}

// PurgeOldLogVerdicts is the retention of Core's verdicts and corrections
// (stationlog.PurgeOldVerdicts), run after PurgeOldStationLog.
func (db *DB) PurgeOldLogVerdicts(keepDays int, now time.Time) (int64, error) {
	return stationlog.PurgeOldVerdicts(db.DB, keepDays, now)
}

// DueLogCorrections is a station's corrections due to send
// (stationlog.DueCorrections).
func (db *DB) DueLogCorrections(station string) ([]stationlog.DueCorrection, error) {
	return stationlog.DueCorrections(db.DB, station)
}

// MarkLogCorrectionsSent marks a station's corrections sent, each as it was
// read (stationlog.MarkCorrectionsSent).
func (db *DB) MarkLogCorrectionsSent(station string, sent []stationlog.DueCorrection) error {
	return stationlog.MarkCorrectionsSent(db.DB, station, sent)
}

// SendLogCorrections sends a station's corrections due through send and marks
// them sent, in one transaction (stationlog.SendCorrections).
func (db *DB) SendLogCorrections(station string, send func(*sql.Tx, stationlog.DueCorrection) error) ([]stationlog.DueCorrection, error) {
	return stationlog.SendCorrections(db.DB, station, send)
}

// AnswerLogHeartbeat answers the log on a station's heartbeat
// (stationlog.AnswerHeartbeat).
func (db *DB) AnswerLogHeartbeat(station string, h protocol.LogHead) (stationlog.Answer, error) {
	return stationlog.AnswerHeartbeat(db.DB, station, h)
}

// OnOldStream reports whether station is on the old stream: Core has never
// held a live era for it (helpers.OldStreamSQL), whatever its last heartbeat
// carried. One statement.
func OnOldStream(q helpers.QueryRower, station string) (bool, error) {
	var old bool
	if err := q.QueryRow(`SELECT `+helpers.OldStreamSQL("$1::text"), station).Scan(&old); err != nil {
		return false, fmt.Errorf("read station %s's stream: %w", station, err)
	}
	return old, nil
}

// HoldsClosed reads a station's closed cart from Core's copy of its log
// (stationlog.HoldsClosed).
func HoldsClosed(q helpers.QueryRower, station, node string, nodeID, binID int64) (bool, error) {
	return stationlog.HoldsClosed(q, station, node, nodeID, binID)
}
