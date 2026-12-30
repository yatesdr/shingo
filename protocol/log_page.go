package protocol

import "encoding/json"

// log_page.go: the stream of an Edge's stroke log to Core. The Edge ships its
// log rows in pages (SubjectLogPage, LogPage); Core applies a page in id order
// in one transaction above the station's applied row, and names that row on
// each heartbeat ack (LogAnswer). The station is the envelope's
// Address.Station: no body here names one.

// LogCapability is the log's name on the heartbeat ack (LogAnswer.Capability):
// a Core that names it takes pages.
const LogCapability = "station-log/1"

// LogKindStart is the kind of the row an Edge writes at each start, whose body
// is a LogStartBody. Core compares the start rows a heartbeat names
// (LogHead.Starts) with its copy to see that the Edge's file went back.
const LogKindStart = "start"

// LogKindReading and LogKindDraw are the kinds of a counted read of a counter
// and of one seat's share of it, the rows Core's readers of production and
// consumption read (shingo-edge's stationlog.KindReading and KindDraw).
const (
	LogKindReading = "reading"
	LogKindDraw    = "draw"
)

// The history eras: a station's counts from before its log, in Core's copy
// beside the live eras (design M13). A live era counts up from 1, an Edge's
// first (shingo-edge's stationlog.FirstEra), and Core holds era 0 for a
// station that has shipped none; a history era is below zero, so no live era
// is ever one. Rows in a history era are applied by key: a repeat is a no-op,
// the applied-plus-one rule does not apply, and they never move a station's
// applied row, close its era or re-key it (Core's stationlog.ApplyPage and
// AnswerHeartbeat). Each history era has its own key, so a reading and a draw
// that carry one number are two rows.
const (
	// LogEraReadingsHistory holds the readings from before the log, each
	// keyed by its old snapshot id (the id of the Edge's counter_snapshots row,
	// which Core's projection of the tick feed kept as edge_snapshot_id until
	// its v211): KindReading rows with the live reading's keys (process,
	// style, value, delta, anomaly, at).
	LogEraReadingsHistory int64 = -1
	// LogEraDrawsHistory holds the bin deltas Core applies, whatever the
	// station's stream, each keyed by its bin_uop_ledger id and marked
	// before_log while the station is on the old stream: KindDraw rows Core
	// writes; an Edge ships none.
	LogEraDrawsHistory int64 = -2
)

// IsLogHistoryEra reports whether era is one of the two history eras.
func IsLogHistoryEra(era int64) bool {
	return era == LogEraReadingsHistory || era == LogEraDrawsHistory
}

// LogTimeLayout is a reading's "at": UTC, nanoseconds always written, so the
// text of two times sorts as the times do (shingo-edge's
// stationlog.TimeLayout). Core's readers compare it as text.
const LogTimeLayout = "2006-01-02T15:04:05.000000000Z"

// LogStartBody is a start row's body. Mark should be a fresh string per start:
// two starts that carried one mark would read to Core as one row. At is when
// the Edge started, on its own clock in LogTimeLayout: the At of the first
// start row Core holds is the station's log start, before which its readings
// history counts (shingo-core's stationlog.CountsSQL); with no At there, every
// readings-history row counts.
type LogStartBody struct {
	Mark string `json:"mark"`
	At   string `json:"at,omitempty"`
}

// LogRow is one log row as a page carries it: its id in the page's era, its
// kind, and its body, the row's JSON object as the Edge wrote it.
type LogRow struct {
	ID   int64           `json:"id"`
	Kind string          `json:"kind"`
	Body json.RawMessage `json:"body"`
}

// LogPage is SubjectLogPage's body: rows First, First+1, ... of the sender's log in
// era Era, in id order. Each element of Rows is one LogRow's JSON, kept raw so that
// Core sets a row it cannot decode aside with the bytes it received and applies the
// rest; Core keys each row by its place in the page. Gone is how many rows just below
// First the sender no longer holds: Core takes the page where its applied row plus one
// is one of them or First, and sets them aside as one lost range. Acts, absent on a page
// with no act's row, is the list of the acts that wait, read after the page's rows: no
// act of the page should run before Core has it. An older Core ignores Gone and Acts,
// and refuses a page whose First is above its applied row plus one.
type LogPage struct {
	Era   int64             `json:"era"`
	First int64             `json:"first"`
	Gone  int64             `json:"gone,omitempty"`
	Rows  []json.RawMessage `json:"rows"`
	Acts  *LogActs          `json:"acts,omitempty"`
}

// LogHead is the log on the heartbeat (EdgeHeartbeat.Log): the era the Edge
// writes in, its head (the highest id written in it, 0 for none), and the id
// and mark of every start row it holds in that era. Acts is the list of the
// person's acts that wait for Core's answer, read after the head; absent from a
// station that cannot say, and from an older one.
type LogHead struct {
	Era    int64      `json:"era"`
	Head   int64      `json:"head"`
	Starts []LogStart `json:"starts,omitempty"`
	Acts   *LogActs   `json:"acts,omitempty"`
}

// LogStart is one start row a heartbeat names: its id and its mark.
type LogStart struct {
	ID   int64  `json:"id"`
	Mark string `json:"mark"`
}

// LogAnswer is Core's answer on the heartbeat ack (EdgeHeartbeatAck.Log): the
// capability, the station's era at Core, and the highest row Core has applied
// in it, the row the Edge should send again from. Rekey is set while the
// Edge's era is one Core closed: the Edge should move its rows from Rekey.From
// of Rekey.Era on into Era, as ids 1, 2, ..., and ship them there. Eras names,
// oldest first, each live era below Era that Core holds open, with the row
// Core has applied there: the Edge should send each era it holds above that
// row, oldest first, its own era included. Never a history era; absent, none.
// An Edge that predates Eras ignores the key.
// PIN: TestLogHeartbeat_HistoryErasAreNoEvidenceAndNoEra
// PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt
type LogAnswer struct {
	Capability string          `json:"capability"`
	Era        int64           `json:"era"`
	Applied    int64           `json:"applied"`
	Rekey      *LogRekey       `json:"rekey,omitempty"`
	Eras       []LogEraApplied `json:"eras,omitempty"`
}

// LogEraApplied is one era Core holds open below its own (LogAnswer.Eras): an
// era it left for a higher one the Edge named, or one an Edge writes in below
// Core's; and the highest row Core has applied in it.
type LogEraApplied struct {
	Era     int64 `json:"era"`
	Applied int64 `json:"applied"`
}

// LogRekey is where Core closed an era: Era, before row From. Core's rows of
// Era from From on stay in Era; the Edge's move to the next era.
type LogRekey struct {
	Era  int64 `json:"era"`
	From int64 `json:"from"`
}
