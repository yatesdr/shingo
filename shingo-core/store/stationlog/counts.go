package stationlog

import (
	"fmt"
	"time"

	"shingo/protocol"
)

// VerdictCounts is what a station's log line on the Edges page counts of its
// verdicts: draws placed on the Edge's word (row 1: a told stamp above every
// placement Core holds at the node, as after a restore), and draws the count
// rule, run again at Core, decided otherwise than the Edge did. A
// disagreement is counted and corrects nothing.
type VerdictCounts struct {
	OnEdgesWord   int
	RuleDisagrees int
}

// CountVerdicts is each station's VerdictCounts, over the rows that count
// (CountsSQL: a closed era's rows at or above its close too, a first count
// since a close not); a station with neither is absent. One statement.
// PIN: TestEdgesPage_TheLogLineCountsTheEdgesWordAndTheRule
func CountVerdicts(q querier) (map[string]VerdictCounts, error) {
	rows, err := q.Query(`SELECT v.station_uid, count(*) FILTER (WHERE v.m6_row = 1),
		       count(*) FILTER (WHERE v.rule_agrees = false)
		  FROM station_log_verdicts v
		 WHERE (v.m6_row = 1 OR v.rule_agrees = false) AND ` + CountsSQL("v") + `
		 GROUP BY v.station_uid`)
	if err != nil {
		return nil, fmt.Errorf("count the stations' verdicts: %w", err)
	}
	defer rows.Close()
	out := map[string]VerdictCounts{}
	for rows.Next() {
		var (
			station string
			c       VerdictCounts
		)
		if err := rows.Scan(&station, &c.OnEdgesWord, &c.RuleDisagrees); err != nil {
			return nil, fmt.Errorf("count the stations' verdicts: %w", err)
		}
		out[station] = c
	}
	return out, rows.Err()
}

// SetAsideListed is how many of a station's rows set aside the Stations page
// lists, its newest; past it the station's log line says "more than".
const SetAsideListed = 50

// SetAsideRow is a row of a station's log Core set aside
// (station_log_exceptions): its era, its place in the log, the kind it named
// ("" when it could not be read) and what Core could not do with it, and why. One
// that stands for a run of rows that never came is ID to Last, of no kind.
type SetAsideRow struct {
	Era    int64
	ID     int64
	Last   int64
	Kind   string
	Reason string
}

// SetAsideRows is a station's rows set aside, in log order: its newest
// SetAsideListed, and More when Core holds others older.
type SetAsideRows struct {
	Rows []SetAsideRow
	More bool
}

// Count is how many rows of the log Rows are, each row of a run that never came
// counted.
func (s SetAsideRows) Count() (n int64) {
	for _, r := range s.Rows {
		n += r.Last - r.ID + 1
	}
	return n
}

// SetAside is the rows each registered station's log has set aside in its
// live eras, every one Core holds: a row set aside is never counted, so what it
// carried is on no cart whatever its era. A history era's rows are not
// read: they record counts that reached Core before the log. A station with
// none is absent. One statement, bounded: per station, its newest
// SetAsideListed+1 rows, read backwards on the table's key.
// PIN: TestEdgesPage_TheLogLineCountsTheRowsSetAside
func SetAside(q querier) (map[string]SetAsideRows, error) {
	rows, err := q.Query(`SELECT e.station_uid, x.era, x.id, x.last, x.kind, x.reason
		  FROM edge_registry e
		 CROSS JOIN LATERAL (
			SELECT s.era, s.id, s.id + s.rows - 1 AS last, CASE WHEN s.kind = '`+kindLost+`' THEN '' ELSE s.kind END AS kind,
			       s.reason FROM station_log_exceptions s
			 WHERE s.station_uid = e.station_uid AND s.era > 0
			 ORDER BY s.era DESC, s.id DESC LIMIT $1) x
		 ORDER BY e.station_uid, x.era, x.id`, SetAsideListed+1)
	if err != nil {
		return nil, fmt.Errorf("read the rows set aside: %w", err)
	}
	defer rows.Close()
	out := map[string]SetAsideRows{}
	for rows.Next() {
		var (
			station string
			r       SetAsideRow
		)
		if err := rows.Scan(&station, &r.Era, &r.ID, &r.Last, &r.Kind, &r.Reason); err != nil {
			return nil, fmt.Errorf("read the rows set aside: %w", err)
		}
		s := out[station]
		s.Rows = append(s.Rows, r)
		out[station] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the rows set aside: %w", err)
	}
	for station, s := range out {
		if len(s.Rows) > SetAsideListed {
			out[station] = SetAsideRows{Rows: s.Rows[len(s.Rows)-SetAsideListed:], More: true}
		}
	}
	return out, nil
}

// LostRows is the rows of one era of a station's log that never came to Core: how
// many, and the first and the last of them.
type LostRows struct {
	Era, First, Last, Rows int64
}

// SetAsideCount is what Core set aside of a station's log in a time: how many rows
// it had and could not take, and the ones that never came, an era each.
type SetAsideCount struct {
	Rows int
	Lost []LostRows
}

// CountSetAside is each station's SetAsideCount of the last d, by Postgres's
// clock, which stamped them, whatever their era. One statement, on
// idx_station_log_exceptions_set_aside_at.
// PIN: TestCoreHealth_TheStripCountsTheRowsSetAside
// PIN: TestCoreHealth_RowsThatNeverCameDegradeByThemselves
func CountSetAside(q querier, d time.Duration) (map[string]SetAsideCount, error) {
	rows, err := q.Query(`SELECT station_uid, era, kind = '`+kindLost+`' AS lost, min(id), max(id + rows - 1), sum(rows)
		  FROM station_log_exceptions WHERE set_aside_at > now() - make_interval(secs => $1)
		 GROUP BY station_uid, era, lost ORDER BY station_uid, era`, d.Seconds())
	if err != nil {
		return nil, fmt.Errorf("count the rows set aside: %w", err)
	}
	defer rows.Close()
	out := map[string]SetAsideCount{}
	for rows.Next() {
		var (
			station string
			lost    bool
			l       LostRows
		)
		if err := rows.Scan(&station, &l.Era, &lost, &l.First, &l.Last, &l.Rows); err != nil {
			return nil, fmt.Errorf("count the rows set aside: %w", err)
		}
		c := out[station]
		if lost {
			c.Lost = append(c.Lost, l)
		} else {
			c.Rows += int(l.Rows)
		}
		out[station] = c
	}
	return out, rows.Err()
}

// countByStation reads a count for each station; what names the read.
func countByStation(q querier, what, query string, args ...any) (map[string]int, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var station string
		var n int
		if err := rows.Scan(&station, &n); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out[station] = n
	}
	return out, rows.Err()
}

// KindCoreHeard is the Edge's row for hearing Core's heartbeat answers again
// (shingo-edge stationlog.KindCoreHeard), the other Core link row beside
// KindCoreNotHeard.
const KindCoreHeard = "core_heard"

// NotHearingCore is each station whose latest Core link row (KindCoreHeard or
// KindCoreNotHeard, which the Edge writes once per change) below where Core
// closed its era, if it did (BelowCloseSQL), says it does not hear Core, with
// the last answer that row names: zero when Core cannot read it. A station
// whose latest says heard, or whose copy holds neither, is absent. One
// statement: each station's link rows read newest first on
// idx_station_log_core_link, down to the latest below a close, so it reads
// link rows only, not the rows written since its latest.
// The kinds are written into the text, as the index's predicate names them,
// so a plan made before the arguments are known still matches it.
// PIN: TestEdgesPage_TheStatusSaysAStationNotHearingCore
func NotHearingCore(q querier) (map[string]time.Time, error) {
	rows, err := q.Query(`SELECT a.station_uid, COALESCE(l.body->>'last_ack', '')
		  FROM station_log_applied a
		 CROSS JOIN LATERAL (
			SELECT s.kind, s.body FROM station_log s
			 WHERE s.station_uid = a.station_uid AND s.era > 0
			   AND s.kind IN ('` + KindCoreHeard + `', '` + KindCoreNotHeard + `') AND ` + BelowCloseSQL("s") + `
			 ORDER BY s.era DESC, s.id DESC LIMIT 1) l
		 WHERE l.kind = '` + KindCoreNotHeard + `'`)
	if err != nil {
		return nil, fmt.Errorf("read which stations hear Core: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var station, lastAck string
		if err := rows.Scan(&station, &lastAck); err != nil {
			return nil, fmt.Errorf("read which stations hear Core: %w", err)
		}
		at, err := time.Parse(protocol.LogTimeLayout, lastAck)
		if err != nil {
			at = time.Time{}
		}
		out[station] = at
	}
	return out, rows.Err()
}
