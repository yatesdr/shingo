package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// station_log.go: the Edge's log rows written outside a seat's write (the
// start), and what a catch-up's draws carry: the told stamp each seat had when
// its counter stopped (at a start, a read that failed, the point's hold). The
// seat rows are written by the seat's writers, in their transactions.

// writeStartRow writes this start's row, with a mark no other start has: the
// first row of the run, before the seats are derived and the poll starts. It
// keeps the seats' told stamps as the run starts (startTold), what the run's
// first catch-ups carry.
// PIN: TestStationLog_EveryStartWritesAStartRowWithAFreshMark
func (e *Engine) writeStartRow() {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		e.logFn("station log: no mark for the start row: %v", err)
		return
	}
	body := protocol.LogStartBody{Mark: hex.EncodeToString(b[:]), At: stationlog.Stamp(time.Now())}
	if _, err := stationlog.Append(e.db.DB, protocol.LogKindStart, body); err != nil {
		e.logFn("station log: start row: %v", err)
	}
	tolds, err := processes.ToldStamps(e.db.DB)
	if err != nil {
		e.logFn("station log: the seats' told stamps at the start: %v", err)
	}
	e.startTold = tolds
}

// countStopKey keys a counter tag's stop (stopTold).
func countStopKey(plcName, tagName string) string { return plcName + "\x00" + tagName }

// noteCountStop keeps the seats' told stamps as the counter tag (plcName,
// tagName) stops counting (a read or its count that failed, the point's hold),
// unless its stop is open: its catch-up's draws carry them (catchUpTolds). Not
// inside a count.
func (e *Engine) noteCountStop(plcName, tagName string) error {
	key := countStopKey(plcName, tagName)
	if _, open := e.stopTold.Load(key); open {
		return nil
	}
	tolds, err := processes.ToldStamps(e.db.DB)
	if err != nil {
		return fmt.Errorf("station log: the seats' told stamps as %s/%s stopped: %w", plcName, tagName, err)
	}
	e.stopTold.LoadOrStore(key, tolds)
	return nil
}

// endCountStop drops the told stamps kept for the counter tag (plcName,
// tagName): its stop ended at a counted read (countRead) or a
// seed (plcEmitter.EmitCounterSeeded), so a later stop keeps its own.
// PIN: TestCountedPoll_ASeedEndsTheStopsToldStamps
// PIN: TestCountedPoll_EveryCountedReadDropsItsStopsToldStamps
func (e *Engine) endCountStop(plcName, tagName string) {
	e.stopTold.Delete(countStopKey(plcName, tagName))
}

// catchUpTolds is the told stamps a catch-up for reason on (plcName, tagName)
// carries: the start's, or the stop's.
func (e *Engine) catchUpTolds(reason, plcName, tagName string) processes.SeatStamps {
	switch reason {
	case stationlog.CatchUpStart:
		return e.startTold
	case stationlog.CatchUpFailed, stationlog.CatchUpHeld:
		if v, ok := e.stopTold.Load(countStopKey(plcName, tagName)); ok {
			return v.(processes.SeatStamps)
		}
	}
	return nil
}
