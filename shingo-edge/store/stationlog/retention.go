package stationlog

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
)

// retention.go: the log's purge. Its floor (the row Core has applied, or none)
// is the shipper's to name (shingoedge/logship Shipper.Purge).

// purgeChunk is the most rows one statement of Purge reads or deletes, so no
// statement holds the store's one connection for long: a counted poll waits
// behind at most one of them.
const purgeChunk = 2048

// timedKinds are the kinds whose body says when it was written (its "at"), as
// a SQL list: a reading, a start and the Core link rows. A row of any other
// kind is dated by the timed row after it.
var timedKinds = fmt.Sprintf("'%s', '%s', '%s', '%s'", KindReading, protocol.LogKindStart, KindCoreHeard, KindCoreNotHeard)

// Purge deletes, oldest first, the log's rows written before cutoff whose key
// (era, then id) is at or below upto, but the row a closed seat reads its cart
// from (keptForClosed) and an act that waits (waits). It returns how many it
// deleted and the newest key it passed (zero for none). A row counts as written
// before cutoff when a timed row (timedKinds) at or after it was: the rows after
// the newest such row wait for a later one. It never deletes the log's newest
// row (Head), so the era Append writes in and its next id hold. A statement
// reads or deletes at most purgeChunk rows, in its own transaction (db is the
// store's connection, not a transaction).
// PIN: TestStationLog_PurgeKeepsTheFloorTheHeadAndTheLastDays, TestStationLog_PurgeKeepsTheRowAClosedSeatReadsItsCartFrom
// PIN: TestStationLog_PurgeKeepsAnActThatWaits
func Purge(db *sql.DB, upto Ref, cutoff time.Time) (int64, Ref, error) {
	head, err := Head(db)
	if err != nil || head.Era == 0 {
		return 0, Ref{}, err
	}
	if upto.Era > head.Era || (upto.Era == head.Era && upto.ID >= head.ID) {
		upto = Ref{Era: head.Era, ID: head.ID - 1}
	}
	last, err := purgeBoundary(db, upto, Stamp(cutoff))
	if err != nil || last.Era == 0 {
		return 0, Ref{}, err
	}
	var deleted int64
	era, err := nextEra(db, 0)
	for ; err == nil && era != 0 && era <= last.Era; era, err = nextEra(db, era) {
		upper := int64(1<<63 - 1)
		if era == last.Era {
			upper = last.ID
		}
		var n int64
		n, err = deleteThrough(db, era, upper)
		deleted += n
		if err != nil {
			break
		}
	}
	if err != nil {
		return deleted, Ref{}, err
	}
	return deleted, last, nil
}

// purgeBoundary is the newest timed row at or below upto written before cut,
// walked from the oldest row in key order, stopping at the first timed row at
// or after cut. Zero when there is none.
func purgeBoundary(db DBTX, upto Ref, cut string) (Ref, error) {
	var last Ref
	era, err := nextEra(db, 0)
	for ; err == nil && era != 0 && era <= upto.Era; era, err = nextEra(db, era) {
		for after := int64(0); ; {
			ids, ats, err := timedPage(db, era, after)
			if err != nil || len(ids) == 0 {
				if err != nil {
					return Ref{}, err
				}
				break
			}
			for i, id := range ids {
				if era == upto.Era && id > upto.ID {
					return last, nil
				}
				if !ats[i].Valid {
					continue
				}
				if ats[i].String >= cut {
					return last, nil
				}
				last = Ref{Era: era, ID: id}
			}
			after = ids[len(ids)-1]
		}
	}
	return last, err
}

// timedPage is up to purgeChunk rows of era after the id, each with its
// "at" when its kind carries one. One statement.
func timedPage(db DBTX, era, after int64) ([]int64, []sql.NullString, error) {
	rows, err := db.Query(`SELECT id, CASE WHEN kind IN (`+timedKinds+`) THEN json_extract(body, '$.at') END
		FROM station_log WHERE era = ? AND id > ? ORDER BY id LIMIT ?`, era, after, purgeChunk)
	if err != nil {
		return nil, nil, fmt.Errorf("station log: read era %d after %d for the purge: %w", era, after, err)
	}
	defer rows.Close()
	var ids []int64
	var ats []sql.NullString
	for rows.Next() {
		var id int64
		var at sql.NullString
		if err := rows.Scan(&id, &at); err != nil {
			return nil, nil, fmt.Errorf("station log: read era %d for the purge: %w", era, err)
		}
		ids, ats = append(ids, id), append(ats, at)
	}
	return ids, ats, rows.Err()
}

// nextEra is the lowest era held above era, 0 when there is none. One
// statement, on the primary key.
func nextEra(db DBTX, era int64) (int64, error) {
	var next int64
	err := db.QueryRow(`SELECT era FROM station_log WHERE era > ? ORDER BY era, id LIMIT 1`, era).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("station log: the era after %d: %w", era, err)
	}
	return next, nil
}

// deleteThrough deletes era's rows with an id at most upper but the ones a
// closed seat reads its cart from (keptForClosed) and the acts that wait
// (waits), at most purgeChunk a statement, and returns how many it deleted.
func deleteThrough(db DBTX, era, upper int64) (int64, error) {
	var deleted int64
	for {
		res, err := db.Exec(`DELETE FROM station_log WHERE era = ? AND id IN (
			SELECT d.id FROM station_log d WHERE d.era = ? AND d.id <= ? AND NOT `+keptForClosed("d")+` AND NOT `+waits("d")+`
			ORDER BY d.id LIMIT ?)`, era, era, upper, purgeChunk)
		if err != nil {
			return deleted, fmt.Errorf("station log: purge era %d through %d: %w", era, upper, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("station log: purge era %d: %w", era, err)
		}
		deleted += n
		if n < purgeChunk {
			return deleted, nil
		}
	}
}
