package stationlog

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// Answer is Core's answer to the log on a station's heartbeat: the station's
// era and applied row, the re-key point while the Edge writes in an era Core
// closed, each era Core holds open below the station's (Eras), and what this
// heartbeat changed (Closed, Adopted).
type Answer struct {
	Era     int64
	Applied int64
	Rekey   *protocol.LogRekey
	// Eras is each era Core holds open below Era, oldest first, with the row
	// it has applied there (openEras): the Edge should send each it holds
	// above that row.
	Eras []protocol.LogEraApplied
	// Closed: this heartbeat closed the Edge's era (its file went back).
	Closed bool
	// Adopted: the Edge's era was above Core's, and Core took it, at row 0.
	Adopted bool
}

// AnswerHeartbeat judges the log a station's heartbeat names against Core's
// copy, in one transaction under the station's applied row locked for update
// (the page apply's lock). By the Edge's era against Core's:
//   - equal: the file went back if a start row the Edge holds at or below the
//     applied row is not the row Core holds at that id, or the head is below
//     the applied row. Core then closes the era before the lowest start row
//     it does not hold (the head plus one if none), recorded in
//     station_log_eras, and moves the station to the next era at row 0. Rows
//     Core holds from that point on stay in the closed era, and what they
//     counted stays counted.
//   - above: Core takes the Edge's era at row 0 (a first heartbeat, or a Core
//     restored from before a close); the Edge should send it from row 1.
//     Core holds the era it leaves open at its applied row (holdOpen).
//   - below, a live era: Core names where it closed that era, or holds it
//     open and judges it as its own (answerBelow).
//
// Every answer names the eras Core holds open below its own (openEras). An id
// Core holds no readable row for is no evidence either way. Each answer is
// counted (station_log_applied.acks), and a draw waiting WaitAcks answers is
// settled flagged (countAck).
// PIN: TestLogHeartbeat_AFileThatWentBackClosesTheEra
// PIN: TestLogHeartbeat_ARestoredCoreTakesTheResentRows
// PIN: TestLogHeartbeat_AnEdgeBelowCoresEraShipsThere
func AnswerHeartbeat(db *sql.DB, station string, h protocol.LogHead) (Answer, error) {
	tx, err := db.Begin()
	if err != nil {
		return Answer{}, fmt.Errorf("begin the log answer: %w", err)
	}
	defer tx.Rollback()
	a, err := helpers.LockStationForApplyTx(tx, station)
	if err != nil {
		return Answer{}, err
	}
	if err := countAck(tx, station); err != nil {
		return Answer{}, err
	}
	var ans Answer
	switch {
	case h.Era > a.Era:
		if err := holdOpen(tx, a); err != nil {
			return Answer{}, err
		}
		a.Era, a.Applied, ans.Adopted = h.Era, 0, true
		if err := helpers.SetStationAppliedTx(tx, a); err != nil {
			return Answer{}, err
		}
	case h.Era == a.Era:
		from, back, err := wentBack(tx, a, h)
		if err != nil {
			return Answer{}, err
		}
		if back {
			if err := closeEra(tx, a, from); err != nil {
				return Answer{}, err
			}
			ans.Rekey, ans.Closed = &protocol.LogRekey{Era: a.Era, From: from}, true
			a.Era, a.Applied = a.Era+1, 0
		}
	case liveEra(h.Era):
		if a, err = answerBelow(tx, a, h, &ans); err != nil {
			return Answer{}, err
		}
	}
	if ans.Eras, err = openEras(tx, a); err != nil {
		return Answer{}, err
	}
	if err := tx.Commit(); err != nil {
		return Answer{}, fmt.Errorf("commit the log answer: %w", err)
	}
	ans.Era, ans.Applied = a.Era, a.Applied
	return ans, nil
}

// countAck counts one heartbeat answer for the station and settles flagged
// the waits it outlasts (expireWaits). Two statements.
// PIN: TestLogHeartbeat_AWaitEndsFlaggedAtTheThirdAck
func countAck(tx *sql.Tx, station string) error {
	var acks int64
	if err := tx.QueryRow(`UPDATE station_log_applied SET acks = acks + 1 WHERE station_uid = $1 RETURNING acks`,
		station).Scan(&acks); err != nil {
		return fmt.Errorf("count station %s's ack: %w", station, err)
	}
	return expireWaits(tx, station, acks)
}

// wentBack is AnswerHeartbeat's judgment in a's era (the station's own, or
// one Core holds open below it, at the row Core applied there): whether the
// Edge's file went back, and the row the era closes before.
func wentBack(tx *sql.Tx, a helpers.StationApplied, h protocol.LogHead) (int64, bool, error) {
	held, err := heldStarts(tx, a, h.Starts)
	if err != nil {
		return 0, false, err
	}
	back := h.Head < a.Applied
	from := h.Head + 1
	for _, s := range h.Starts {
		r, there := held[s.ID]
		differs := there && (!r.start || r.mark != s.Mark)
		back = back || differs
		if (s.ID > a.Applied || differs) && s.ID < from {
			from = s.ID
		}
	}
	return from, back, nil
}

// heldRow is a row Core holds at a start's id: a start row and its mark, or a
// row of another kind.
type heldRow struct {
	start bool
	mark  string
}

// heldStarts is Core's rows at the ids of the starts at or below the applied
// row, by id; an id Core holds no row at is absent. One statement, none when
// no start is there.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func heldStarts(tx *sql.Tx, a helpers.StationApplied, starts []protocol.LogStart) (map[int64]heldRow, error) {
	var ids []int64
	for _, s := range starts {
		if s.ID <= a.Applied {
			ids = append(ids, s.ID)
		}
	}
	held := map[int64]heldRow{}
	if len(ids) == 0 {
		return held, nil
	}
	rows, err := tx.Query(`SELECT s.id, s.kind = $4, COALESCE(s.body->>'mark', '')
		  FROM unnest($3::bigint[]) k(id) CROSS JOIN LATERAL (`+ByKeySQL("station_log", "$1", "$2::bigint", "k.id")+`) s`,
		a.Station, a.Era, ids, protocol.LogKindStart)
	if err != nil {
		return nil, fmt.Errorf("read station %s's start rows: %w", a.Station, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r heldRow
		if err := rows.Scan(&id, &r.start, &r.mark); err != nil {
			return nil, fmt.Errorf("read station %s's start rows: %w", a.Station, err)
		}
		held[id] = r
	}
	return held, rows.Err()
}

// closeEra records the station's era closed before row from (recordClose),
// and moves the station to the next era at row 0. Two statements.
func closeEra(tx *sql.Tx, a helpers.StationApplied, from int64) error {
	if err := recordClose(tx, a, from, a.Era+1); err != nil {
		return err
	}
	return helpers.SetStationAppliedTx(tx, helpers.StationApplied{Station: a.Station, Era: a.Era + 1})
}

// answerBelow is AnswerHeartbeat's answer to an Edge writing in a live era
// below the station's own. Closed, Core names where (a rekey). Else Core holds
// it open: with no record of it, at the highest row Core holds there (pages
// are applied in order, so that is its applied row), and judges the file
// there as in its own era (wentBack). A file that went back closes the era
// before the row wentBack names (recordClose); Core holds its own era open and
// moves the station to the era above it at row 0, for the Edge to re-key its
// rows into. It returns the station's era and applied row after.
// PIN: TestLogHeartbeat_AnEdgeBelowCoresEraShipsThere
func answerBelow(tx *sql.Tx, a helpers.StationApplied, h protocol.LogHead, ans *Answer) (helpers.StationApplied, error) {
	l, err := readLeftEra(tx, a.Station, h.Era)
	if err != nil {
		return a, err
	}
	if l.closed.Valid {
		ans.Rekey = &protocol.LogRekey{Era: h.Era, From: l.closed.Int64}
		return a, nil
	}
	held := helpers.StationApplied{Station: a.Station, Era: h.Era, Applied: l.applied}
	if !l.found {
		if held.Applied, err = highestHeld(tx, held); err != nil {
			return a, err
		}
		if err := holdOpen(tx, held); err != nil {
			return a, err
		}
	}
	from, back, err := wentBack(tx, held, h)
	if err != nil || !back {
		return a, err
	}
	if err := recordClose(tx, held, from, a.Era+1); err != nil {
		return a, err
	}
	if err := holdOpen(tx, a); err != nil {
		return a, err
	}
	ans.Rekey, ans.Closed = &protocol.LogRekey{Era: h.Era, From: from}, true
	next := helpers.StationApplied{Station: a.Station, Era: a.Era + 1}
	return next, helpers.SetStationAppliedTx(tx, next)
}
