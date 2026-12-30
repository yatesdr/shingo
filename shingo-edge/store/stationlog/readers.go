package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
)

// readers.go: the Edge's readers of counted reads, over the log's production
// readings. LatestWrongPartRun reads the log's draws too. LastCounted and
// LatestWrongPartRun start from the production counter's newest counted
// reading, which the counted poll records on the counter's row in its own
// UPDATE (line_counters.last_counted_era, last_counted_id); no index names a
// reading's process.

// newestCountedSQL is the newest counted reading of the process's (?1's)
// production counter: the key and the read time of the reading its row
// carries, read by key, still a reading of that counter read for the process.
// One row or none; it reads no other row of the log. The CROSS JOIN holds that
// order (the counter, then its row by key): left to choose, SQLite scans the
// log and finds each row's counter by the body's point. A counter re-pointed
// carries none until it counts again (counters.RepointLineCounter), so its
// counts from before answer for nothing.
const newestCountedSQL = `SELECT l.era, l.id, json_extract(l.body, '$.at')
	FROM line_counters c CROSS JOIN station_log l
	WHERE c.process_id = ?1 AND c.point IS NOT NULL AND c.last_counted_id IS NOT NULL
	  AND l.era = c.last_counted_era AND l.id = c.last_counted_id AND l.kind = '` + string(KindReading) + `'
	  AND json_extract(l.body, '$.point') = c.point AND json_extract(l.body, '$.process') = ?1`

// newestCounted is newestCountedSQL's row: ok false for a process whose
// counter carries none.
func newestCounted(ex DBTX, processID int64) (ref Ref, at string, ok bool, err error) {
	err = ex.QueryRow(newestCountedSQL, processID).Scan(&ref.Era, &ref.ID, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return Ref{}, "", false, nil
	}
	return ref, at, err == nil, err
}

// LastCounted is when the process's newest point reading that counted (a
// delta above zero) was read, to the millisecond, as the snapshot beside it
// was stamped; zero when its counter carries none. One statement, reading by
// key the newest counted reading the counter carries (newestCountedSQL): a
// process that never counted reads no row of the log.
// PIN: TestCountedReads_TheLastCountIsTheSnapshotsOnOneInput
// PIN: TestCountedReads_AProcessThatNeverCountedReadsNoLog
// PIN: TestCountedReads_ARepointedCounterDoesNotAnswerForItsOldTag
// PIN: TestCountedReads_ARekeyedLogAnswersAsBefore
func LastCounted(ex DBTX, processID int64) (time.Time, error) {
	_, at, ok, err := newestCounted(ex, processID)
	if err != nil {
		return time.Time{}, fmt.Errorf("station log: process %d's last count: %w", processID, err)
	}
	if !ok {
		return time.Time{}, nil
	}
	t, err := time.Parse(TimeLayout, at)
	if err != nil {
		return time.Time{}, fmt.Errorf("station log: process %d's last count at %q: %w", processID, at, err)
	}
	return time.UnixMilli(t.UnixMilli()), nil
}

// countedSkew is how far a reading's time may run behind a reading written
// before it (the Edge's clock stepped back): CountedSince's walk from the
// newest row stops at the first reading read that long before since.
const countedSkew = 10 * time.Minute

// CountedSince sums the strokes the process's production counter counted with
// the PLC on catid read at or after since. One statement, walking the log's
// readings from the newest row (the newest era first) and stopping at the
// first read countedSkew before since, so its cost is the
// readings since then, not the log's: the Processes page's CATID health
// summary asks it on every refresh while a wrong part runs. A body that does
// not decode, or names no time, is not a count.
// PIN: TestCountedReads_TheStrokesOnAPartAreTheSnapshotsOnOneInput
func CountedSince(ex DBTX, processID int64, catid string, since time.Time) (int64, error) {
	rows, err := ex.Query(`SELECT body FROM station_log WHERE kind = ? ORDER BY era DESC, id DESC`, KindReading)
	if err != nil {
		return 0, fmt.Errorf("station log: process %d's strokes on %q since %s: %w", processID, catid, Stamp(since), err)
	}
	defer rows.Close()
	from, floor := Stamp(since), Stamp(since.Add(-countedSkew))
	var n int64
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return 0, fmt.Errorf("station log: process %d's strokes on %q: %w", processID, catid, err)
		}
		var r Reading
		if json.Unmarshal(body, &r) != nil || r.At == "" {
			continue
		}
		if r.At < floor {
			break
		}
		if r.Point != 0 && r.Process == processID && r.CATID == catid && r.Delta > 0 && r.At >= from {
			n += r.Delta
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("station log: process %d's strokes on %q since %s: %w", processID, catid, from, err)
	}
	return n, nil
}

// WrongPartRun is a process's newest counted point readings that drew the
// wrong part (a draw of each took protocol.StrokeWrongPart), all on one part:
// the part, the earliest one's read time (to the millisecond, as LastCounted),
// and the part the counted reading before them was read on, or FromLogStart
// when the log holds no counted reading of the process before them.
type WrongPartRun struct {
	CATID        string
	Since        time.Time
	Before       string
	FromLogStart bool
}

// LatestWrongPartRun is the process's wrong-part run, the zero run when its
// newest counted point reading drew no wrong part or the log holds none.
// It starts from the newest counted reading the process's counter carries
// (newestCountedSQL); with none it answers at once, reading no row of the
// log. Else one statement
// (wrongPartRunSQL) reads the process's counted readings of any point from
// there down, newest first, each with whether a draw of it took the wrong-part
// arm, back to the run's start and no further. The CATID monitor asks it once
// per process at start (catidMonitor.prime).
// PIN: TestWrongPartItem_RelightsAfterARestart
// PIN: TestCountedReads_AProcessThatNeverCountedReadsNoLog
// PIN: TestCountedReads_ARepointedCounterDoesNotAnswerForItsOldTag
// PIN: TestCountedReads_ARekeyedLogAnswersAsBefore
func LatestWrongPartRun(ex DBTX, processID int64) (WrongPartRun, error) {
	start, _, ok, err := newestCounted(ex, processID)
	if err != nil {
		return WrongPartRun{}, fmt.Errorf("station log: process %d's wrong-part run: %w", processID, err)
	}
	if !ok {
		return WrongPartRun{}, nil
	}
	rows, err := ex.Query(wrongPartRunSQL, processID, string(protocol.StrokeWrongPart), start.Era, start.ID)
	if err != nil {
		return WrongPartRun{}, fmt.Errorf("station log: process %d's wrong-part run: %w", processID, err)
	}
	defer rows.Close()
	var run WrongPartRun
	var since string
	ended := false
	for rows.Next() {
		var body []byte
		var wrong bool
		if err := rows.Scan(&body, &wrong); err != nil {
			return WrongPartRun{}, fmt.Errorf("station log: process %d's wrong-part run: %w", processID, err)
		}
		var r Reading
		if json.Unmarshal(body, &r) != nil || r.At == "" {
			continue
		}
		if !wrong || r.CATID == "" || (run.CATID != "" && r.CATID != run.CATID) {
			run.Before, ended = r.CATID, true
			break
		}
		run.CATID = r.CATID
		if since == "" || r.At < since {
			since = r.At
		}
	}
	if err := rows.Err(); err != nil {
		return WrongPartRun{}, fmt.Errorf("station log: process %d's wrong-part run: %w", processID, err)
	}
	if run.CATID == "" {
		return WrongPartRun{}, nil
	}
	run.FromLogStart = !ended
	t, err := time.Parse(TimeLayout, since)
	if err != nil {
		return WrongPartRun{}, fmt.Errorf("station log: process %d's wrong-part run at %q: %w", processID, since, err)
	}
	run.Since = time.UnixMilli(t.UnixMilli())
	return run, nil
}

// wrongPartRunSQL is LatestWrongPartRun's statement: the process's (?1)
// counted point readings at or below the key (?3, ?4),
// newest first, each with whether a draw a reading made (its body names a
// reading) between it and the next reading took the arm ?2. A count's draws
// follow its reading in its one transaction, and counts do not interleave
// (countMu), so the draws a reading made between it and the next are its own.
// The body's reading id is not compared with the row's: a re-key
// (stationlog.Rekey) moves the rows and leaves the bodies as written.
const wrongPartRunSQL = `SELECT r.body, EXISTS (SELECT 1 FROM station_log d
		WHERE d.era = r.era AND d.id > r.id AND d.kind = '` + string(KindDraw) + `'
		  AND d.id < COALESCE((SELECT n.id FROM station_log n WHERE n.era = r.era AND n.id > r.id
			AND n.kind = '` + string(KindReading) + `' ORDER BY n.id LIMIT 1), 9223372036854775807)
		  AND json_extract(d.body, '$.reading') > 0 AND json_extract(d.body, '$.out.kind') = ?2)
	FROM station_log r
	WHERE (r.era, r.id) <= (?3, ?4)
	  AND r.kind = '` + string(KindReading) + `' AND json_extract(r.body, '$.process') = ?1
	  AND json_extract(r.body, '$.point') IS NOT NULL AND json_extract(r.body, '$.delta') > 0
	ORDER BY r.era DESC, r.id DESC`
