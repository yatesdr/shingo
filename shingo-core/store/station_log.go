package store

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/stationlog"
)

// Delegate file: Core's copy of each station's Edge log lives in
// store/stationlog/; each method here is a thin delegate whose twin carries the
// contract.

// logPageKey is a station's log in one era.
type logPageKey struct {
	station string
	era     int64
}

// ApplyLogPage applies one log page (stationlog.ApplyPage), and keeps why and
// since when a page does not apply until one of its era does (LogPageFault).
// PIN: TestCoreHealth_TheStripNamesAStationWhoseLogWaits
func (db *DB) ApplyLogPage(p stationlog.Page, beforeCommit func(*sql.Tx) error) (stationlog.Result, error) {
	res, err := stationlog.ApplyPage(db.DB, p, beforeCommit)
	switch key := (logPageKey{p.Station, p.Era}); {
	case err != nil:
		f := domain.LogPageFault{Since: clock.Now(), Reason: err.Error()}
		if was, failing := db.LogPageFault(p.Station, p.Era); failing {
			f.Since = was.Since
		}
		db.logPageFaults.Store(key, f)
	case res.Outcome == stationlog.Stored:
		db.logPageFaults.Delete(key)
	}
	return res, err
}

// LogPageFault is why Core cannot apply the next page of station's log in era
// (ApplyLogPage); false when it has not failed since the last that applied.
func (db *DB) LogPageFault(station string, era int64) (domain.LogPageFault, bool) {
	f, failing := db.logPageFaults.Load(logPageKey{station, era})
	if !failing {
		return domain.LogPageFault{}, false
	}
	return f.(domain.LogPageFault), true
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

// TakeActs takes a station's list of the acts that wait (stationlog.TakeActs).
func (db *DB) TakeActs(station string, l protocol.LogActs, every time.Duration) (passed, again []string, err error) {
	return stationlog.TakeActs(db.DB, station, l, every)
}

// NextAct takes a station's next act to run (stationlog.NextAct).
func (db *DB) NextAct(station string, now time.Time, every time.Duration) (*stationlog.OpenAct, error) {
	return stationlog.NextAct(db.DB, station, now, every)
}

// ReadAct is a station's act as Core holds it (stationlog.ReadAct).
func (db *DB) ReadAct(station, act string) (stationlog.ActRow, bool, error) {
	return stationlog.ReadAct(db.DB, station, act)
}

// GiveBackActTry takes back a try of a station's act (stationlog.GiveBackActTry).
func (db *DB) GiveBackActTry(station, act string, tries int) error {
	return stationlog.GiveBackActTry(db.DB, station, act, tries)
}

// HoldsTrip is the press that holds the trip out of bin (stationlog.HoldsTrip).
func (db *DB) HoldsTrip(bin int64, up time.Duration) (*stationlog.TripHold, error) {
	return stationlog.HoldsTrip(db.DB, bin, up)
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
