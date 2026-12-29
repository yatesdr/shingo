package plc

import "shingoedge/store/stationlog"

// catch_up.go: which counted reads are catch-ups (stationlog.Reading.CatchUp).
// A counter's strokes stop being counted as they happen at a start, at a read
// that failed (a lost transport among them: warlinkLost) or whose count did
// (pollCounter), and while its point is held (SetPointHold). The first read after the stop, moved or not, is
// counted as a catch-up and ends it. A jump with no stop open is no catch-up:
// the PLC is the truth, and it counts like any read. A seed (a counter's first
// read) ends a stop with no catch-up, the engine's told stamps for it with it
// (EmitCounterSeeded). The stops are keyed by the counter's tag; the first
// reason a stop is opened with stays.

// lookedAt opens a start stop on key the first time this run reads it.
func (m *Manager) lookedAt(key counterKey) {
	if _, seen := m.looked.LoadOrStore(key, struct{}{}); !seen {
		m.stops.LoadOrStore(key, stationlog.CatchUpStart)
	}
}

// stopCounting opens a stop on key for reason, unless one is open.
func (m *Manager) stopCounting(key counterKey, reason string) {
	m.stops.LoadOrStore(key, reason)
}

// catchUp is why a read counted on key now is a catch-up: its open stop's
// reason, "" for none.
// PIN: TestCountedPoll_ACatchUpCarriesTheToldStampBeforeTheStop (shingo-edge engine)
func (m *Manager) catchUp(key counterKey) string {
	if v, ok := m.stops.Load(key); ok {
		return v.(string)
	}
	return ""
}

// counted ends key's stop: a read was counted, or a seed started counting.
func (m *Manager) counted(key counterKey) { m.stops.Delete(key) }
