package counters

// line_counters.go — the counters (line_counters), two kinds in one table. A
// process has at most one production counter, the line's record of parts made:
// the row with a point, the number the station's log knows it by. A station
// counter clicks once per assembly where the part leaves the cart, counting the
// positions bound to it in place of the production counter. It may read a second
// tag (tag_name_2, '' for none) and counts the sum of the two: a station with
// two fixtures, one per hand, of which one runs at a time. Each tag keeps its
// own reading and its own publishing. A row's process says which style it
// counts under, and whether it counts (processes.counter_enabled).

import (
	"database/sql"
	"errors"
	"time"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
	"shingoedge/store/stationlog"
)

// LineCounter is one line_counters row, of either kind.
type LineCounter struct {
	ID             int64      `json:"id"`
	ProcessID      int64      `json:"process_id"`
	Label          string     `json:"label"`
	PLCName        string     `json:"plc_name"`
	TagName        string     `json:"tag_name"`
	LastCount      int64      `json:"last_count"`
	LastPollAt     *time.Time `json:"last_poll_at,omitempty"`
	WarlinkManaged bool       `json:"warlink_managed"`
	// The second tag ('' for none), with its own reading and publishing.
	TagName2        string     `json:"tag_name_2"`
	LastCount2      int64      `json:"last_count_2"`
	LastPollAt2     *time.Time `json:"last_poll_at_2,omitempty"`
	WarlinkManaged2 bool       `json:"warlink_managed_2"`
	// DeepestRunOut is the deepest of the counter's recent run-outs on these
	// tags (SetDeepestRunOut), 0 before the first.
	DeepestRunOut int64 `json:"-"`

	// Point is a production counter's number in the station's log, 0 for a
	// station counter, which the log knows by ID.
	Point int64 `json:"-"`
	// LastPartAt is the engine's clock at a production counter's last read that
	// counted a part (nil until one); LastPollAt also moves on a read that
	// counts none. The idle rule reads it.
	LastPartAt *time.Time `json:"-"`
	// StyleID is the process's running style, 0 for none: what a stroke counts
	// under when the PLC's part says nothing. The poll's list and the
	// production counters' carry it.
	StyleID int64 `json:"-"`
}

// Tags is the counter's tags, the first first: one, or two when it reads a
// second.
func (c LineCounter) Tags() []string {
	if c.TagName2 == "" {
		return []string{c.TagName}
	}
	return []string{c.TagName, c.TagName2}
}

// Name is the counter as another row names it: its label, else its tags joined
// with " + " (the counter counts their sum). The station strip's name and the
// position-removal warning's; the page's own copy is StationCard.nameOf
// (station-card.js).
func (c LineCounter) Name() string {
	if c.Label != "" {
		return c.Label
	}
	if c.TagName2 == "" {
		return c.TagName
	}
	return c.TagName + " + " + c.TagName2
}

const lineCounterCols = `lc.id, lc.process_id, lc.label, lc.plc_name, lc.tag_name, lc.last_count,
	COALESCE(lc.last_poll_at, ''), lc.warlink_managed,
	lc.tag_name_2, lc.last_count_2, COALESCE(lc.last_poll_at_2, ''), lc.warlink_managed_2, lc.deepest_run_out,
	COALESCE(lc.point, 0), COALESCE(lc.last_part_at, '')`

func scanLineCounter(sc interface{ Scan(...any) error }, extra ...any) (LineCounter, error) {
	var c LineCounter
	var polled, polled2, part string
	dest := append([]any{&c.ID, &c.ProcessID, &c.Label, &c.PLCName, &c.TagName, &c.LastCount, &polled, &c.WarlinkManaged,
		&c.TagName2, &c.LastCount2, &polled2, &c.WarlinkManaged2, &c.DeepestRunOut, &c.Point, &part}, extra...)
	if err := sc.Scan(dest...); err != nil {
		return c, err
	}
	c.LastPollAt = helpers.ScanTimePtr(sql.NullString{String: polled, Valid: polled != ""})
	c.LastPollAt2 = helpers.ScanTimePtr(sql.NullString{String: polled2, Valid: polled2 != ""})
	c.LastPartAt = helpers.ScanTimePtr(sql.NullString{String: part, Valid: part != ""})
	return c, nil
}

// oneCounter is the counter where picks, (nil, nil) for none.
func oneCounter(db DBTX, where string, args ...any) (*LineCounter, error) {
	c, err := scanLineCounter(db.QueryRow(`SELECT `+lineCounterCols+` FROM line_counters lc WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// countersWithStyle is the counters query picks, each with its process's
// running style (query selects lineCounterCols, then it).
func countersWithStyle(db DBTX, query string) ([]LineCounter, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LineCounter
	for rows.Next() {
		var style int64
		c, err := scanLineCounter(rows, &style)
		if err != nil {
			return nil, err
		}
		c.StyleID = style
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateLineCounter inserts a station counter, unread, reading tagName and
// tagName2 ("" for none) on PLC plcName.
func CreateLineCounter(db *sql.DB, processID int64, label, plcName, tagName, tagName2 string) (int64, error) {
	res, err := db.Exec(`INSERT INTO line_counters (process_id, label, plc_name, tag_name, tag_name_2) VALUES (?, ?, ?, ?, ?)`,
		processID, label, plcName, tagName, tagName2)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetLineCounter returns one station counter, or (nil, nil) when there is
// none: a production counter's row is not one.
// PIN: TestStationCounterDoors_AProductionCounterIsNotOne (shingo-edge engine)
func GetLineCounter(db *sql.DB, id int64) (*LineCounter, error) {
	return oneCounter(db, `lc.id = ? AND lc.point IS NULL`, id)
}

// ProductionCounter is the process's production counter, or (nil, nil) for a
// process that names none.
func ProductionCounter(db DBTX, processID int64) (*LineCounter, error) {
	return oneCounter(db, `lc.process_id = ? AND lc.point IS NOT NULL`, processID)
}

// ErrTaken is a process made on a counter tag another counts on: one tag is one
// line's strokes. A person's to fix.
var ErrTaken = errors.New("another process already counts on that tag")

// SetProductionCounter points the process's production counter at a PLC and
// tag, making it on the first. Blank names leave its row, and so its number,
// for the tag it is given next. What a move does to its reading is
// RepointLineCounter's.
func SetProductionCounter(db DBTX, processID int64, plcName, tagName string) error {
	c, err := ProductionCounter(db, processID)
	if err != nil {
		return err
	}
	if c != nil {
		same := c.PLCName == plcName && c.TagName == tagName
		return RepointLineCounter(db, c.ID, "", plcName, tagName, "", same && c.WarlinkManaged, false)
	}
	if plcName == "" && tagName == "" {
		return nil
	}
	// Its point is the row's own id, which AUTOINCREMENT gives once: the
	// sequence stands above every point too (Edge v85).
	// PIN: TestV85_ANewCounterTakesNoOldNumber (shingo-edge store)
	_, err = db.Exec(`INSERT INTO line_counters (process_id, plc_name, tag_name, point)
		VALUES (?, ?, ?, COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'line_counters'), 0) + 1)`, processID, plcName, tagName)
	return err
}

// ListProductionCounters returns each live process's production counter that
// names a tag, switched off or not, with the process's running style: the cell
// catalog the Edge sends Core. A counter switched off is still a cell (liveness
// is a separate signal).
func ListProductionCounters(db *sql.DB) ([]LineCounter, error) {
	return countersWithStyle(db, `SELECT `+lineCounterCols+`, COALESCE(p.active_style_id, 0)
		FROM line_counters lc JOIN processes p ON p.id = lc.process_id AND p.deleted_at IS NULL
		WHERE lc.point IS NOT NULL AND lc.tag_name <> ''
		ORDER BY lc.plc_name, lc.tag_name`)
}

// ListLineCounters returns a process's station counters, by id.
func ListLineCounters(db *sql.DB, processID int64) ([]LineCounter, error) {
	rows, err := db.Query(`SELECT `+lineCounterCols+` FROM line_counters lc
		WHERE lc.process_id = ? AND lc.point IS NULL ORDER BY lc.id`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LineCounter
	for rows.Next() {
		c, err := scanLineCounter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListPolledLineCounters returns the counters the poll reads: those of each
// live process whose production counter names a tag and is switched on, with a
// running style, each with that style. The production counters come first: a
// station's strokes are judged against its line's.
func ListPolledLineCounters(db *sql.DB) ([]LineCounter, error) {
	return countersWithStyle(db, `SELECT `+lineCounterCols+`, p.active_style_id
		FROM line_counters lc
		JOIN processes p ON p.id = lc.process_id
		JOIN line_counters made ON made.process_id = p.id AND made.point IS NOT NULL
		WHERE p.counter_enabled = 1 AND p.active_style_id IS NOT NULL AND p.deleted_at IS NULL
		  AND made.plc_name <> '' AND made.tag_name <> ''
		ORDER BY lc.point IS NULL, CASE WHEN lc.point IS NULL THEN '' ELSE lc.plc_name END,
			CASE WHEN lc.point IS NULL THEN '' ELSE lc.tag_name END, lc.id`)
}

// UpdateLineCounterRead writes a read the poll counted (or seeded) from, of
// the counter's first tag (second false) or its second: that tag's count and
// poll time, only while the row still reads that tag where the pass listed it.
// A re-point since then made it unread, and the old tag's count would mark it
// read, so the next pass would charge the new tag's whole running total. A
// production counter's read of parts also stamps its last part, and records
// reading, the read's row in the log, as its newest counted one, in the same
// statement. Reports whether it wrote; no write, no emit. at is the engine's
// clock, as the idle rule that reads it is.
// PIN: TestPoll_RepointMidPassKeepsTheSeed (shingo-edge plc)
// PIN: TestCatidMonitor_RunsOnTheEnginesClock (shingo-edge engine)
// PIN: TestCountedReads_AProcessThatNeverCountedReadsNoLog
func UpdateLineCounterRead(db DBTX, id int64, plcName, tagName string, second bool, count int64, at time.Time, parts bool, reading stationlog.Ref) (bool, error) {
	q := `UPDATE line_counters SET last_count = ?1, last_poll_at = ?2,
		last_part_at = CASE WHEN ?6 AND point IS NOT NULL THEN ?2 ELSE last_part_at END,
		last_counted_era = CASE WHEN ?6 AND point IS NOT NULL THEN ?7 ELSE last_counted_era END,
		last_counted_id = CASE WHEN ?6 AND point IS NOT NULL THEN ?8 ELSE last_counted_id END
		WHERE id = ?3 AND plc_name = ?4 AND tag_name = ?5`
	args := []any{count, at.UTC().Format(helpers.TimeLayout), id, plcName, tagName, parts, reading.Era, reading.ID}
	if second {
		q = `UPDATE line_counters SET last_count_2 = ?1, last_poll_at_2 = ?2
		WHERE id = ?3 AND plc_name = ?4 AND tag_name_2 = ?5 AND tag_name_2 <> ''`
		args = args[:5]
	}
	res, err := db.Exec(q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetDeepestRunOut stores a station counter's deepest recent run-out: the
// production strokes counted between two of its clicks, a cart's last parts in
// the line, past which it reads as stopped. Which strokes and which run-outs
// is the engine's (stationsJudged, runOuts).
// PIN: TestHealth_TheDeepestRunOutOutlastsARestart
func SetDeepestRunOut(db DBTX, id, strokes int64) error {
	_, err := db.Exec(`UPDATE line_counters SET deepest_run_out = ? WHERE id = ?`, strokes, id)
	return err
}

// LineCounterByTag returns the counter of either kind reading plc/tag, as its
// first tag or its second, or nil. A production counter comes before a station
// counter on the same tag, which the doors refuse.
func LineCounterByTag(db DBTX, plcName, tagName string) (*LineCounter, error) {
	return oneCounter(db, `lc.plc_name = ? AND (lc.tag_name = ? OR (lc.tag_name_2 = ? AND lc.tag_name_2 <> ''))
		ORDER BY lc.point IS NULL, lc.id LIMIT 1`, plcName, tagName, tagName)
}

// RenameLineCounter sets a station counter's label.
func RenameLineCounter(db *sql.DB, id int64, label string) error {
	_, err := db.Exec(`UPDATE line_counters SET label = ? WHERE id = ?`, label, id)
	return err
}

// RepointLineCounter sets a counter's label, its PLC and its two tags (tagName2
// "" for none). A tag that changes, or whose PLC does, is unread again (its
// last poll NULL): the new tag's running total is unrelated to the count stored
// for the old, so its first read seeds instead of charging the difference. A
// tag that stays keeps its reading. The newest counted reading was the old
// tag's, so with it goes what it answers for (stationlog.LastCounted), and the
// deepest run-out starts again at 0. Each tag's WarLink publishing is recorded
// as managed or not. SQLite evaluates every SET right-hand side against the row
// as it was, so each CASE compares the old names.
// PIN: TestCountedReads_ARepointedCounterDoesNotAnswerForItsOldTag
func RepointLineCounter(db DBTX, id int64, label, plcName, tagName, tagName2 string, managed, managed2 bool) error {
	const first, second = `plc_name = ?2 AND tag_name = ?3`, `plc_name = ?2 AND tag_name_2 = ?4 AND tag_name_2 <> ''`
	_, err := db.Exec(`UPDATE line_counters SET label = ?1, plc_name = ?2,
		last_count = CASE WHEN `+first+` THEN last_count ELSE 0 END,
		last_poll_at = CASE WHEN `+first+` THEN last_poll_at END,
		last_counted_era = CASE WHEN `+first+` THEN last_counted_era END,
		last_counted_id = CASE WHEN `+first+` THEN last_counted_id END,
		tag_name = ?3, warlink_managed = ?5,
		last_count_2 = CASE WHEN `+second+` THEN last_count_2 ELSE 0 END,
		last_poll_at_2 = CASE WHEN `+second+` THEN last_poll_at_2 END,
		tag_name_2 = ?4, warlink_managed_2 = ?6, deepest_run_out = 0
		WHERE id = ?7`, label, plcName, tagName, tagName2, managed, managed2 && tagName2 != "", id)
	return err
}

// SetLineCounterManaged records whether the Edge enabled the publishing of
// the counter's first tag (second false) or its second.
func SetLineCounterManaged(db *sql.DB, id int64, second, managed bool) error {
	q := `UPDATE line_counters SET warlink_managed = ? WHERE id = ?`
	if second {
		q = `UPDATE line_counters SET warlink_managed_2 = ? WHERE id = ?`
	}
	_, err := db.Exec(q, managed, id)
	return err
}

// DeleteLineCounter deletes a counter and unbinds its positions, in
// one transaction: no binding is left to read as unbound by accident. It
// reports how many positions it unbound; the store's wrapper publishes the
// node generation (processes.BumpNodeGeneration) when that is any.
func DeleteLineCounter(db *sql.DB, id int64) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE process_nodes SET line_counter_id = NULL WHERE line_counter_id = ?`, id)
	if err != nil {
		return 0, err
	}
	unbound, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM line_counters WHERE id = ?`, id); err != nil {
		return 0, err
	}
	return unbound, tx.Commit()
}

// NodeCounter is one binding: a position and the station counter it is
// counted at (nil: the production counter).
type NodeCounter = domain.NodeCounter

// execer is *sql.DB or *sql.Tx: SetNodeLineCounter runs alone or inside the
// many-binding write's transaction (store.DB.SetNodeLineCounters).
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// SetNodeLineCounter binds a position to a station counter (nil unbinds it).
// The rules are the engine's (SetCountedAt); this is the write. It reports
// whether the binding changed; the store's wrapper publishes the node
// generation (processes.BumpNodeGeneration) when it did.
func SetNodeLineCounter(db execer, nodeID int64, counterID *int64) (bool, error) {
	res, err := db.Exec(`UPDATE process_nodes SET line_counter_id = ? WHERE id = ? AND line_counter_id IS NOT ?`,
		counterID, nodeID, counterID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
