// Package stationlog is Core's copy of each station's Edge log: the page apply
// (ApplyPage), which stores a page's rows in station_log above the station's
// applied row (station_log_applied) and sets aside in station_log_exceptions
// the rows it cannot store, with each cart-moving row judged (whoseParts) and its
// verdict stored, and each draw above the station's cutover row counted into
// its cart (countDraws) and each person's count declared at its row
// (declarePersons). No threshold is checked here.
package stationlog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// Row is a log row the apply stores: its id, its kind, its body (a JSON
// object), and the bytes received, kept should Postgres refuse the body.
type Row struct {
	ID   int64
	Kind string
	Body []byte
	Raw  []byte
}

// Aside is a row the apply sets aside: its place in the page, the kind it
// named ("" when the row could not be read), the bytes received, and why.
type Aside struct {
	ID     int64
	Kind   string
	Raw    []byte
	Reason string
}

// Page is a log page as the apply takes it (DecodePage): the station, the era,
// the first id, and every row of the page in id order, either to store (Rows)
// or to set aside (Aside). Its ids are First to First+Len()-1. Effects runs
// beside each change the apply makes to a cart's count what the deleted delta
// applier ran beside an applied delta; nil, as DecodePage leaves it, runs none.
// Persons declares each person's count the page stored (declarePersons); nil,
// as DecodePage leaves it, declares none. Absorbed records what a catch-up's
// split took as used (judgeOne); nil, as DecodePage leaves it, records none.
type Page struct {
	Station  string
	Era      int64
	First    int64
	Rows     []Row
	Aside    []Aside
	Effects  Effects
	Persons  PersonsCountDeclarer
	Absorbed AbsorptionRecorder
}

// Len is the number of rows the page carries, stored and set aside.
func (p Page) Len() int { return len(p.Rows) + len(p.Aside) }

// DecodePage reads a wire page for station (the envelope's): each row keyed by
// its place in the page, First plus its index. A row is set aside when it does
// not read as a protocol.LogRow, names another id than its place, names no
// kind, has a body that is not a JSON object, or is a start row with no mark.
// PIN: TestDecodePage_SetsAsideEachRowItCannotRead
func DecodePage(station string, p protocol.LogPage) Page {
	out := Page{Station: station, Era: p.Era, First: p.First}
	for i, raw := range p.Rows {
		id := p.First + int64(i)
		row, reason := decodeRow(id, raw)
		if reason != "" {
			out.Aside = append(out.Aside, Aside{ID: id, Kind: row.Kind, Raw: raw, Reason: reason})
			continue
		}
		out.Rows = append(out.Rows, Row{ID: id, Kind: row.Kind, Body: row.Body, Raw: raw})
	}
	return out
}

// decodeRow reads one row at place id; a reason says why it cannot be stored.
func decodeRow(id int64, raw json.RawMessage) (protocol.LogRow, string) {
	var row protocol.LogRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return protocol.LogRow{}, "the row is not a log row: " + err.Error()
	}
	switch body := bytes.TrimSpace(row.Body); {
	case row.ID != id:
		return row, fmt.Sprintf("its id is %d, its place in the page is %d", row.ID, id)
	case row.Kind == "":
		return row, "the row names no kind"
	case len(body) == 0 || body[0] != '{':
		return row, "the body is not a JSON object"
	}
	if row.Kind == protocol.LogKindStart {
		var start protocol.LogStartBody
		if err := json.Unmarshal(row.Body, &start); err != nil || start.Mark == "" {
			return row, "a start row with no mark"
		}
	}
	return row, ""
}

// Outcome is what an apply did with a page.
type Outcome string

// The outcomes. A live page is stored from the applied row plus one of its
// era, the station's own or one Core holds open (pageEra), and a history page
// by key; any other writes nothing.
const (
	// Stored: the page reached past the applied row with no gap; its rows
	// above the applied row are stored or set aside, the ones at or below it
	// (Core holds them) are skipped, and the applied row is its last.
	Stored Outcome = "stored"
	// Repeat: every row of the page is at or below the applied row of its
	// era, the station's own or one Core left: rows Core already holds.
	Repeat Outcome = "repeat"
	// Refused: the page is in an era Core holds no record of, or leaves a
	// gap (its first row is above the applied row plus one), or has rows past
	// the applied row of an era Core closed.
	Refused Outcome = "refused"
	// Empty: the page carries no row.
	Empty Outcome = "empty"
	// History: the page is in a history era (protocol.IsLogHistoryEra): its
	// rows are stored by key, a row Core holds is skipped, and the station's
	// era and applied row do not move.
	History Outcome = "history"
)

// Result is an apply's outcome, the era it was judged in (the page's, when
// Core left it; else the station's) and that era's applied row after it, and,
// for a stored page, the rows it set aside and the ids of the rows it stored
// in station_log (Stored; a row Core held is not one), in id order, the
// cutover row it took (Cutover, nil for none) and each change it made to a
// cart's count, in the order made.
type Result struct {
	Outcome Outcome
	Era     int64
	Applied int64
	Aside   []Aside
	Stored  []int64
	Cutover *Cutover
	Counted []Counted
}

// ApplyPage applies p in one transaction: the station's applied row locked for
// update first (helpers.LockStationForApplyTx, the lock order with moves),
// then the page judged in its era (pageEra), the station's own or one Core
// holds open; a page it cannot take there (judge) writes nothing. A live page
// is applied from the applied row plus one (Page.above): rows into station_log
// in id order, set-aside rows into station_log_exceptions, cart-moving rows
// judged and counted (judgeAndCount), and the era's applied row moved to its
// last id (setApplied); a history era's page is stored by key. A row Postgres
// refuses as data (SQLSTATE class 22) is set aside and the page applied again
// row by row. beforeCommit runs last; its error rolls back.
// PIN: TestApplyPage_ARepeatedPageIsANoOp
// PIN: TestApplyPage_APageNotAtAppliedPlusOneIsRefusedAndWritesNothing
// PIN: TestApplyPage_APageOverlappingTheAppliedRowAppliesFromItsNewRows
// PIN: TestScenario_StationLog_StaleAnswersAfterAnInboundStallRefuseAtMostOnePage
// PIN: TestApplyPage_AFailedPageWritesNothing
// PIN: TestApplyPage_ABadRowIsSetAsideAndTheRestApplies
// PIN: TestApplyPage_AHistoryPageIsAppliedByKey
// PIN: TestApplyPage_AnEraCoreHoldsOpenTakesPagesAtItsAppliedRow
func ApplyPage(db *sql.DB, p Page, beforeCommit func(*sql.Tx) error) (Result, error) {
	if p.Len() == 0 {
		return Result{Outcome: Empty}, nil
	}
	res, err := applyOnce(db, p, false, beforeCommit)
	if errors.Is(err, errDataRefused) {
		return applyOnce(db, p, true, beforeCommit)
	}
	return res, err
}

// errDataRefused is the batch insert refused as data: the page is applied
// again row by row.
var errDataRefused = errors.New("a row was refused as data")

// applyOnce is one transaction of ApplyPage; byRow inserts each row under its
// own savepoint and sets aside the ones Postgres refuses as data.
func applyOnce(db *sql.DB, p Page, byRow bool, beforeCommit func(*sql.Tx) error) (Result, error) {
	tx, err := db.Begin()
	if err != nil {
		return Result{}, fmt.Errorf("begin the page: %w", err)
	}
	defer tx.Rollback()
	a, err := helpers.LockStationForApplyTx(tx, p.Station)
	if err != nil {
		return Result{}, err
	}
	at, open, err := pageEra(tx, a, p.Era)
	if err != nil {
		return Result{}, err
	}
	out := judge(at, p)
	if out == Stored && !open {
		out = Refused
	}
	if out != Stored && out != History {
		return Result{Outcome: out, Era: at.Era, Applied: at.Applied}, nil
	}
	if out == Stored {
		p = p.above(at.Applied)
	}
	aside := p.Aside
	var stored []int64
	if byRow {
		var refused []Aside
		if stored, refused, err = insertRowByRow(tx, p); err != nil {
			return Result{}, err
		}
		aside = append(append([]Aside(nil), aside...), refused...)
	} else if stored, err = insertRows(tx, p.Station, p.Era, p.Rows); err != nil {
		return Result{}, err
	}
	if err := insertAside(tx, p.Station, p.Era, aside); err != nil {
		return Result{}, err
	}
	var (
		cut     *Cutover
		counted []Counted
	)
	if out == Stored {
		last := p.First + int64(p.Len()) - 1
		if cut, counted, err = judgeAndCount(tx, at, p, last, stored); err != nil {
			return Result{}, err
		}
		at.Applied = last
		if err := setApplied(tx, a, at); err != nil {
			return Result{}, err
		}
	}
	if beforeCommit != nil {
		if err := beforeCommit(tx); err != nil {
			return Result{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit the page: %w", err)
	}
	return Result{Outcome: out, Era: at.Era, Applied: at.Applied, Aside: aside, Stored: stored, Cutover: cut,
		Counted: counted}, nil
}

// judgeAndCount takes a cutover row among the rows a live page stored first
// (applyCutover), and places the counts made at Core while the station did not
// hear it (placeCounts), so the judging folds from both, then judges the
// rows (judgeRows), after marking the ones that are a counter's first count
// since the station's era closed (markFirstSinceClose), then counts into
// their carts the verdicts of the rows and of the waits they settled standing
// (countDraws), then declares each person's count among them (declarePersons),
// then folds each placed count's cart (recountPlaced). It returns the cutover
// row taken and every change to a cart's count, the carry's first.
func judgeAndCount(tx *sql.Tx, at helpers.StationApplied, p Page, last int64, stored []int64) (*Cutover, []Counted, error) {
	rows := storedRows(p.Rows, stored)
	cut, counted, err := applyCutover(tx, p.Station, p.Era, rows, p.Effects)
	if err != nil {
		return nil, nil, err
	}
	since, err := unheardSince(tx, p, rows)
	if err != nil {
		return nil, nil, err
	}
	placed, err := placeCounts(tx, p.Station, p.Era, last, since)
	if err != nil {
		return nil, nil, err
	}
	marked, err := markFirstSinceClose(tx, p.Station, p.Era, rows)
	if err != nil {
		return nil, nil, err
	}
	stood, err := judgeRows(tx, at, p.Era, last, rows, marked, p.Absorbed)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]verdictKey, 0, len(stored)+len(stood))
	for _, id := range stored {
		keys = append(keys, verdictKey{era: p.Era, id: id})
	}
	drawn, err := countDraws(tx, p.Station, append(keys, stood...), p.Effects)
	if err != nil {
		return nil, nil, err
	}
	persons, err := declarePersons(tx, p.Station, p.Era, rows, p.Persons)
	if err != nil {
		return nil, nil, err
	}
	recounted, err := recountPlaced(tx, p.Station, p.Era, last, placed)
	if err != nil {
		return nil, nil, err
	}
	return cut, slices.Concat(counted, drawn, persons, recounted), nil
}

// storedRows is the rows of a page the apply stored (ids, ascending): less
// the ones set aside, and a repeat of a row Core holds.
func storedRows(rows []Row, ids []int64) []Row {
	out := make([]Row, 0, len(ids))
	for _, r := range rows {
		if _, ok := slices.BinarySearch(ids, r.ID); ok {
			out = append(out, r)
		}
	}
	return out
}

// judge is the page against an era and its applied row (pageEra's): a page in
// a history era is applied by key, whatever the applied row; in the era, a
// page with no row above the applied row is a repeat, and one whose first row
// is at or below the applied row plus one is stored (from that row on,
// Page.above); any other is refused: a gap, or another era.
func judge(a helpers.StationApplied, p Page) Outcome {
	last := p.First + int64(p.Len()) - 1
	switch {
	case protocol.IsLogHistoryEra(p.Era):
		return History
	case p.Era != a.Era:
		return Refused
	case last <= a.Applied:
		return Repeat
	case p.First <= a.Applied+1:
		return Stored
	default:
		return Refused
	}
}

// above is p from row applied+1 on: its rows and set-aside rows at or below
// applied dropped, so the apply neither stores nor judges nor counts again a
// row Core holds, stored or set aside or since purged. A page that starts
// above applied is p itself. p's slices are not changed.
// PIN: TestApplyPage_APageOverlappingTheAppliedRowAppliesFromItsNewRows
func (p Page) above(applied int64) Page {
	if p.First > applied {
		return p
	}
	p.First = applied + 1
	p.Rows = slices.DeleteFunc(slices.Clone(p.Rows), func(r Row) bool { return r.ID <= applied })
	p.Aside = slices.DeleteFunc(slices.Clone(p.Aside), func(a Aside) bool { return a.ID <= applied })
	return p
}

// insertRows is the rows in one statement, in id order, and the ids it
// stored; a repeat of a row Core holds is skipped by key. Refused as data, it
// returns errDataRefused.
func insertRows(tx *sql.Tx, station string, era int64, rows []Row) ([]int64, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids, kinds, bodies := make([]int64, len(rows)), make([]string, len(rows)), make([]string, len(rows))
	for i, r := range rows {
		ids[i], kinds[i], bodies[i] = r.ID, r.Kind, string(r.Body)
	}
	rs, err := tx.Query(`INSERT INTO station_log (station_uid, era, id, kind, body)
		SELECT $1, $2, r.id, r.kind, r.body::jsonb
		  FROM unnest($3::bigint[], $4::text[], $5::text[]) AS r(id, kind, body)
		 ORDER BY r.id
		ON CONFLICT (station_uid, era, id) DO NOTHING RETURNING id`, station, era, ids, kinds, bodies)
	var stored []int64
	if err == nil {
		stored, err = sortedIDs(rs)
	}
	if isDataError(err) {
		return nil, errDataRefused
	}
	if err != nil {
		return nil, fmt.Errorf("store station %s's rows: %w", station, err)
	}
	return stored, nil
}

// sortedIDs reads rs's one bigint column in ascending order and closes it.
func sortedIDs(rs *sql.Rows) ([]int64, error) {
	defer rs.Close()
	var ids []int64
	for rs.Next() {
		var id int64
		if err := rs.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, rs.Err()
}

// insertRowByRow stores each row under its own savepoint and returns the ids
// it stored and the rows Postgres refused as data, set aside with its error.
func insertRowByRow(tx *sql.Tx, p Page) ([]int64, []Aside, error) {
	var stored []int64
	var refused []Aside
	for _, r := range p.Rows {
		if _, err := tx.Exec(`SAVEPOINT station_log_row`); err != nil {
			return nil, nil, fmt.Errorf("store station %s's row %d: %w", p.Station, r.ID, err)
		}
		res, err := tx.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, $2, $3, $4, $5::text::jsonb)
			ON CONFLICT (station_uid, era, id) DO NOTHING`, p.Station, p.Era, r.ID, r.Kind, string(r.Body))
		if isDataError(err) {
			if _, rerr := tx.Exec(`ROLLBACK TO SAVEPOINT station_log_row`); rerr != nil {
				return nil, nil, fmt.Errorf("store station %s's row %d: %w", p.Station, r.ID, rerr)
			}
			refused = append(refused, Aside{ID: r.ID, Kind: r.Kind, Raw: r.Raw, Reason: "Postgres refused the body: " + err.Error()})
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("store station %s's row %d: %w", p.Station, r.ID, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			stored = append(stored, r.ID)
		}
	}
	return stored, refused, nil
}

// insertAside is the set-aside rows in one statement; a repeat is skipped by
// key.
func insertAside(tx *sql.Tx, station string, era int64, aside []Aside) error {
	if len(aside) == 0 {
		return nil
	}
	ids, kinds, raws, reasons := make([]int64, len(aside)), make([]string, len(aside)), make([][]byte, len(aside)),
		make([]string, len(aside))
	for i, a := range aside {
		ids[i], kinds[i], raws[i], reasons[i] = a.ID, a.Kind, a.Raw, a.Reason
	}
	if _, err := tx.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason)
		SELECT $1, $2, r.id, r.kind, r.raw, r.reason
		  FROM unnest($3::bigint[], $4::text[], $5::bytea[], $6::text[]) AS r(id, kind, raw, reason)
		 ORDER BY r.id
		ON CONFLICT (station_uid, era, id) DO NOTHING`, station, era, ids, kinds, raws, reasons); err != nil {
		return fmt.Errorf("set aside station %s's rows: %w", station, err)
	}
	return nil
}

// isDataError reports a Postgres data exception (SQLSTATE class 22): the
// value refused, not the connection or the transaction.
func isDataError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && len(pgErr.Code) == 5 && pgErr.Code[:2] == "22"
}

// PurgeOld deletes the log rows and the set-aside rows Core stored before
// keepDays ago, but the rows a seat's closed cart is read from (HoldsClosed),
// however old: the seat's latest cart row while it holds a cart closed, and
// the RELEASE that closed that cart; and every cutover row, where its
// station's count from the log starts (countDraws). Two statements.
// PIN: TestStationLog_PurgeKeepsTheLastDays, TestSeatRepair_AClosedCartOutlivesTheCopysPurge
// PIN: TestCount_TheCutoverRowOutlivesThePurge
func PurgeOld(db *sql.DB, keepDays int, now time.Time) (int64, error) {
	cutoff := now.UTC().AddDate(0, 0, -keepDays)
	var purged int64
	for _, q := range []string{
		`WITH latest AS (
			SELECT DISTINCT ON (station_uid, body->'seat') station_uid, era, id, body->'seat' AS seat, body->'after' AS after
			  FROM station_log WHERE kind IN (` + cartKinds + `)
			 ORDER BY station_uid, body->'seat', era DESC, id DESC),
		held AS (
			SELECT station_uid, era, id FROM latest WHERE after->'closed' = 'true'::jsonb
			UNION ALL
			SELECT r.station_uid, r.era, r.id FROM latest c, LATERAL (
				SELECT l.station_uid, l.era, l.id FROM station_log l
				 WHERE l.station_uid = c.station_uid AND (l.era, l.id) <= (c.era, c.id) AND l.kind = 'release'
				   AND l.body->'seat' = c.seat AND l.body->'close' = 'true'::jsonb AND l.body->'cart' = c.after->'cart'
				 ORDER BY l.era DESC, l.id DESC LIMIT 1) r
			 WHERE c.after->'closed' = 'true'::jsonb)
		DELETE FROM station_log d WHERE d.applied_at < $1 AND d.kind <> '` + KindCutover + `'
		   AND NOT EXISTS (SELECT 1 FROM held h WHERE h.station_uid = d.station_uid AND h.era = d.era AND h.id = d.id)`,
		`DELETE FROM station_log_exceptions WHERE set_aside_at < $1`,
	} {
		res, err := db.Exec(q, cutoff)
		if err != nil {
			return purged, fmt.Errorf("purge old station log rows: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return purged, fmt.Errorf("purge old station log rows: %w", err)
		}
		purged += n
	}
	return purged, nil
}

// cartKinds are the Edge's row kinds that can change the cart a seat holds
// closed (shingo-edge stationlog.ClosedCartSQL): the RELEASE that closes it,
// and the bind, leave, count, seat made and seat deleted that can end it.
const cartKinds = `'release', 'bind', 'leave', 'count', 'seat_created', 'seat_deleted'`

// HoldsClosed reports whether station's log, as Core's copy holds it, shows
// cart binID closed at node (the Edge's name for nodeID): a RELEASE closing it
// there since its latest placement onto nodeID for the station (the era and
// applied row the placement recorded bound the scan), and that seat's latest
// cart row since still holding it closed. False where the copy has no such
// row: not applied yet, or the cart placed there with no station row (PurgeOld
// keeps both rows while the seat holds the cart closed). One statement.
// PIN: TestSeatRepair_TheClosedCartIsReadFromTheStationsLog
func HoldsClosed(q helpers.QueryRower, station, node string, nodeID, binID int64) (bool, error) {
	var closed bool
	err := q.QueryRow(`WITH arrived AS (
			SELECT to_era AS era, to_applied AS id FROM bin_placements
			 WHERE bin_id = $3 AND to_node_id = $4 AND to_station_uid = $1 AND to_era IS NOT NULL
			 ORDER BY seq DESC LIMIT 1),
		released AS (
			SELECT l.era, l.id, l.body->'seat' AS seat FROM station_log l, arrived a
			 WHERE l.station_uid = $1 AND (l.era, l.id) > (a.era, a.id) AND l.kind = 'release'
			   AND l.body->>'node' = $2 AND l.body->'close' = 'true'::jsonb AND l.body->'cart' = to_jsonb($3::bigint)
			 ORDER BY l.era DESC, l.id DESC LIMIT 1)
		SELECT COALESCE((
			SELECT b.body->'after'->'closed' = 'true'::jsonb AND b.body->'after'->'cart' = to_jsonb($3::bigint)
			  FROM station_log b, released r
			 WHERE b.station_uid = $1 AND (b.era, b.id) >= (r.era, r.id) AND b.body->'seat' = r.seat
			   AND b.kind IN (`+cartKinds+`)
			 ORDER BY b.era DESC, b.id DESC LIMIT 1), false)`, station, node, binID, nodeID).Scan(&closed)
	if err != nil {
		return false, fmt.Errorf("read station %s's closed cart at %s: %w", station, node, err)
	}
	return closed, nil
}
