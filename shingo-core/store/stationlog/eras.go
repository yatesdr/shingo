package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// eras.go: the live eras of a station Core has left (station_log_eras): an era
// Core closed, when the Edge's file went back, and one it holds open, where it
// still takes pages (an era it left for a higher one the Edge named, or one an
// Edge writes in below Core's); and which of Core's rows count.

// CountsSQL is the predicate a reader of Core's copy of a station's log ANDs
// in to read only the rows that count, for row, the alias of a station_log
// row or of a row keyed by one (station_log_exceptions, station_log_verdicts):
// every row but a counter's first count since a close
// (station_log_first_since_close), and a readings-history row only when its
// at is before the station's log start, the at of the first start row of the
// lowest live era Core holds (D16; with no start row held, or no at, it
// counts). A closed era's rows at or above its close are the ones the Edge's
// file lost, which it never sends again: what they counted stays counted.
// PIN: TestStationLog_AClosedErasRowsCountAndAFirstCountSinceTheCloseDoesNot
// PIN: TestStationLog_AReadingsHistoryRowCountsOnlyBeforeTheLogStart
func CountsSQL(row string) string {
	// Two NOT EXISTS, each an anti-join when ANDed in; the marks are read on
	// their key.
	return `NOT EXISTS (SELECT 1 FROM station_log_first_since_close first_since
		WHERE first_since.station_uid = ` + row + `.station_uid AND first_since.era = ` + row + `.era
		AND first_since.id = ` + row + `.id)
		AND ` + historyCountsSQL(row)
}

// BelowCloseSQL is the predicate for a reader that reads a closed era only
// below its close: a row passes unless Core closed its era at or below its id,
// and a readings-history row as CountsSQL reads it; a first count since a
// close passes. A correction anchored at or above a close is never sent nor
// read as open (DueCorrections, OpenSeatDisagreements): the Edge's file no
// longer holds its row. Nor is a lost file's Core link row the station's now
// (NotHearingCore). The ticks read it too (heartbeat's logTicks): they are the
// PLC's strokes, and the restored Edge's catch-up reading in the close's next
// era holds every stroke since its file's last reading, the lost rows' too.
// PIN: TestCorrection_TheDueReadSkipsListedSentAndClosedEraRows
// PIN: TestEdgesPage_TheStatusSaysAStationNotHearingCore
// PIN: TestListEvents_ReadsTheCopyAsTheTicks
func BelowCloseSQL(row string) string {
	return `NOT EXISTS (SELECT 1 FROM station_log_eras era_close WHERE era_close.station_uid = ` + row + `.station_uid
		AND era_close.era = ` + row + `.era AND ` + row + `.id >= era_close.closed_before)
		AND ` + historyCountsSQL(row)
}

// historyCountsSQL is CountsSQL's readings-history clause (D16).
func historyCountsSQL(row string) string {
	// An anti-join when ANDed in; the start rows are read on
	// idx_station_log_start. The at is read through to_jsonb so the predicate
	// holds for a set-aside row too, which has no body.
	return `NOT EXISTS (SELECT 1 FROM station_log log_start WHERE log_start.station_uid = ` + row + `.station_uid
		AND ` + row + `.era = ` + fmt.Sprint(protocol.LogEraReadingsHistory) + ` AND log_start.era > 0
		AND log_start.kind = '` + protocol.LogKindStart + `' AND log_start.body->>'at' <= to_jsonb(` + row + `)->'body'->>'at'
		AND NOT EXISTS (SELECT 1 FROM station_log earlier WHERE earlier.station_uid = log_start.station_uid
			AND earlier.era > 0 AND earlier.kind = '` + protocol.LogKindStart + `'
			AND (earlier.era, earlier.id) < (log_start.era, log_start.id)))`
}

// liveEra reports whether era is a live era: one an Edge writes in, counted
// up from 1. 0, a station that has shipped none, and the history eras
// (protocol.IsLogHistoryEra) are not.
func liveEra(era int64) bool { return era > 0 }

// leftEra is a live era of a station Core has left (station_log_eras): the
// highest row Core applied in it, and where Core closed it (not Valid: Core
// holds it open). Found false: Core holds no record of the era.
type leftEra struct {
	found   bool
	applied int64
	closed  sql.NullInt64
}

// readLeftEra is station's era as station_log_eras holds it. One statement.
func readLeftEra(tx *sql.Tx, station string, era int64) (leftEra, error) {
	l := leftEra{found: true}
	err := tx.QueryRow(`SELECT applied_id, closed_before FROM station_log_eras WHERE station_uid = $1 AND era = $2`,
		station, era).Scan(&l.applied, &l.closed)
	if errors.Is(err, sql.ErrNoRows) {
		return leftEra{}, nil
	}
	if err != nil {
		return leftEra{}, fmt.Errorf("read station %s's era %d: %w", station, era, err)
	}
	return l, nil
}

// holdOpen keeps a.Era, a live era the station leaves or an Edge writes in
// below it, open at a.Applied; a record Core holds of the era stands. A
// non-live era is not kept. One statement, none for a non-live era.
func holdOpen(tx *sql.Tx, a helpers.StationApplied) error {
	if !liveEra(a.Era) {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, $2, NULL, $3)
		ON CONFLICT (station_uid, era) DO NOTHING`, a.Station, a.Era, a.Applied); err != nil {
		return fmt.Errorf("hold station %s's era %d open: %w", a.Station, a.Era, err)
	}
	return nil
}

// openEras is every era Core holds open below the station's own, oldest
// first, with the row it has applied there. One statement.
func openEras(tx *sql.Tx, a helpers.StationApplied) ([]protocol.LogEraApplied, error) {
	rows, err := tx.Query(`SELECT era, applied_id FROM station_log_eras
		WHERE station_uid = $1 AND closed_before IS NULL AND era < $2 ORDER BY era`, a.Station, a.Era)
	if err != nil {
		return nil, fmt.Errorf("read station %s's open eras: %w", a.Station, err)
	}
	defer rows.Close()
	var out []protocol.LogEraApplied
	for rows.Next() {
		var e protocol.LogEraApplied
		if err := rows.Scan(&e.Era, &e.Applied); err != nil {
			return nil, fmt.Errorf("read station %s's open eras: %w", a.Station, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// HeldEras is every station Core has held a live era for (one not on the old
// stream, helpers.OldStreamSQL), each with the eras Core holds open below its
// own, oldest first, and the row Core has applied there: what each of its
// acks names (openEras), for the Edges page. A station on the old stream is
// absent; one with no era open maps to none. One statement.
// PIN: TestEdgesPage_BehindNamesAnOlderEraCoreHoldsOpen
// PIN: TestEdgesPage_ABeatWithNoLogIsTheOldStreamOnlyBeforeALiveEra
func HeldEras(q querier) (map[string][]protocol.LogEraApplied, error) {
	rows, err := q.Query(`SELECT a.station_uid, e.era, e.applied_id
		  FROM station_log_applied a
		  LEFT JOIN station_log_eras e ON e.station_uid = a.station_uid AND e.closed_before IS NULL AND e.era < a.era
		 WHERE NOT ` + helpers.OldStreamSQL("a.station_uid") + `
		 ORDER BY a.station_uid, e.era`)
	if err != nil {
		return nil, fmt.Errorf("read the eras Core holds open: %w", err)
	}
	defer rows.Close()
	out := map[string][]protocol.LogEraApplied{}
	for rows.Next() {
		var (
			station      string
			era, applied sql.NullInt64
		)
		if err := rows.Scan(&station, &era, &applied); err != nil {
			return nil, fmt.Errorf("read the eras Core holds open: %w", err)
		}
		open := out[station]
		if era.Valid {
			open = append(open, protocol.LogEraApplied{Era: era.Int64, Applied: applied.Int64})
		}
		out[station] = open
	}
	return out, rows.Err()
}

// highestHeld is the highest row Core holds in a's era, stored or set aside;
// 0 for none. One statement.
func highestHeld(tx *sql.Tx, a helpers.StationApplied) (int64, error) {
	var high int64
	if err := tx.QueryRow(`SELECT GREATEST(
		COALESCE((SELECT max(id) FROM station_log WHERE station_uid = $1 AND era = $2), 0),
		COALESCE((SELECT max(id) FROM station_log_exceptions WHERE station_uid = $1 AND era = $2), 0))`,
		a.Station, a.Era).Scan(&high); err != nil {
		return 0, fmt.Errorf("read station %s's highest row in era %d: %w", a.Station, a.Era, err)
	}
	return high, nil
}

// recordClose records a.Era closed before row from, at Core's applied row
// there, with next, the era the close moves the station into (where the Edge
// re-keys its rows from there), and the highest id of a count declared for
// any cart as it closes, so a count above it was declared after the close. An
// era Core held open is closed, and a close Core holds stands. What the era's
// rows counted stays counted. One statement.
// PIN: TestLogHeartbeat_ACloseRecordsTheEraItMovedTheStationInto
func recordClose(tx *sql.Tx, a helpers.StationApplied, from, next int64) error {
	if _, err := tx.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id, next_era, declared_through)
		VALUES ($1, $2, $3, $4, $5, COALESCE((SELECT max(id) FROM bin_declarations), 0))
		ON CONFLICT (station_uid, era) DO UPDATE SET closed_before = EXCLUDED.closed_before,
			applied_id = EXCLUDED.applied_id, next_era = EXCLUDED.next_era,
			declared_through = EXCLUDED.declared_through, closed_at = now()
		WHERE station_log_eras.closed_before IS NULL`, a.Station, a.Era, from, a.Applied, next); err != nil {
		return fmt.Errorf("close station %s's era %d: %w", a.Station, a.Era, err)
	}
	return nil
}

// pageEra is the era a page of era is judged in (ApplyPage), under the
// station's lock (a, its era and applied row): the station's own era, or a
// history era, as a; a live era Core has left, at the row Core applied there,
// open (Core takes pages there) or closed (open false: repeats only). An era
// Core holds no record of is judged against a, which refuses it. One
// statement for a live era not the station's; none for the rest.
// PIN: TestApplyPage_AnEraCoreHoldsOpenTakesPagesAtItsAppliedRow
func pageEra(tx *sql.Tx, a helpers.StationApplied, era int64) (at helpers.StationApplied, open bool, err error) {
	if era == a.Era || !liveEra(era) {
		return a, true, nil
	}
	l, err := readLeftEra(tx, a.Station, era)
	if err != nil || !l.found {
		return a, true, err
	}
	return helpers.StationApplied{Station: a.Station, Era: era, Applied: l.applied}, !l.closed.Valid, nil
}

// setApplied moves the applied row of at's era: the station's own (a's) on
// station_log_applied, an era Core holds open on its station_log_eras row.
// One statement.
func setApplied(tx *sql.Tx, a, at helpers.StationApplied) error {
	if at.Era == a.Era {
		return helpers.SetStationAppliedTx(tx, at)
	}
	if _, err := tx.Exec(`UPDATE station_log_eras SET applied_id = $3 WHERE station_uid = $1 AND era = $2`,
		at.Station, at.Era, at.Applied); err != nil {
		return fmt.Errorf("move station %s's applied row in era %d: %w", at.Station, at.Era, err)
	}
	return nil
}

// catchUpStart is a counted read's catch_up on the first read of its counter
// after the Edge started (shingo-edge stationlog.CatchUpStart): its delta
// covers every stroke since the counter's last counted value.
const catchUpStart = "start"

// markFirstSinceClose marks, in station_log_first_since_close, each of a
// page's stored rows that is a counter's first count since a close, and
// returns their ids: in the era a close moved the station into (next_era), a
// reading caught up from a start (catch_up "start") with no earlier reading of
// its counter in the era (its point, a line counter's, or its counter, a
// station counter's: shingo-edge store/stationlog/bodies.go Reading), and each
// draw of a marked reading (drawReadingSQL), on this page or an earlier one.
// A page with no row caught up from a start reads nothing (a draw of one
// carries its catch_up: shingo-edge engine/count_tx.go drawRow); one with any,
// one statement. A counter's first reading of a run (from a start row to the
// next) is one caught up from its start (shingo-edge plc lookedAt), so the
// readings of the reading's own run are asked of the marks and the page, and
// the rows read back are those below its start: none in the era's first run,
// and in a later one the runs before it for a counter with no reading there,
// once a counter.
// PIN: TestRestore_TheFirstCountSinceACloseIsFlaggedAndCountsNothing
// PIN: TestRestore_OnlyAStartsCatchUpInACloseNextEraIsMarked
// PIN: TestRestore_TheMarkIsOneStatementOnlyOnAPageCaughtUpFromAStart
// PIN: TestRestore_ACatchUpsDrawOnALaterPageIsMarkedWithItsReading
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func markFirstSinceClose(tx *sql.Tx, station string, era int64, rows []Row) (map[int64]bool, error) {
	var ids []int64
	for _, r := range rows {
		if r.Kind != protocol.LogKindReading && r.Kind != KindDraw {
			continue
		}
		var b struct {
			CatchUp string `json:"catch_up"`
		}
		if json.Unmarshal(r.Body, &b) == nil && b.CatchUp == catchUpStart {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	counter := func(row string) string {
		return `(COALESCE((` + row + `.body->>'point')::bigint, 0), COALESCE((` + row + `.body->>'counter')::bigint, 0))`
	}
	started := `COALESCE((SELECT st.id FROM station_log st WHERE st.station_uid = $1 AND st.era = $2
		AND st.kind = '` + protocol.LogKindStart + `' AND st.id < p.id ORDER BY st.id DESC LIMIT 1), p.id)`
	// The counter is compared in a CASE so that Postgres expects to meet it soon
	// and reads back on the key: two bare equalities it takes for almost no rows,
	// and reads the station whole for.
	q, err := tx.Query(`WITH page AS (
			SELECT s.* FROM unnest($3::bigint[]) k(id)
			 CROSS JOIN LATERAL (`+ByKeySQL("station_log", "$1", "$2::bigint", "k.id")+`) s
			 WHERE EXISTS (SELECT 1 FROM station_log_eras e WHERE e.station_uid = $1 AND e.next_era = $2)),
		readings AS (
			SELECT p.id FROM page p
			 WHERE p.kind = '`+protocol.LogKindReading+`'
			   AND NOT EXISTS (SELECT 1 FROM page b WHERE b.kind = p.kind AND b.id < p.id AND `+counter("b")+` = `+counter("p")+`)
			   AND NOT EXISTS (SELECT 1 FROM station_log_first_since_close f
			         CROSS JOIN LATERAL (`+ByKeySQL("station_log", "$1", "$2::bigint", "f.id")+`) b
			        WHERE f.station_uid = $1 AND f.era = $2 AND b.kind = p.kind AND `+counter("b")+` = `+counter("p")+`)
			   AND (SELECT o.id FROM station_log o WHERE o.station_uid = $1 AND o.era = $2 AND o.id < `+started+`
			         AND CASE WHEN o.kind = '`+protocol.LogKindReading+`' THEN `+counter("o")+` = `+counter("p")+` ELSE false END
			        ORDER BY o.id DESC LIMIT 1) IS NULL),
		draws AS (
			SELECT p.id FROM page p CROSS JOIN LATERAL (SELECT `+drawReadingSQL("p")+` AS id) r
			 WHERE p.kind = '`+KindDraw+`' AND (r.id IN (SELECT id FROM readings)
			    OR EXISTS (SELECT 1 FROM station_log_first_since_close f
			                WHERE f.station_uid = $1 AND f.era = $2 AND f.id = r.id)))
		INSERT INTO station_log_first_since_close (station_uid, era, id)
		SELECT $1, $2, id FROM readings UNION ALL SELECT $1, $2, id FROM draws
		ON CONFLICT DO NOTHING RETURNING id`, station, era, ids)
	if err != nil {
		return nil, fmt.Errorf("mark station %s's first counts since a close: %w", station, err)
	}
	defer q.Close()
	marked := map[int64]bool{}
	for q.Next() {
		var id int64
		if err := q.Scan(&id); err != nil {
			return nil, fmt.Errorf("mark station %s's first counts since a close: %w", station, err)
		}
		marked[id] = true
	}
	return marked, q.Err()
}

// RestoredBin is a bin an era close touched that no person has counted since
// (RestoredBins): its label, the node it stands at ("" for none), its part and
// its count at Core.
type RestoredBin struct {
	ID          int64
	Label       string
	Node        string
	PayloadCode string
	UOP         int
}

// RestoredBins is each bin, not retired, that an era close touched, until a
// person counts it after the close. A closed era's row at or above its close
// touches its verdict's cart, whatever the verdict (a capture's included),
// and a count declared anchored there; the flagged draw of a first count since
// the close (RowFirstSinceClose) touches its cart. A person's count is a
// declaration of op personsOp above the close's declared_through, not itself
// anchored at or above a close. In bin id order. One statement.
// PIN: TestRestore_EachCaseKeepsCoresCountAndListsItsBinsUntilCounted
func RestoredBins(q querier, personsOp string) ([]RestoredBin, error) {
	rows, err := q.Query(`WITH closes AS (
			SELECT e.station_uid, e.era, e.closed_before, e.next_era, COALESCE(e.declared_through, 0) AS through
			  FROM station_log_eras e WHERE e.closed_before IS NOT NULL),
		touched AS (
			SELECT v.cart AS bin_id, c.through FROM closes c
			  JOIN station_log_verdicts v ON v.station_uid = c.station_uid AND v.era = c.era AND v.id >= c.closed_before
			 WHERE COALESCE(v.cart, 0) <> 0
			UNION ALL
			SELECT d.bin_id, c.through FROM closes c
			  JOIN bin_declarations d ON d.station_uid = c.station_uid AND d.era = c.era AND d.anchor >= c.closed_before
			UNION ALL
			SELECT v.cart, c.through FROM closes c
			  JOIN station_log_verdicts v ON v.station_uid = c.station_uid AND v.era = c.next_era AND v.m6_row = $2
			 WHERE COALESCE(v.cart, 0) <> 0)
		SELECT b.id, b.label, COALESCE(n.name, ''), b.payload_code, b.uop_remaining
		  FROM bins b LEFT JOIN nodes n ON n.id = b.node_id
		 WHERE b.status <> 'retired'
		   AND EXISTS (SELECT 1 FROM touched t WHERE t.bin_id = b.id
		         AND NOT EXISTS (SELECT 1 FROM bin_declarations p WHERE p.bin_id = b.id AND p.op = $1 AND p.id > t.through
		               AND NOT EXISTS (SELECT 1 FROM station_log_eras pc WHERE pc.station_uid = p.station_uid
		                     AND pc.era = p.era AND p.anchor >= pc.closed_before)))
		 ORDER BY b.id`, personsOp, RowFirstSinceClose)
	if err != nil {
		return nil, fmt.Errorf("read the bins an era close touched: %w", err)
	}
	defer rows.Close()
	var out []RestoredBin
	for rows.Next() {
		var b RestoredBin
		if err := rows.Scan(&b.ID, &b.Label, &b.Node, &b.PayloadCode, &b.UOP); err != nil {
			return nil, fmt.Errorf("read the bins an era close touched: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// EraClose is an era of a station's log Core closed: the era, the row it
// closed before, and when (EraCloses).
type EraClose struct {
	Era          int64
	ClosedBefore int64
	ClosedAt     time.Time
}

// EraCloses is each station's closed eras, oldest first, for the Stations
// page; a station with none is absent. One statement.
// PIN: TestRestore_EachCaseKeepsCoresCountAndListsItsBinsUntilCounted
// PIN: TestEdgesPage_TheLogLineNamesEachEraClose
func EraCloses(q querier) (map[string][]EraClose, error) {
	rows, err := q.Query(`SELECT station_uid, era, closed_before, closed_at FROM station_log_eras
		WHERE closed_before IS NOT NULL ORDER BY station_uid, era`)
	if err != nil {
		return nil, fmt.Errorf("read the era closes: %w", err)
	}
	defer rows.Close()
	out := map[string][]EraClose{}
	for rows.Next() {
		var (
			station string
			c       EraClose
		)
		if err := rows.Scan(&station, &c.Era, &c.ClosedBefore, &c.ClosedAt); err != nil {
			return nil, fmt.Errorf("read the era closes: %w", err)
		}
		out[station] = append(out[station], c)
	}
	return out, rows.Err()
}
