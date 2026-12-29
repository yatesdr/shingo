package stationlog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
)

// history.go: the readings history (protocol.LogEraReadingsHistory), the
// readings from before the log, which Edge migration v71 copied from
// counter_snapshots at their snapshot ids; and the stream of it, which v71
// starts above the newest row and which walks down (station_log_history_sent,
// decision D24): the rows Core can lack are the newest, the ticks published
// just before the upgrade. The shipper (shingoedge/logship) sends every row
// the old tick shipper would have sent, once, those it published as production
// ticks included: Core may not hold them, and keeps a row it does.

// HistoryShippable is the old tick shipper's filter over a reading's body: a
// delta above zero and a style.
const HistoryShippable = `json_extract(body, '$.delta') > 0 AND json_extract(body, '$.style') <> 0`

// HistorySent is where the stream of the readings history has got to: the
// lowest snapshot id the log's shipper sent (every row at or above it has
// gone). ok is false when there is no stream (no history was converted). One
// statement.
func HistorySent(ex DBTX) (through int64, ok bool, err error) {
	err = ex.QueryRow(`SELECT through FROM station_log_history_sent WHERE id = 1`).Scan(&through)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("station log: where the history's stream is: %w", err)
	}
	return through, true, nil
}

// SetHistorySent moves the stream of the readings history down to through; it
// never moves it back up. One statement.
func SetHistorySent(ex DBTX, through int64) error {
	if _, err := ex.Exec(`UPDATE station_log_history_sent SET through = MIN(through, ?) WHERE id = 1`, through); err != nil {
		return fmt.Errorf("station log: move the history's stream to %d: %w", through, err)
	}
	return nil
}

// HistoryToShip returns up to limit rows of the readings history below below
// that the old shipper would have sent (HistoryShippable): the newest run of
// consecutive ids, read down from below and cut above the first whose id is
// not its successor's minus one, in id order (Core keys a page's rows by their
// place in it). One statement.
// PIN: TestStationLog_TheHistoryShipsWhatTheTickShipperWouldHaveInRuns
func HistoryToShip(ex DBTX, below int64, limit int) ([]Row, error) {
	rows, err := ex.Query(`SELECT id, kind, body FROM station_log WHERE era = ? AND id < ? AND kind = ? AND `+
		HistoryShippable+` ORDER BY id DESC LIMIT ?`, protocol.LogEraReadingsHistory, below, KindReading, limit)
	if err != nil {
		return nil, fmt.Errorf("station log: the history to ship below %d: %w", below, err)
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var body string
		if err := rows.Scan(&r.ID, &r.Kind, &body); err != nil {
			return nil, fmt.Errorf("station log: the history to ship below %d: %w", below, err)
		}
		if len(out) > 0 && r.ID != out[len(out)-1].ID-1 {
			break
		}
		r.Body = []byte(body)
		out = append(out, r)
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// PurgeHistory deletes, oldest first, the readings history's rows read before
// cutoff, and returns how many. The history is in the order it was read, so
// the walk stops at the first row read at or after cutoff. Its statements
// read or delete at most purgeChunk rows each (db is the store's connection,
// not a transaction).
// PIN: TestStationLog_TheHistoryAgesOutAfterKeep
func PurgeHistory(db *sql.DB, cutoff time.Time) (int64, error) {
	cut := Stamp(cutoff)
	var last int64
walk:
	for after := int64(0); ; {
		ids, ats, err := timedPage(db, protocol.LogEraReadingsHistory, after)
		if err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			break
		}
		for i, id := range ids {
			if !ats[i].Valid {
				continue
			}
			if ats[i].String >= cut {
				break walk
			}
			last = id
		}
		after = ids[len(ids)-1]
	}
	if last == 0 {
		return 0, nil
	}
	return deleteThrough(db, protocol.LogEraReadingsHistory, last)
}
