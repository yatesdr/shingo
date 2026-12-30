package stationlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"shingo/protocol"
)

// acts.go: a person's acts in the log (KindAct) and what each was answered
// (KindAnswer), as the station reads them back. An act with no answer row waits.

// Answer is a KindAnswer row's body: the act it ends, and Core's answer to it
// (protocol.EdgeAnswer's status and sentence), or the station's own where Core
// will give none.
type Answer struct {
	Act      string `json:"act"`
	Status   int    `json:"status"`
	Sentence string `json:"sentence,omitempty"`
	Ref      Ref    `json:"-"` // its row's key, as ReadActs read it
}

// OK reports whether the act was done.
func (a *Answer) OK() bool { return a != nil && a.Status == protocol.AnswerOK }

// Act is one act as the log holds it: its row's key, what was pressed, and what
// it was answered, nil while it waits. After is its seat as it stood, nil for a
// press at none. Unread is why the row, or its answer's, is not all here, nil for one
// that read whole: each field that read has its value.
type Act struct {
	Ref Ref `json:"-"`
	protocol.LogAct
	After  *Seat   `json:"after"`
	Answer *Answer `json:"-"`
	Unread error   `json:"-"`
}

// AppendAct writes act's row about its seat, as AppendSeat does, and answers the
// count the seat has there, 0 for a press at none. One statement.
// PIN: TestActs_ASeatReadsThePressesThatWait
func AppendAct(ex DBTX, act *protocol.LogAct) (at Ref, count int, err error) {
	b, err := json.Marshal(act)
	if err != nil {
		return Ref{}, 0, fmt.Errorf("station log: encode an act: %w", err)
	}
	err = ex.QueryRow(appendSeatSQL+`, COALESCE(json_extract(body, '$.after.count'), 0)`, string(KindAct), string(b), FirstEra,
		act.Seat).Scan(&at.Era, &at.ID, &count)
	if err != nil {
		return Ref{}, 0, fmt.Errorf("station log: append an act: %w", err)
	}
	rung()
	return at, count, nil
}

// actKindsSQL are the two kinds as SQL. A read that names the list as it stands
// here is served by idx_station_log_act, which store/migration_v84.go carries
// with the same list, frozen there.
const actKindsSQL = `'act', 'answer'`

// answerOf is the condition that station_log row a is an answer to the act of
// row d (SQL naming it): one lookup on idx_station_log_act.
func answerOf(d string) string {
	return `a.kind IN (` + actKindsSQL + `) AND a.kind = 'answer'
		AND json_extract(a.body, '$.act') = json_extract(` + d + `.body, '$.act')`
}

// waits is true for station_log row d (SQL naming it) when it is an act that no
// answer row names. Purge keeps it however old, so its key holds.
// PIN: TestStationLog_PurgeKeepsAnActThatWaits
func waits(d string) string {
	return `(` + d + `.kind = 'act' AND NOT EXISTS (SELECT 1 FROM station_log a WHERE ` + answerOf(d) + `))`
}

// ReadActs is every act the log holds with its answer, in key order. A row whose body
// is JSON of another shape than an act's is one as far as it reads (Act.Unread); none
// is no JSON, for the index refuses it. One statement, on the acts' index: it is sorted
// here, for an ORDER BY on the key would have SQLite read the whole log.
// PIN: TestReadActs_EveryActWithItsAnswer, TestReadActs_ARowThatDoesNotReadIsReadAsFarAsItGoes
func ReadActs(ex DBTX) ([]Act, error) {
	rows, err := ex.Query(`SELECT d.era, d.id, d.body, a.body, COALESCE(a.era, 0), COALESCE(a.id, 0) FROM station_log d
		LEFT JOIN station_log a ON ` + answerOf("d") + `
		WHERE d.kind IN (` + actKindsSQL + `) AND d.kind = 'act'`)
	if err != nil {
		return nil, fmt.Errorf("station log: read the acts: %w", err)
	}
	defer rows.Close()
	var out []Act
	for rows.Next() {
		var a Act
		var body, answer []byte
		var at Ref
		if err := rows.Scan(&a.Ref.Era, &a.Ref.ID, &body, &answer, &at.Era, &at.ID); err != nil {
			return nil, fmt.Errorf("station log: read an act: %w", err)
		}
		a.Unread = json.Unmarshal(body, &a)
		if answer != nil {
			a.Answer = &Answer{Ref: at}
			a.Unread = errors.Join(a.Unread, json.Unmarshal(answer, a.Answer))
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b Act) int {
		if b.Ref.After(a.Ref) {
			return -1
		}
		return 1
	})
	return out, rows.Err()
}
