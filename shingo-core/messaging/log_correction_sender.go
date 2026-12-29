package messaging

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// log_correction_sender.go: the sender of the corrections Core keeps for a
// station's seats (design M8) as it judges the station's log: each due one is
// a log.correction on Core's outbox, written in the transaction that marks it
// sent.

// LogCorrectionSender sends a station's corrections due to it, on Core's
// outbox as announce addresses a Core→Edge message.
type LogCorrectionSender struct {
	db       *store.DB
	announce service.EpochAnnounce
}

// NewLogCorrectionSender is the sender over db, its outbox rows addressed by
// announce (Core's dispatch topic and station id).
func NewLogCorrectionSender(db *store.DB, announce service.EpochAnnounce) *LogCorrectionSender {
	return &LogCorrectionSender{db: db, announce: announce}
}

// Send sends station's corrections due to the station, one log.correction
// outbox row each, marked sent in the same transaction as each was read
// (store.DB.SendLogCorrections): never a listed one, nor one at or above an
// era close; one moved in place meanwhile is due again. It returns how many
// it sent. An announce with no topic sends none and is an error.
// PIN: TestLogCorrectionSender_SendsEachDueCorrectionOnce
func (s *LogCorrectionSender) Send(station string) (int, error) {
	if !s.announce.Wired() {
		return 0, errors.New("log corrections: the sender has no dispatch topic")
	}
	sent, err := s.db.SendLogCorrections(station, func(tx *sql.Tx, c stationlog.DueCorrection) error {
		return s.announce.SendTo(tx, protocol.SubjectLogCorrection, station, wireCorrection(c))
	})
	if err != nil {
		return 0, fmt.Errorf("log corrections: send station %s's: %w", station, err)
	}
	return len(sent), nil
}

// wireCorrection is c as log.correction carries it.
func wireCorrection(c stationlog.DueCorrection) protocol.LogCorrection {
	return protocol.LogCorrection{ID: c.ID, Kind: c.Kind, Seat: c.Seat, Node: c.Node, Cart: c.Cart,
		SeatCart: c.SeatCart, Count: c.Count, AsOfEra: c.AsOfEra, AsOf: c.AsOf}
}
