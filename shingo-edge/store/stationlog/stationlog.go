// Package stationlog is the Edge's log: one durable row for every counted read
// of a counter and for every change to a seat, keyed by era and a dense id
// within the era (station_log). A row is a kind and a body, the row's JSON,
// the pair it ships to Core as. A row is written in the transaction of the
// change it records, so the change and its row should land together or not
// at all. The bodies are bodies.go's.
// PIN: TestStationLog_AppendNumbersRowsDenselyWithinTheEra
package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
)

// Kind is a row's kind, the name it ships under.
type Kind string

// The kinds: those a writer of this build writes, and the cutover an upgrade's
// migration wrote. The start row's kind and body are the wire's
// (protocol.LogKindStart and LogStartBody), which Core reads.
const (
	// KindReading is one counted read of a counter (Reading).
	KindReading Kind = "reading"
	// KindDraw is one seat's share of a reading, as the count rule decided it
	// (Draw).
	KindDraw Kind = "draw"
	// KindTold is a cart word applied at a node, with its stamp (Told).
	KindTold Kind = "told"
	// KindSeatCreated and KindSeatDeleted are a seat's row made and taken away.
	KindSeatCreated Kind = "seat_created"
	KindSeatDeleted Kind = "seat_deleted"
	// KindBind and KindLeave are a cart put on and taken off a seat.
	KindBind  Kind = "bind"
	KindLeave Kind = "leave"
	// KindRelease is a RELEASE's count of the departing cart.
	KindRelease Kind = "release"
	// KindCapture is parts a RELEASE pulled to the lineside pile.
	KindCapture Kind = "capture"
	// KindPileDrain is parts drawn from the lineside pile.
	KindPileDrain Kind = "pile_drain"
	// KindCount is a count a person or Core gave the seat's cart.
	KindCount Kind = "count"
	// KindHoldCarried, KindHoldCleared and KindHoldDropped are a seat's hold
	// put on a cart, cleared by a person's count, or thrown away.
	KindHoldCarried Kind = "hold_carried"
	KindHoldCleared Kind = "hold_cleared"
	KindHoldDropped Kind = "hold_dropped"
	// KindStop and KindStopLifted are a seat's stop set and lifted.
	KindStop       Kind = "stop"
	KindStopLifted Kind = "stop_lifted"
	// KindCorrection is Core's correction of a seat as the Edge took it
	// (Correction, TakeCorrection).
	KindCorrection Kind = "correction"
	// KindCoreNotHeard and KindCoreHeard are the Edge losing and regaining
	// Core's heartbeat answers, once per change.
	KindCoreNotHeard Kind = "core_not_heard"
	KindCoreHeard    Kind = "core_heard"
	// KindCutover is where Core's count from the log starts for an Edge
	// upgraded from the bin-delta stream: written once, by the upgrade's
	// migration (store migration v72), carrying the deltas Core may lack.
	KindCutover Kind = "cutover"
	// KindWriteOff is a pile or a seat written off.
	KindWriteOff Kind = "write_off"
	// KindAct is a person's act, the wire's kind and body (protocol.LogAct), and
	// KindAnswer what Core answered it with. store/migration_v84.go's index on the
	// two carries them, frozen there.
	KindAct    Kind = protocol.LogKindAct
	KindAnswer Kind = "answer"
)

// DBTX is the database or a transaction; Append should run on the
// transaction of the change its row records.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Ref names a row: its era and its id within the era.
type Ref struct {
	Era int64 `json:"era"`
	ID  int64 `json:"id"`
}

// OrNil is the row for a body that may name none: nil for the zero Ref.
func (r Ref) OrNil() *Ref {
	if r == (Ref{}) {
		return nil
	}
	return &r
}

// After reports whether r is a later row than o: a later era, or in o's era a
// higher id.
func (r Ref) After(o Ref) bool { return r.Era > o.Era || (r.Era == o.Era && r.ID > o.ID) }

// FirstEra is the era of a log with no row. The eras count up from it, and the
// log holds no row below it: store migration v83 deletes those from before the
// log, and runs again at a start that finds one (its Verify).
// PIN: TestV83_ARunAfterTheHistoryCameBackDeletesItAgain
const FirstEra = 1

// liveEra is the log's newest era as a one-row table h(era): FirstEra for a
// log with no row. Its one parameter is FirstEra. appendSeatSQL, whose
// parameters are numbered, writes it out with ?3.
const liveEra = `(SELECT COALESCE(MAX(era), ?) AS era FROM station_log) h`

// TimeLayout is a row's time for display: UTC, nanoseconds always written, so
// a row's size does not move with the clock's trailing zeros.
const TimeLayout = "2006-01-02T15:04:05.000000000Z"

// Stamp is t in TimeLayout.
func Stamp(t time.Time) string { return t.UTC().Format(TimeLayout) }

// appendSQL writes a row in the log's newest era (liveEra), at the id after
// that era's highest: one statement, so the id is decided inside the write.
const appendSQL = `INSERT INTO station_log (era, id, kind, body)
	SELECT h.era, COALESCE((SELECT MAX(id) FROM station_log WHERE era = h.era), 0) + 1, ?, ?
	  FROM ` + liveEra + `
	RETURNING era, id`

// Append writes one row of kind with body encoded as JSON, in the log's newest
// era (FirstEra for a log with no row) at the id after its highest, and
// returns the row's key. One statement. A body that does not encode as a JSON
// object is refused: Core sets such a row aside.
// PIN: TestStationLog_ABodyIsAJSONObject
func Append(ex DBTX, kind Kind, body any) (Ref, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return Ref{}, fmt.Errorf("station log: encode %s: %w", kind, err)
	}
	if len(b) == 0 || b[0] != '{' {
		return Ref{}, fmt.Errorf("station log: %s's body %.40s is not a JSON object", kind, b)
	}
	var r Ref
	if err := ex.QueryRow(appendSQL, string(kind), string(b), FirstEra).Scan(&r.Era, &r.ID); err != nil {
		return Ref{}, fmt.Errorf("station log: append %s: %w", kind, err)
	}
	rung()
	return r, nil
}

// cartKindsSQL are the kinds whose rows can change the cart a seat holds
// closed, as SQL: the RELEASE that closes it, and the bind, leave, count, seat
// made and seat deleted that can end it. Each row of these kinds records the
// seat after it (Seat), so a seat's latest one says what it holds closed.
// store/migration_v70.go's index on them carries the same list, frozen there.
const cartKindsSQL = `'release', 'bind', 'leave', 'count', 'seat_created', 'seat_deleted'`

// latestCartRow selects cols (SQL over l) of the latest cart row of seat (SQL
// naming a process node's id): the row the seat's closed cart is read from.
// One lookup on idx_station_log_seat_cart; the unary plus keeps a column's
// affinity off the comparison, which would bar the index.
func latestCartRow(cols, seat string) string {
	return `(SELECT ` + cols + ` FROM station_log l
		WHERE l.kind IN (` + cartKindsSQL + `) AND json_extract(l.body, '$.seat') = +` + seat + `
		ORDER BY l.era DESC, l.id DESC LIMIT 1)`
}

// closedOf is the cart the log shows seat (SQL naming a process node's id)
// holding closed: the "after" of the seat's latest cart row, NULL for none.
func closedOf(seat string) string {
	return latestCartRow(`CASE WHEN json_extract(l.body, '$.after.closed') THEN json_extract(l.body, '$.after.cart') END`, seat)
}

// keptForClosed is true for station_log row d (SQL naming it) when a seat with
// no cart open reads a closed cart from it (ClosedCartSQL): the seat's latest
// cart row, holding a cart closed. Purge keeps it however old.
// PIN: TestStationLog_PurgeKeepsTheRowAClosedSeatReadsItsCartFrom
func keptForClosed(d string) string {
	seat := `json_extract(` + d + `.body, '$.seat')`
	return `COALESCE(` + d + `.kind IN (` + cartKindsSQL + `) AND json_extract(` + d + `.body, '$.after.closed')
		AND EXISTS (SELECT 1 FROM process_node_runtime_states s WHERE s.process_node_id = ` + seat + ` AND s.active_bin_id IS NULL)
		AND (` + d + `.era, ` + d + `.id) = ` + latestCartRow(`l.era, l.id`, seat) + `, 0)`
}

// ClosedCartSQL is the cart the seat of runtime row rt (SQL naming a
// process_node_runtime_states row) holds closed, NULL for none: none while it
// holds a cart open (active_bin_id), else what the log shows (closedOf). The
// closed state's one home is the log: a produce RELEASE's row (Release.Close)
// closes the cart, and the seat's next bind, leave or seat row, or a count
// naming that cart, ends it (afterClosedSQL).
// PIN: TestV70_UpDownUpKeepsEverySeatsClosedCart, TestArch_TheClosedCartHasOneReader
func ClosedCartSQL(rt string) string {
	return `(CASE WHEN ` + rt + `.active_bin_id IS NULL THEN ` + closedOf(rt+`.process_node_id`) + ` END)`
}

// afterClosedSQL is the cart seat s (its runtime row) holds closed once a row
// of kind ?1 with body ?2 is written about it: a RELEASE that closes (its
// cart, none for 0), none after a bind, a leave or a seat row, the closed cart
// but the one a count names, and otherwise what the log showed before.
var afterClosedSQL = `(CASE WHEN s.active_bin_id IS NOT NULL THEN NULL
		WHEN ?1 = 'release' AND json_extract(?2, '$.close') THEN NULLIF(json_extract(?2, '$.cart'), 0)
		WHEN ?1 IN ('bind', 'leave', 'seat_created', 'seat_deleted') THEN NULL
		WHEN ?1 = 'count' THEN NULLIF(` + closedOf("s.process_node_id") + `, json_extract(?2, '$.cart'))
		ELSE ` + closedOf("s.process_node_id") + ` END)`

// seatJSON is a seat's row as the fields a draw reads of it: the cart (the
// bound one, else the one a RELEASE closed), whether it is the closed one, its
// generation and told stamp, and the seat after (Seat). s is the runtime row.
var seatJSON = `'$.cart', COALESCE(s.active_bin_id, ` + ClosedCartSQL("s") + `),
	'$.closed', json(CASE WHEN ` + ClosedCartSQL("s") + ` IS NOT NULL THEN 'true' ELSE 'false' END),
	'$.gen', s.active_bin_epoch,
	'$.told', s.told_seq,
	'$.after', json_object(
		'cart', COALESCE(s.active_bin_id, ` + ClosedCartSQL("s") + `),
		'closed', json(CASE WHEN ` + ClosedCartSQL("s") + ` IS NOT NULL THEN 'true' ELSE 'false' END),
		'count', s.remaining_uop_cached,
		'held', s.pending_uop_delta,
		'held_part', s.pending_uop_payload,
		'stopped', json(CASE WHEN s.hold_stopped THEN 'true' ELSE 'false' END))`

// appendDrawSQL is appendSQL with the body's seat fields set from the seat's
// row (seatJSON), in the same statement.
var appendDrawSQL = `INSERT INTO station_log (era, id, kind, body)
	SELECT h.era, COALESCE((SELECT MAX(id) FROM station_log WHERE era = h.era), 0) + 1, ?,
	       json_set(?, ` + seatJSON + `)
	  FROM ` + liveEra + `
	  LEFT JOIN process_node_runtime_states s ON s.process_node_id = ?
	RETURNING era, id`

// AppendDraw writes d as a KindDraw row with its seat's cart, generation, told
// stamp and state after read from d.Seat's row in the same statement: what
// the seat holds once the draw's write has landed in the transaction. One
// statement.
func AppendDraw(ex DBTX, d Draw) (Ref, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return Ref{}, fmt.Errorf("station log: encode draw: %w", err)
	}
	var r Ref
	if err := ex.QueryRow(appendDrawSQL, string(KindDraw), string(b), FirstEra, d.Seat).Scan(&r.Era, &r.ID); err != nil {
		return Ref{}, fmt.Errorf("station log: append draw: %w", err)
	}
	rung()
	return r, nil
}

// appendSeatSQL is appendSQL with the seat as the row leaves it set in the
// body's "after" (Seat, with its told stamp) from its runtime row, in the same
// statement: null for a seat with no row (one deleted). Its closed cart is the
// one the row leaves (afterClosedSQL). Numbered parameters: kind, body, the
// first era, the seat.
var appendSeatSQL = `INSERT INTO station_log (era, id, kind, body)
	SELECT h.era, COALESCE((SELECT MAX(id) FROM station_log WHERE era = h.era), 0) + 1, ?1,
	       json_set(?2, '$.after', CASE WHEN s.process_node_id IS NULL THEN NULL ELSE json_object(
		'cart', COALESCE(s.active_bin_id, ` + afterClosedSQL + `),
		'closed', json(CASE WHEN ` + afterClosedSQL + ` IS NOT NULL THEN 'true' ELSE 'false' END),
		'count', s.remaining_uop_cached,
		'held', s.pending_uop_delta,
		'held_part', s.pending_uop_payload,
		'stopped', json(CASE WHEN s.hold_stopped THEN 'true' ELSE 'false' END),
		'told', s.told_seq) END)
	  FROM (SELECT COALESCE(MAX(era), ?3) AS era FROM station_log) h
	  LEFT JOIN process_node_runtime_states s ON s.process_node_id = ?4
	RETURNING era, id`

// AppendSeat writes a row of kind about seat (a process node's id) with body
// encoded as JSON and the seat as it stands in the transaction set in its
// "after": a seat writer's row, written after its write. One statement.
func AppendSeat(ex DBTX, kind Kind, seat int64, body any) (Ref, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return Ref{}, fmt.Errorf("station log: encode %s: %w", kind, err)
	}
	if len(b) == 0 || b[0] != '{' {
		return Ref{}, fmt.Errorf("station log: %s's body %.40s is not a JSON object", kind, b)
	}
	var r Ref
	if err := ex.QueryRow(appendSeatSQL, string(kind), string(b), FirstEra, seat).Scan(&r.Era, &r.ID); err != nil {
		return Ref{}, fmt.Errorf("station log: append %s: %w", kind, err)
	}
	rung()
	return r, nil
}

// Head is the log's newest row (its newest era's highest id); zero for a log
// with no row. One statement, on the primary key.
func Head(ex DBTX) (Ref, error) {
	var r Ref
	err := ex.QueryRow(`SELECT era, id FROM station_log ORDER BY era DESC, id DESC LIMIT 1`).Scan(&r.Era, &r.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return Ref{}, nil
	}
	if err != nil {
		return Ref{}, fmt.Errorf("station log: head: %w", err)
	}
	return r, nil
}
