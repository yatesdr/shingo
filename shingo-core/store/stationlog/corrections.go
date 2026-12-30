package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"shingocore/store/internal/helpers"
)

// corrections.go: the send half of the corrections Core keeps for a station's
// seats (helpers.WriteCorrectionTx, helpers.WriteSeatCorrectionTx): which are
// due to send, the mark that one was sent, and the send that does both.

// DueCorrection is a correction due to send: its id and what it says, as
// helpers.Correction names it (Seat 0 for one Core does not know; Count nil on
// a seat correction), with SeatCart, the cart the seat held on a seat
// correction's draws (0 for none, and on a count correction). The mark
// (MarkCorrectionsSent) takes it as read.
type DueCorrection struct {
	ID       int64
	Seat     int64
	Node     string
	Kind     string
	Cart     int64
	SeatCart int64
	Count    *int
	AsOfEra  int64
	AsOf     int64
}

// DueCorrections is station's corrections due to send, in the order Core made
// them: each held (a listed one is not), not marked sent, and anchored below
// where Core closed the row's era, if it closed it (BelowCloseSQL): one at or
// above the close is never sent, as the Edge's file no longer holds its row.
// A seat correction moved in place after it was marked sent is not due again.
// One statement.
// PIN: TestCorrection_ACorrectionIsDueOnce, TestCorrection_TheDueReadSkipsListedSentAndClosedEraRows
func DueCorrections(q querier, station string) ([]DueCorrection, error) {
	rows, err := q.Query(`SELECT r.correction, COALESCE(r.seat, 0), r.node, r.kind, r.cart, r.seat_cart, r.count,
		       r.era, r.id
		  FROM (SELECT c.id AS correction, c.station_uid, c.seat, c.node, c.kind, c.cart, c.seat_cart, c.count,
		               c.as_of_era AS era, c.as_of AS id
		          FROM station_log_corrections c
		         WHERE c.station_uid = $1 AND c.state = $2 AND c.sent_at IS NULL) r
		 WHERE `+BelowCloseSQL("r")+`
		 ORDER BY r.correction`, station, helpers.CorrectionHeld)
	if err != nil {
		return nil, fmt.Errorf("read station %s's corrections due: %w", station, err)
	}
	defer rows.Close()
	var out []DueCorrection
	for rows.Next() {
		var c DueCorrection
		if err := rows.Scan(&c.ID, &c.Seat, &c.Node, &c.Kind, &c.Cart, &c.SeatCart, &c.Count, &c.AsOfEra,
			&c.AsOf); err != nil {
			return nil, fmt.Errorf("read station %s's corrections due: %w", station, err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountToldPast is the last row Core has applied of station's log, where Core
// keeps the seat cart stands at a correction of its count as of a row after era,
// id and no later than that one; ok false for none. That seat takes no count as of
// era, id once it has the correction (the Edge's countSupersedes), so a count
// declared there is told as of the row answered. The caller holds the station's
// applied row (audit.LockAnchorsTx). One statement.
// PIN: TestRecordCount_BehindACorrectionItIsToldAsOfTheRowCoreHas (service)
func CountToldPast(tx *sql.Tx, station string, cart, era, id int64) (toEra, to int64, ok bool, err error) {
	err = tx.QueryRow(`SELECT a.era, a.applied_id FROM station_log_applied a
		 WHERE a.station_uid = $1 AND EXISTS (SELECT 1 FROM station_log_corrections c
		       WHERE c.station_uid = $1 AND c.kind = $2 AND c.cart = $3
		         AND c.node = (SELECT n.name FROM bins b JOIN nodes n ON n.id = b.node_id WHERE b.id = $3)
		         AND (c.as_of_era, c.as_of) > ($4, $5) AND (c.as_of_era, c.as_of) <= (a.era, a.applied_id))`,
		station, helpers.CorrectionCount, cart, era, id).Scan(&toEra, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("read what station %s was told of cart %d's count: %w", station, cart, err)
	}
	return toEra, to, true, nil
}

// MarkCorrectionsSent marks station's corrections sent, each as the sender
// read it (DueCorrections) and sent it: a row is marked only while it still
// says what was read (its count and its row) and is held, so one a page moved
// in place between the read and the mark (helpers.WriteCorrectionTx) stays
// due, with what it says now. One already marked keeps its first mark. One
// statement.
// PIN: TestCorrection_ACorrectionIsDueOnce, TestCorrection_OneMovedBetweenTheDueReadAndTheMarkIsDueAgain
func MarkCorrectionsSent(ex helpers.Execer, station string, sent []DueCorrection) error {
	type read struct {
		ID      int64 `json:"id"`
		Count   *int  `json:"count"`
		AsOfEra int64 `json:"as_of_era"`
		AsOf    int64 `json:"as_of"`
	}
	rs := make([]read, 0, len(sent))
	for _, c := range sent {
		rs = append(rs, read{ID: c.ID, Count: c.Count, AsOfEra: c.AsOfEra, AsOf: c.AsOf})
	}
	b, err := json.Marshal(rs)
	if err != nil {
		return fmt.Errorf("mark station %s's corrections sent: %w", station, err)
	}
	if _, err := ex.Exec(`UPDATE station_log_corrections c SET sent_at = now()
		  FROM jsonb_to_recordset($2::jsonb) AS r(id bigint, count integer, as_of_era bigint, as_of bigint)
		 WHERE c.station_uid = $1 AND c.id = r.id AND c.count IS NOT DISTINCT FROM r.count
		   AND c.as_of_era = r.as_of_era AND c.as_of = r.as_of AND c.state = $3 AND c.sent_at IS NULL`,
		station, string(b), helpers.CorrectionHeld); err != nil {
		return fmt.Errorf("mark station %s's corrections sent: %w", station, err)
	}
	return nil
}

// SendCorrections sends station's corrections due (DueCorrections) through
// send, one call each in the order Core made them, and marks each sent as it
// was read (MarkCorrectionsSent), in one transaction with what send writes on
// it (Core's outbox row). It holds the station's applied row shared, as a move
// does, so no page or era close lands mid-send: none is sent at or above a
// close. A Core count moving one in place meanwhile leaves it due, with what it
// says now. A send that fails sends and marks none. It returns those sent.
// PIN: TestCorrection_ACorrectionMovedDuringASendIsSentAgain, TestCorrection_AnEraCloseWaitsForASend
func SendCorrections(db *sql.DB, station string, send func(*sql.Tx, DueCorrection) error) ([]DueCorrection, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("send station %s's corrections: %w", station, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT 1 FROM station_log_applied WHERE station_uid = $1 FOR SHARE`, station); err != nil {
		return nil, fmt.Errorf("send station %s's corrections: hold its applied row: %w", station, err)
	}
	due, err := DueCorrections(tx, station)
	if err != nil || len(due) == 0 {
		return nil, err
	}
	for _, c := range due {
		if err := send(tx, c); err != nil {
			return nil, fmt.Errorf("send station %s's %s correction %d: %w", station, c.Kind, c.ID, err)
		}
	}
	if err := MarkCorrectionsSent(tx, station, due); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("send station %s's corrections: %w", station, err)
	}
	return due, nil
}
