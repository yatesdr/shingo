// Package acts runs the acts of a station's log at Core: a person's press as a
// row of that log (protocol/acts.go), done by the same doors that answer an ask
// (asks), each booked at its own row. This file is what a door is handed and
// what it hands back.
package acts

import (
	"database/sql"

	"shingo/protocol"

	"shingocore/asks"
)

// Act is one person's act as the runner hands it to its door: the station whose
// log holds it, the row's body, the row itself (Era, Row), which every count the
// door declares stands at, and the act it is judged behind (Runner.before), nil
// for none. The body's Ask carries no row of its own.
type Act struct {
	Station string
	protocol.LogAct
	Era, Row int64
	Before   *Closed
}

// Closed is an act Core has closed, as a later one that was pressed after it is
// judged on it. Taken is false for one refused, one Core could not do, and one
// Core does not know; Why is then what a person was told of it, "" where nobody
// was told. Epoch is the load a taken act left its bin on, 0 where it left none.
type Closed struct {
	Act   string
	Taken bool
	Bin   int64
	Epoch int64
	Why   string
}

// Outcome is what closes an act as taken: the ask's own response body, and the
// number its seat is told (nil: none), as of row AsOf of era AsOfEra of the
// station's log, which is the act's own row or a later one the seat was already
// told a count as of (stationlog.CountToldPast).
type Outcome struct {
	Body    any
	Count   *int
	AsOfEra int64
	AsOf    int64
}

// Close closes an act as taken, on tx: the door's own transaction, after its
// last write. It fails, and the door's transaction with it, where the act is no
// longer open.
type Close = func(tx *sql.Tx, o Outcome) error

// Door runs one act. A door that takes the act calls close once and commits; its
// result then says 200. Any other result closes nothing itself: a refusal (4xx)
// is closed by whoever ran the door, and a could not (5xx, asks.CouldNot) leaves
// the act open to be tried again.
type Door func(a Act, close Close) asks.Result

// run is door's result for a, a panic a could not.
// PIN: TestRun_WhatADoorAnswers
func (door Door) run(a Act, close Close) asks.Result {
	return asks.Run(func() asks.Result { return door(a, close) })
}
