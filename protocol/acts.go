package protocol

import "encoding/json"

// acts.go: a person's act (a LOAD, a CLEAR, a PUSH, a count, a hold taken off,
// a home's clear, a request at a loader) as a row of the station's log. The row
// ships with the strokes round it and in their order, so Core knows which of
// them came before the press. Core runs the acts of a station one at a time, each
// after those before it at its window (Node), on its bin (Bin) and the one it was
// pressed behind (Behind), and books each at its own row; the pages apply whole
// meanwhile. The station names the acts that wait for an answer (LogActs) on each heartbeat
// and on each page that carries one, and Core answers with an EdgeAnswer whose
// Act is set. A station writes one only while Core takes its kind
// (EdgeHeartbeatAck.Acts); to any other Core the press goes as an ask.

// LogKindAct is the kind of an act's row; its body is a LogAct.
const LogKindAct = "act"

// LogAct is an act's row. Act is a uuid of its own. Kind is the ask kind that
// says the same (AskBinLoad, ...), and Ask that ask's request body, without the
// row it was pressed at, which is this one. Node, Bin and Placed are what the
// person's tile showed: the node, the bin (0 for a request, which names none)
// and the node's placement stamp (NodeBinsRow.PlacedSeq; 0 asserts nothing);
// the load is in Ask. Seat is the station's process node, 0 for none: the
// writer adds the seat's count as it stood (shingo-edge stationlog.AppendSeat).
// At is when it was pressed, on the station's clock in LogTimeLayout. Behind is
// the newest act that still waited at the same place, "" for none, on whose
// outcome Core judges this one (shingocore/acts, Runner.before).
type LogAct struct {
	Act    string          `json:"act"`
	Kind   string          `json:"kind"`
	Node   string          `json:"node,omitempty"`
	Seat   int64           `json:"seat"`
	Bin    int64           `json:"bin,omitempty"`
	Placed int64           `json:"placed,omitempty"`
	At     string          `json:"at"`
	Behind string          `json:"behind,omitempty"`
	Ask    json.RawMessage `json:"ask"`
}

// LogActs is every act that waits for its answer at or below row Row of era Era
// of the station's log, read after that row was. It says nothing of an act above
// the row, so an older list never ends a newer press. An empty Acts is "none
// waits"; a nil *LogActs is a station that cannot say, and Core runs and closes
// nothing on it.
type LogActs struct {
	Era  int64        `json:"era"`
	Row  int64        `json:"row"`
	Acts []LogActWait `json:"acts"`
}

// LogActWait is one waiting act: its uuid, kind and row, and the bin it names, 0
// for none. The bin's trip out waits for the act, also while the act's own row is
// still on its way to Core.
type LogActWait struct {
	Act  string `json:"act"`
	Kind string `json:"kind"`
	Era  int64  `json:"era"`
	Row  int64  `json:"row"`
	Bin  int64  `json:"bin,omitempty"`
}

// ActAnswer is what an EdgeAnswer to an act has beyond an ask's: the act, and
// the number Core tells its seat. Count is that number as of row AsOf of era
// AsOfEra: the count as pressed at the act's own row, or, where the seat was
// already told a count as of a later row, what the bin holds as of the last row
// Core has. The seat adds its own rows after the row named. A nil Count is an act
// that tells its seat no number.
type ActAnswer struct {
	Act     string `json:"act"`
	Count   *int   `json:"count,omitempty"`
	AsOfEra int64  `json:"as_of_era,omitempty"`
	AsOf    int64  `json:"as_of,omitempty"`
}
