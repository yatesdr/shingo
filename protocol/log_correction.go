package protocol

// log_correction.go: Core's corrections of a station's seats, sent to the
// station (design M8). Core tells the Edge only what Core owns: which cart is
// at a seat, and that cart's count as of a row of the station's log. The Edge
// writes each as a row of its log; a repeat is a no-op, and a stop the Edge
// raised is never undone by one.

// SubjectLogCorrection is Core's message to one station, a subject on
// shingo.dispatch, carrying one correction it kept for a seat of the station
// (LogCorrection). An older Edge has no route for it, and its router logs and
// drops it; an older Edge ships no log, so Core keeps no correction for it.
// It neither expires nor dead-letters (its MustArriveTable row).
const SubjectLogCorrection = "log.correction"

// The corrections' kinds (LogCorrection.Kind).
const (
	// LogCorrectionSeat says which cart is at the seat: Cart, 0 for none,
	// where the seat's draws named SeatCart.
	LogCorrectionSeat = "seat"
	// LogCorrectionCount says cart Cart's count, Count, as of the station's
	// row (AsOfEra, AsOf): the station adds its own rows after that row.
	LogCorrectionCount = "count"
)

// LogCorrection is SubjectLogCorrection's body: one correction Core kept for a
// seat of the station at Node, as of row AsOf of era AsOfEra of the station's
// log. ID is Core's own for the correction; one Core moved in place before it
// was sent carries the same ID with what it says now. Seat is the station's
// seat id where a draw named it, 0 where Core does not know it. Count is set
// on a count correction only. The station is the envelope's destination.
type LogCorrection struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Seat     int64  `json:"seat,omitempty"`
	Node     string `json:"node"`
	Cart     int64  `json:"cart"`
	SeatCart int64  `json:"seat_cart,omitempty"`
	Count    *int   `json:"count,omitempty"`
	AsOfEra  int64  `json:"as_of_era"`
	AsOf     int64  `json:"as_of"`
}
