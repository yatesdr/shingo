package engine

import (
	"shingo/protocol"
	"shingoedge/logship"
)

// station_log_ship.go: the station log's shipper as the engine holds it.
// main.go builds and starts it (cmd/shingoedge) and hands it here; with none
// set, the heartbeat names no log and /status shows no shipper.

// SetStationLogShipper hands the engine the station log's shipper: each
// ack's log answer goes to it (OnCoreAck), and the heartbeat names the log
// through it (StationLogBeat). The shipper lists the acts that wait off the ask
// book.
func (e *Engine) SetStationLogShipper(s *logship.Shipper) {
	s.SetActs(&e.asks)
	e.logShipper.Store(s)
}

// StationLogBeat calls use with the log as the heartbeat names it, holding
// the log's pages until use returns (logship.Shipper.Beat); with no shipper,
// with nil.
func (e *Engine) StationLogBeat(use func(*protocol.LogHead) error) error {
	if sh := e.logShipper.Load(); sh != nil {
		return sh.Beat(use)
	}
	return use(nil)
}

// StationLogStatus is the shipper's state for /status; ok is false with no
// shipper.
func (e *Engine) StationLogStatus() (st logship.Status, ok bool) {
	if sh := e.logShipper.Load(); sh != nil {
		return sh.Status(), true
	}
	return logship.Status{}, false
}
