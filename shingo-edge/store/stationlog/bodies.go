package stationlog

import "shingo/protocol"

// Reading is a KindReading row's body: one counted read of a counter, a
// production counter's (Point) or a station counter's (Counter, whose second
// tag is Value2). Delta and Anomaly are the read's (plc.CalculateDelta); CatchUp
// says why the read is a catch-up, "" when it is not; At is the read's time,
// for display (TimeLayout).
type Reading struct {
	Process int64  `json:"process"`
	Point   int64  `json:"point,omitempty"`
	Counter int64  `json:"counter,omitempty"`
	Style   int64  `json:"style"`
	CATID   string `json:"catid,omitempty"`
	Value   int64  `json:"value"`
	Value2  *int64 `json:"value2,omitempty"`
	Delta   int64  `json:"delta"`
	Anomaly string `json:"anomaly,omitempty"`
	CatchUp string `json:"catch_up,omitempty"`
	At      string `json:"at"`
}

// Why a reading is a catch-up: the first after a start, after a counter read
// that failed (a lost WarLink transport among them), or after the point's
// hold (plc SetPointHold). A jump is not one (plc catchUp).
const (
	CatchUpStart  = "start"
	CatchUpFailed = "read_failed"
	CatchUpHeld   = "held"
)

// Seat is a seat as a row leaves it: its cart (Closed: a cart a RELEASE
// closed, which takes no stroke), the cart's count, its hold of HeldPart, and
// its stop.
type Seat struct {
	Cart     int64  `json:"cart,omitempty"`
	Closed   bool   `json:"closed,omitempty"`
	Count    int    `json:"count"`
	Held     int    `json:"held,omitempty"`
	HeldPart string `json:"held_part,omitempty"`
	Stopped  bool   `json:"stopped,omitempty"`
}

// Draw is a KindDraw row's body: one seat's share of a reading (Reading, the
// reading row's id as written, 0 for a draw no reading made, a hold's charge;
// a re-keyed draw names its reading's id from before the move, Rekey), as the
// count rule (Rule: protocol.CountRuleVersion) decided it from In, the outcome
// Out. The seat's cart as the stroke found it (Closed: a cart a RELEASE
// closed), its generation and told stamp, and the seat After are read from the
// seat's row in the draw's own statement (AppendDraw). A catch-up draw of a
// seat there at the stop (or the start) carries it as it stood: its told stamp
// (ToldBefore), cart (CartBefore, 0 for none) and the cart's count
// (CountBefore, 0 carried). Seat 0 is the cell: a held stroke no seat takes.
type Draw struct {
	Reading     int64                  `json:"reading,omitempty"`
	Seat        int64                  `json:"seat"`
	Node        string                 `json:"node,omitempty"`
	Rule        int                    `json:"rule"`
	In          protocol.StrokeInput   `json:"in"`
	Out         protocol.StrokeOutcome `json:"out"`
	CatchUp     string                 `json:"catch_up,omitempty"`
	ToldBefore  *int64                 `json:"told_before,omitempty"`
	CartBefore  int64                  `json:"cart_before,omitempty"`
	CountBefore *int                   `json:"count_before,omitempty"`
	Cart        int64                  `json:"cart,omitempty"`
	Closed      bool                   `json:"closed,omitempty"`
	Gen         int64                  `json:"gen,omitempty"`
	Told        *int64                 `json:"told,omitempty"`
	After       *Seat                  `json:"after,omitempty"`
}

// The cart words a KindTold row names (Told.Word).
const (
	WordLanding = "landing"
	WordPickup  = "pickup"
	WordRetire  = "retire"
	WordRepair  = "repair"
	WordReseat  = "reseat"
)

// Told is a KindTold row's body: a cart word applied at Node, with the
// placement stamp it carries and the cart it names (0 for none).
type Told struct {
	Word  string `json:"word"`
	Node  string `json:"node"`
	Stamp int64  `json:"stamp"`
	Cart  int64  `json:"cart,omitempty"`
}

// Change is the body of the other seat rows (a seat created or deleted, a
// bind, a leave, a capture, a pile drain, a count, a hold carried, cleared or
// dropped, a stop and its lift, the ledger's charges and write-offs): the seat,
// its Core node on a capture and a hold carried (empty on the others), the cart
// and generation the row is about (a capture's: the bin the parts came off, 0
// where the RELEASE knew none, when it is the seat's), the parts and part it
// moves, the cart's count after it where it sets one, why, and the door (By).
// AsOf is the row a count of Core's was declared at, a bind's by a count or a
// hand load too (countSupersedes), nil for a count that names none; Parts is then
// what the seat's rows since AsOf make of the number Core said (StatedAt).
// PIN: TestCapture_TheRowNamesTheSeatAndItsNode
// PIN: TestCapture_TheRowNamesTheBinTheReleaseWorkedOut
type Change struct {
	Seat   int64  `json:"seat"`
	Node   string `json:"node,omitempty"`
	Cart   int64  `json:"cart,omitempty"`
	Gen    int64  `json:"gen,omitempty"`
	Part   string `json:"part,omitempty"`
	Parts  int64  `json:"parts,omitempty"`
	Count  *int   `json:"count,omitempty"`
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"`
	AsOf   *Ref   `json:"as_of,omitempty"`
}

// Release is a KindRelease row's body: a RELEASE of Cart at the seat, its
// count, the settings the rule read it against (Rule:
// protocol.CountRuleVersion), whether a person pressed RELEASE FULL, the
// rule's outcome and the pack it declared the cart full at (0 for none).
// Close is a RELEASE at a seat being filled (the produce RELEASE): the seat
// holds the cart closed from this row until its lift or retire row.
type Release struct {
	Seat        int64                   `json:"seat"`
	Node        string                  `json:"node,omitempty"`
	Cart        int64                   `json:"cart,omitempty"`
	Gen         int64                   `json:"gen,omitempty"`
	Count       int                     `json:"count"`
	Settings    protocol.CountSettings  `json:"settings"`
	ReleaseFull bool                    `json:"release_full,omitempty"`
	Rule        int                     `json:"rule"`
	Out         protocol.ReleaseOutcome `json:"out"`
	Declared    int                     `json:"declared,omitempty"`
	Close       bool                    `json:"close,omitempty"`
}

// Link is a KindCoreNotHeard or KindCoreHeard row's body: when, and Core's
// last answer before it (empty for none since the start).
type Link struct {
	At      string `json:"at"`
	LastAck string `json:"last_ack,omitempty"`
}
