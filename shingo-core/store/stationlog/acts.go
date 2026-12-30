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

// acts.go: what Core knows of each act of a station's log (station_acts), a
// person's press as a row of it (protocol/acts.go). A page opens the acts it
// stored (openActs), the station's list says which wait (TakeActs), and
// shingocore/acts runs an act that is both, one at a time, after each one before
// it that it waits for (NextAct), and closes it once (CloseAct). The request is
// the log row's body; no copy of it is kept here.

// unreadSentence is what a person is told of an act whose row Core has passed
// and could not read or keep.
const unreadSentence = "Core could not read this press. Press again."

// ActTries is how often Core tries an act before it gives the act up.
// ActGivenBack is how often a try the connection failed is taken back
// (GiveBackActTry) before the act is given up all the same: about a quarter of an
// hour, at a try with each of the station's lists.
const (
	ActTries     = 3
	ActGivenBack = 15
)

// gaveUpSQL says act a was tried, or its try taken back, to the last. It should
// read as the partial index idx_station_acts_given_up does, which serves no bound
// number.
// PIN: TestCountGivenUp_ReadsItsIndex
var gaveUpSQL = fmt.Sprintf(`(a.tries >= %d OR a.given_back >= %d)`, ActTries, ActGivenBack)

// ErrActClosed is what CloseAct answers for an act no longer open at the row it
// was run at: it was closed, or its row has moved.
var ErrActClosed = errors.New("the act is no longer open at its row")

// openActs opens the act of each act row among a page's counted rows: stored at
// its row, and not yet listed, so none runs before the page's own list is taken
// (TakeActs). An act that came again at a later row, as a re-keyed log brings
// it, moves there; a closed one stays closed. A row whose body is no act is set
// aside (unread), and so is one whose act the database refuses (rowSteps.run).
// One statement an act.
// PIN: TestOpenActs_APageOpensItsActsAndSetsAsideTheOnesItCannot
func openActs(tx *sql.Tx, station string, era int64, rows []Row, s *rowSteps) error {
	for _, r := range rows {
		if r.Kind != protocol.LogKindAct {
			continue
		}
		var a protocol.LogAct
		if err := json.Unmarshal(r.Body, &a); err != nil || a.Act == "" || a.Kind == "" {
			if err == nil {
				err = errors.New("the act names no uuid or no kind")
			}
			s.unread(era, r, err)
			continue
		}
		if _, err := s.run(verdictKey{era, r.ID}, r.Kind, atAct, func() error {
			return putActs(tx, station, []protocol.LogActWait{{Act: a.Act, Kind: a.Kind, Era: era, Row: r.ID, Bin: a.Bin}}, true)
		}); err != nil {
			return err
		}
	}
	return nil
}

// putActs writes acts at their rows: stored, as a page brought the rows, or else
// as a list named them. An act stored waits for a list again, though one named
// it before its row came; one listed at another row than Core stored it at
// waits for its row there. A closed act is left as it is. One statement.
func putActs(tx *sql.Tx, station string, acts []protocol.LogActWait, stored bool) error {
	n := len(acts)
	ids, kinds, eras, at, carts := make([]string, n), make([]string, n), make([]int64, n), make([]int64, n), make([]int64, n)
	for i, a := range acts {
		ids[i], kinds[i], eras[i], at[i], carts[i] = a.Act, a.Kind, a.Era, a.Row, a.Bin
	}
	if _, err := tx.Exec(`INSERT INTO station_acts AS a (station_uid, act, kind, era, row_id, bin_id, listed_at, stored_at)
		SELECT $1, n.act, n.kind, n.era, n.row_id, n.bin_id, CASE WHEN NOT $7 THEN now() END, CASE WHEN $7 THEN now() END
		  FROM unnest($2::text[], $3::text[], $4::bigint[], $5::bigint[], $6::bigint[]) AS n(act, kind, era, row_id, bin_id)
		ON CONFLICT (station_uid, act) DO UPDATE SET kind = EXCLUDED.kind, era = EXCLUDED.era, row_id = EXCLUDED.row_id,
		       bin_id = EXCLUDED.bin_id, listed_at = EXCLUDED.listed_at, stored_at = COALESCE(EXCLUDED.stored_at,
		       CASE WHEN (a.era, a.row_id) = (EXCLUDED.era, EXCLUDED.row_id) THEN a.stored_at END)
		 WHERE a.closed_at IS NULL`,
		station, ids, kinds, eras, at, carts, stored); err != nil {
		return fmt.Errorf("keep station %s's acts: %w", station, err)
	}
	return nil
}

// heldAct is an act as Core holds it when a list comes: its row, and whether it
// is closed, its answer is to go (due), it was listed at that row, and it has its
// row here.
type heldAct struct {
	verdictKey
	closed, due, listed, stored bool
}

// TakeActs takes a station's list of the acts that wait (l), read after its rows
// were, by act:
//   - named and closed every ago or more: again, for its answer to be sent once
//     more. Until then its first sending is on its way;
//   - named and closed unrun: again at once, for it was sent no answer;
//   - named, and unknown here, not listed yet, or moved to a later row: listed;
//   - named, its row not stored, though Core has applied the log past it: closed
//     as one Core could not read, its first answer still to be sent (passed);
//   - open, at or below the list's row, and not named: closed, with nothing run
//     and nothing sent. An act above the list's row is none of its business.
//
// One statement for a list that changes nothing, and up to three more in one
// transaction.
// PIN: TestTakeActs_WhatAListDoesWithEachAct
// PIN: TestTakeActs_AnOldListEndsNoNewerPress
// PIN: TestTakeActs_ARestoredEdgesPresses
func TakeActs(db *sql.DB, station string, l protocol.LogActs, every time.Duration) (passed, again []string, err error) {
	held, err := heldActs(db, station, l, every)
	if err != nil {
		return nil, nil, err
	}
	var (
		list         []protocol.LogActWait
		gone, unread []string
	)
	named := map[string]bool{}
	for _, w := range l.Acts {
		h, known := held[w.Act]
		at := verdictKey{w.Era, w.Row}
		switch {
		case named[w.Act]:
			continue
		case h.closed:
			if h.due {
				again = append(again, w.Act)
			}
		case !known || !h.listed || at.above(h.verdictKey):
			list = append(list, w)
		}
		named[w.Act] = true
		if !h.closed && (!h.stored || at.above(h.verdictKey)) {
			unread = append(unread, w.Act)
		}
	}
	for act, h := range held {
		if !h.closed && !named[act] && !h.above(verdictKey{l.Era, l.Row}) {
			gone = append(gone, act)
		}
	}
	if len(list)+len(gone)+len(unread) == 0 {
		return nil, again, nil
	}
	passed, err = changeActs(db, station, list, gone, unread)
	if err != nil {
		return nil, nil, err
	}
	return passed, again, nil
}

// heldActs is every act of station Core holds open, and each act l names, by
// uuid. every is read against Postgres's clock, which stamps closed_at. One
// statement.
func heldActs(q querier, station string, l protocol.LogActs, every time.Duration) (map[string]heldAct, error) {
	named := make([]string, len(l.Acts))
	for i, w := range l.Acts {
		named[i] = w.Act
	}
	rows, err := q.Query(`SELECT act, era, row_id, closed_at IS NOT NULL,
		       closed_at IS NOT NULL AND (status IS NULL OR closed_at <= now() - make_interval(secs => $3)),
		       listed_at IS NOT NULL, stored_at IS NOT NULL
		  FROM station_acts WHERE station_uid = $1 AND (closed_at IS NULL OR act = ANY($2::text[]))`, station, named, every.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read station %s's acts: %w", station, err)
	}
	defer rows.Close()
	held := map[string]heldAct{}
	for rows.Next() {
		var (
			act string
			h   heldAct
		)
		if err := rows.Scan(&act, &h.era, &h.id, &h.closed, &h.due, &h.listed, &h.stored); err != nil {
			return nil, fmt.Errorf("read station %s's acts: %w", station, err)
		}
		held[act] = h
	}
	return held, rows.Err()
}

// changeActs is TakeActs's writes, in one transaction: list's acts listed, gone's
// closed unrun, and each of unread closed as one Core could not read, where Core
// has applied its era past its row. A row at or above a closed era's close is not
// past: the station writes it again in the era after. It returns the ones it
// closed so. A door holds an act's row from its close to its commit alone, so
// this waits for no more of one than that.
func changeActs(db *sql.DB, station string, list []protocol.LogActWait, gone, unread []string) ([]string, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin station %s's list of acts: %w", station, err)
	}
	defer tx.Rollback()
	if len(list) > 0 {
		if err := putActs(tx, station, list, false); err != nil {
			return nil, err
		}
	}
	if len(gone) > 0 {
		if _, err := tx.Exec(`UPDATE station_acts SET closed_at = now()
			 WHERE station_uid = $1 AND act = ANY($2::text[]) AND closed_at IS NULL`, station, gone); err != nil {
			return nil, fmt.Errorf("close the acts station %s no longer names: %w", station, err)
		}
	}
	var passed []string
	if len(unread) > 0 {
		rows, err := tx.Query(`UPDATE station_acts a SET closed_at = now(), status = $3, sentence = $4, `+gaveUpEpochSQL+`
			 WHERE a.station_uid = $1 AND a.act = ANY($2::text[]) AND a.closed_at IS NULL AND a.stored_at IS NULL
			   AND (EXISTS (SELECT 1 FROM station_log_applied p WHERE p.station_uid = $1 AND p.era = a.era AND p.applied_id >= a.row_id)
			     OR EXISTS (SELECT 1 FROM station_log_eras e WHERE e.station_uid = $1 AND e.era = a.era AND e.applied_id >= a.row_id
			                   AND (e.closed_before IS NULL OR e.closed_before > a.row_id)))
			RETURNING a.act`, station, unread, protocol.AnswerFailed, unreadSentence)
		if err != nil {
			return nil, fmt.Errorf("close the acts of station %s Core could not read: %w", station, err)
		}
		defer rows.Close()
		for rows.Next() {
			var act string
			if err := rows.Scan(&act); err != nil {
				return nil, fmt.Errorf("close the acts of station %s Core could not read: %w", station, err)
			}
			passed = append(passed, act)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("close the acts of station %s Core could not read: %w", station, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit station %s's list of acts: %w", station, err)
	}
	return passed, nil
}

// gaveUpEpochSQL sets, on an act (alias a) closed as one Core could not do, the
// load its bin is on, which the bin's trip out is held on (HoldsTrip).
const gaveUpEpochSQL = `epoch = (SELECT b.delta_epoch FROM bins b WHERE b.id = a.bin_id)`

// OpenAct is an act as it is to be run: its row, which try this is, and the
// row's body.
type OpenAct struct {
	Act, Kind string
	Era, Row  int64
	Tries     int
	Body      []byte
}

// NextAct takes the lowest of station's open acts that may run at now, and
// counts the try, committed before any door runs: an act that stops Core is
// tried ActTries times and no more. nil where none may. One may once its row is
// here, a list has named it there, and its last try is every ago. It waits, too,
// for each open act before it at its window (LogAct.Node) or on its bin, and for
// the one it was pressed behind (LogAct.Behind), and for no other: an act Core
// cannot do holds up its own window and bin, not the station. One that names no
// window or no bin is on none of them. One statement.
// PIN: TestNextAct_TheLowestOnlyOnceItMayRun
// PIN: TestNextAct_WaitsForItsWindowItsBinAndTheOneItWasPressedBehind
func NextAct(db *sql.DB, station string, now time.Time, every time.Duration) (*OpenAct, error) {
	var a OpenAct
	err := db.QueryRow(`WITH waiting AS MATERIALIZED (
		       SELECT o.act, o.era, o.row_id, o.bin_id, s.body->>'node' AS node, s.body->>'behind' AS behind,
		              o.stored_at IS NOT NULL AND o.listed_at IS NOT NULL AND (o.tried_at IS NULL OR o.tried_at NOT BETWEEN $3 AND $2) AS may
		         FROM station_acts o
		         LEFT JOIN LATERAL (`+ByKeySQL("station_log", "o.station_uid", "o.era", "o.row_id")+`) s ON o.stored_at IS NOT NULL
		        WHERE o.station_uid = $1 AND o.closed_at IS NULL)
		UPDATE station_acts a SET tries = a.tries + 1, tried_at = $2
		 WHERE a.station_uid = $1 AND a.act = (
		       SELECT l.act FROM waiting l
		        WHERE l.may AND NOT EXISTS (SELECT 1 FROM waiting e WHERE (e.era, e.row_id) < (l.era, l.row_id)
		              AND (e.node = l.node AND l.node <> '' OR e.bin_id = l.bin_id AND l.bin_id <> 0 OR e.act = l.behind))
		        ORDER BY l.era, l.row_id LIMIT 1)
		RETURNING a.act, a.kind, a.era, a.row_id, a.tries,
		       COALESCE((SELECT s.body::text FROM (`+ByKeySQL("station_log", "a.station_uid", "a.era", "a.row_id")+`) s), '')`,
		station, now.UTC(), now.Add(-every).UTC()).Scan(&a.Act, &a.Kind, &a.Era, &a.Row, &a.Tries, &a.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("take station %s's next act: %w", station, err)
	}
	return &a, nil
}

// GiveBackActTry takes back try tries of an open act: the connection failed it,
// not the act. It returns how often the act's tries have been, 0 where that try is
// not its last or it is closed. One statement.
func GiveBackActTry(db *sql.DB, station, act string, tries int) (times int, err error) {
	err = db.QueryRow(`UPDATE station_acts SET tries = tries - 1, given_back = given_back + 1
		 WHERE station_uid = $1 AND act = $2 AND tries = $3 AND closed_at IS NULL RETURNING given_back`,
		station, act, tries).Scan(&times)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("give station %s's act %s its try back: %w", station, act, err)
	}
	return times, nil
}

// CloseAct closes a with its answer (what the wire carries, less the bins' rows,
// which are read as it is sent), once, on tx: ErrActClosed, for the transaction
// to fail with, where a is not open at that row any more. One statement.
// PIN: TestCloseAct_OnceAtItsOwnRow
func CloseAct(tx *sql.Tx, station string, a *OpenAct, answer *protocol.EdgeAnswer) error {
	body, err := json.Marshal(protocol.EdgeAnswer{Body: answer.Body, Act: answer.Act})
	if err != nil {
		return fmt.Errorf("encode the answer to act %s: %w", a.Act, err)
	}
	set := `epoch = NULL`
	if answer.Status >= protocol.AnswerFailed {
		set = gaveUpEpochSQL
	}
	res, err := tx.Exec(`UPDATE station_acts a SET closed_at = now(), status = $5, sentence = $6, answer = $7::jsonb, `+set+`
		 WHERE a.station_uid = $1 AND a.act = $2 AND a.era = $3 AND a.row_id = $4 AND a.closed_at IS NULL`,
		station, a.Act, a.Era, a.Row, answer.Status, answer.Sentence, string(body))
	if err != nil {
		return fmt.Errorf("close station %s's act %s: %w", station, a.Act, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, ErrActClosed)
	}
	return nil
}

// ActRow is an act as Core holds it: the node and the bin it names, the act it
// was pressed behind ("" for none), and once Closed the answer it was closed
// with, less the bins' rows (Status 0: closed unrun, because the station no
// longer named it). Node and Behind are its log row's, and say nothing of one
// not InLog: a row that was set aside, or purged.
type ActRow struct {
	InLog  bool
	Node   string
	Behind string
	Bin    int64
	Closed bool
	Answer protocol.EdgeAnswer
}

// ReadAct is station's act; false for one Core does not know. One statement.
func ReadAct(q helpers.QueryRower, station, act string) (ActRow, bool, error) {
	var (
		r      ActRow
		answer []byte
	)
	err := q.QueryRow(`SELECT a.bin_id, a.closed_at IS NOT NULL, a.kind, COALESCE(a.status, 0), a.sentence, a.answer,
		       s.id IS NOT NULL, COALESCE(s.body->>'node', ''), COALESCE(s.body->>'behind', '')
		  FROM station_acts a LEFT JOIN LATERAL (`+ByKeySQL("station_log", "a.station_uid", "a.era", "a.row_id")+`) s ON TRUE
		 WHERE a.station_uid = $1 AND a.act = $2`, station, act).Scan(&r.Bin, &r.Closed, &r.Answer.Kind,
		&r.Answer.Status, &r.Answer.Sentence, &answer, &r.InLog, &r.Node, &r.Behind)
	if errors.Is(err, sql.ErrNoRows) {
		return ActRow{}, false, nil
	}
	if err != nil {
		return ActRow{}, false, fmt.Errorf("read station %s's act %s: %w", station, act, err)
	}
	if len(answer) > 0 {
		var was protocol.EdgeAnswer
		if err := json.Unmarshal(answer, &was); err != nil {
			return ActRow{}, false, fmt.Errorf("read the answer to station %s's act %s: %w", station, act, err)
		}
		r.Answer.Body, r.Answer.Act = was.Body, was.Act
	}
	return r, true, nil
}

// SilentAfter is how long a station goes unheard, three of its heartbeats,
// before the presses it left waiting hold no cart's trip any more, but for a
// LOAD (HoldsTrip).
const SilentAfter = 3 * time.Minute

// silentSQL says station e (edge_registry) was not heard in the last $1 seconds,
// by Postgres's clock, which stamps its heartbeats.
const silentSQL = `COALESCE(e.last_heartbeat < now() - make_interval(secs => $1), FALSE)`

// TripHold is the press a cart's trip out waits for: its kind, the cart's label,
// and whether Core gave it up (a LOAD, for no other kind holds a trip then).
type TripHold struct {
	Kind, Bin string
	GaveUp    bool
}

// HoldsTrip is the press that holds the trip out of bin, nil for none: each that
// names the bin and is not closed yet, listed or stored. The parts of a LOAD are
// in the bin whatever became of the press, so a LOAD holds it through the
// station's silence, and one Core gave up holds it while the bin is on the load
// it was on then and no press listed since was taken or refused. Any other kind
// lets go once the station is silent (SilentAfter); up is how long Core has been
// listening, for silence Core did not hear is none. A press of a station Remove
// station took off holds nothing. One statement.
// PIN: TestHoldsTrip_ThroughSilenceForALoadAlone
// PIN: TestHoldsTrip_ALoadCoreGaveUp
func HoldsTrip(q helpers.QueryRower, bin int64, up time.Duration) (*TripHold, error) {
	var h TripHold
	err := q.QueryRow(`SELECT a.kind, b.label, a.closed_at IS NOT NULL
		  FROM station_acts a JOIN edge_registry e ON e.station_uid = a.station_uid JOIN bins b ON b.id = a.bin_id
		 WHERE a.bin_id = $2
		   AND (a.closed_at IS NULL AND (a.kind = $3 OR NOT $4 OR NOT `+silentSQL+`)
		     OR a.closed_at IS NOT NULL AND a.kind = $3 AND a.epoch = b.delta_epoch
		        AND NOT EXISTS (SELECT 1 FROM station_acts n WHERE n.bin_id = a.bin_id AND n.listed_at > a.closed_at AND n.status < $5))
		 ORDER BY a.closed_at IS NOT NULL, a.kind <> $3 LIMIT 1`,
		SilentAfter.Seconds(), bin, protocol.AskBinLoad, up >= SilentAfter, protocol.AnswerFailed).Scan(&h.Kind, &h.Bin, &h.GaveUp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the presses that name bin %d: %w", bin, err)
	}
	return &h, nil
}

// SilentPresses is, for each silent station (SilentAfter), how many presses it
// left that name a cart and hold its trip no more. One statement.
func SilentPresses(q querier) (map[string]int, error) {
	return countByStation(q, "count the presses of silent stations", `SELECT a.station_uid, count(*)
		  FROM station_acts a JOIN edge_registry e ON e.station_uid = a.station_uid
		 WHERE a.closed_at IS NULL AND a.bin_id <> 0 AND a.kind <> $2 AND `+silentSQL+` GROUP BY a.station_uid`,
		SilentAfter.Seconds(), protocol.AskBinLoad)
}

// CountGivenUp is how many acts of each station Core gave up (gaveUpSQL) in the
// last d. One statement, on idx_station_acts_given_up.
// PIN: TestCoreHealth_TheStripCountsThePressesGivenUp
func CountGivenUp(q querier, d time.Duration) (map[string]int, error) {
	return countByStation(q, "count the presses Core gave up", `SELECT a.station_uid, count(*) FROM station_acts a
		 WHERE `+gaveUpSQL+` AND a.status >= $2 AND a.closed_at > now() - make_interval(secs => $1) GROUP BY a.station_uid`,
		d.Seconds(), protocol.AnswerFailed)
}
