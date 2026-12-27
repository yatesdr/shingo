package stationlog

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
)

// ship.go: what the log's shipper (shingoedge/logship) reads of the log and
// does to it: the rows after a key, the start rows of an era, the oldest row
// held in an era, and the re-key of an era's rows into the next era. Each read
// is a range of the primary key, so none scans the table.

// Row is a log row as the shipper reads it: its id in its era, its kind, and
// its body as written (the row's JSON text).
type Row struct {
	ID   int64
	Kind string
	Body []byte
}

// RowsAfter returns up to limit rows of era with an id above after, in id
// order, cut before the first row whose id is not its predecessor's plus one:
// a page is rows after, after+1, ... with no hole. One statement.
// PIN: TestStationLog_RowsAfterStopsAtAHole
func RowsAfter(ex DBTX, era, after int64, limit int) ([]Row, error) {
	rows, err := ex.Query(`SELECT id, kind, body FROM station_log WHERE era = ? AND id > ? ORDER BY id LIMIT ?`,
		era, after, limit)
	if err != nil {
		return nil, fmt.Errorf("station log: rows of era %d after %d: %w", era, after, err)
	}
	defer rows.Close()
	var out []Row
	next := after + 1
	for rows.Next() {
		var r Row
		var body string
		if err := rows.Scan(&r.ID, &r.Kind, &body); err != nil {
			return nil, fmt.Errorf("station log: rows of era %d after %d: %w", era, after, err)
		}
		if r.ID != next {
			break
		}
		r.Body = []byte(body)
		out = append(out, r)
		next++
	}
	return out, rows.Err()
}

// Unsent counts era's point readings above after and below below that counted
// parts of a style (a delta above zero and a style), and returns the oldest
// one's time ("" when none). One statement over that key range.
// PIN: TestLogShip_TheLagIsTheLiveReadsNotSent
func Unsent(ex DBTX, era, after, below int64) (n int64, oldest string, err error) {
	var at sql.NullString
	err = ex.QueryRow(`SELECT COUNT(*), MIN(json_extract(body, '$.at')) FROM station_log
		WHERE era = ? AND id > ? AND id < ? AND kind = ? AND json_extract(body, '$.point') IS NOT NULL
		  AND json_extract(body, '$.delta') > 0 AND json_extract(body, '$.style') <> 0`,
		era, after, below, KindReading).Scan(&n, &at)
	if err != nil {
		return 0, "", fmt.Errorf("station log: the readings of era %d in (%d, %d) not sent: %w", era, after, below, err)
	}
	return n, at.String, nil
}

// StartsIn returns the start rows of era whose id is above after and at most
// upto, in id order, each with its mark ("" when its body names none). One
// statement over that key range.
func StartsIn(ex DBTX, era, after, upto int64) ([]protocol.LogStart, error) {
	rows, err := ex.Query(`SELECT id, COALESCE(json_extract(body, '$.mark'), '') FROM station_log
		WHERE era = ? AND id > ? AND id <= ? AND kind = ? ORDER BY id`, era, after, upto, protocol.LogKindStart)
	if err != nil {
		return nil, fmt.Errorf("station log: start rows of era %d in (%d, %d]: %w", era, after, upto, err)
	}
	defer rows.Close()
	var out []protocol.LogStart
	for rows.Next() {
		var s protocol.LogStart
		if err := rows.Scan(&s.ID, &s.Mark); err != nil {
			return nil, fmt.Errorf("station log: start rows of era %d: %w", era, err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Oldest is the lowest id held in era above after, 0 when it holds none. Not
// the era's lowest: Purge keeps a closed seat's cart row and an act that waits
// below rows it takes.
// One statement, on the primary key.
// PIN: TestLogShip_ARowThePurgeKeepsHidesNoGap
func Oldest(ex DBTX, era, after int64) (int64, error) {
	var id int64
	err := ex.QueryRow(`SELECT id FROM station_log WHERE era = ? AND id > ? ORDER BY id LIMIT 1`, era, after).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("station log: oldest row of era %d: %w", era, err)
	}
	return id, nil
}

// Rekey moves era's rows from id from on into era to, as ids 1, 2, ... in id
// order (a row's new id is its old one less from, plus one), in one
// transaction of four statements, and returns how many it moved. The rows
// below from stay in era. A production counter's newest counted reading
// (line_counters.last_counted_era, last_counted_id) among the moved rows
// moves with it, so the readers that start from it (LastCounted,
// LatestWrongPartRun) find it. It refuses a from below 1, and a target era
// that is not above era or already holds a row, moving nothing. Once a row is
// moved, Append writes in to, the newest era.
// PIN: TestStationLog_RekeyMovesTheRowsFromThePointIntoTheNextEra
// PIN: TestCountedReads_ARekeyedLogAnswersAsBefore
func Rekey(db *sql.DB, era, from, to int64) (int64, error) {
	if to <= era || from < 1 {
		return 0, fmt.Errorf("station log: re-key era %d from %d into era %d: want a row of 1 or more and a later era", era, from, to)
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("station log: re-key era %d: %w", era, err)
	}
	defer tx.Rollback()
	var held int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM station_log WHERE era = ? LIMIT 1)`, to).Scan(&held); err != nil {
		return 0, fmt.Errorf("station log: re-key into era %d: %w", to, err)
	}
	if held > 0 {
		return 0, fmt.Errorf("station log: re-key era %d into era %d: era %d already holds rows", era, to, to)
	}
	res, err := tx.Exec(`INSERT INTO station_log (era, id, kind, body)
		SELECT ?, id - ? + 1, kind, body FROM station_log WHERE era = ? AND id >= ? ORDER BY id`, to, from, era, from)
	if err != nil {
		return 0, fmt.Errorf("station log: re-key era %d from %d into era %d: %w", era, from, to, err)
	}
	moved, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("station log: re-key era %d: %w", era, err)
	}
	if _, err := tx.Exec(`DELETE FROM station_log WHERE era = ? AND id >= ?`, era, from); err != nil {
		return 0, fmt.Errorf("station log: re-key era %d: take the moved rows out: %w", era, err)
	}
	if _, err := tx.Exec(`UPDATE line_counters SET last_counted_era = ?1, last_counted_id = last_counted_id - ?2 + 1
		WHERE last_counted_era = ?3 AND last_counted_id >= ?2`, to, from, era); err != nil {
		return 0, fmt.Errorf("station log: re-key era %d: move the counters' newest counted readings: %w", era, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("station log: re-key era %d: %w", era, err)
	}
	return moved, nil
}
