package protocol

import "time"

// SubjectLinesideLevelReport is the Edge's periodic lineside report to Core
// (LinesideLevelReport), a subject on shingo.orders. An older Core that does
// not register it logs and drops it on the SubjectRouter's unknown-subject
// path, and its body gains optional keys and no other change.
// PIN: TestUnknownSubjectIsDroppedAndTheNextIsHandled (protocol/router)
// PIN: TestLinesideLevelEntry_WireShapeRoundTrips
//
// It is a checksum: replenishment reads Core's own count (SystemUOPForPayload),
// and Core compares each row against that replica on ingest
// (service.LinesideDivergenceService), recording a disagreement as a
// report_divergence episode on /inventory. A missing report changes no decision.
const SubjectLinesideLevelReport = "inventory.lineside_level_report"

// LinesideLevelEntry is one consume seat's row in a LinesideLevelReport: the
// carrier the Edge has bound there, its count and the seat's pile, as the
// Edge's own counters see them.
type LinesideLevelEntry struct {
	// CoreNodeName is the seat's Core node name.
	CoreNodeName string `json:"core_node_name"`
	// PayloadCode is the bound carrier's part, "" on an empty seat and on a
	// carrier known to be empty; the claim's requested part does not stand in.
	// PIN: TestReportLinesideLevels_ShipsTheCarriersPart
	PayloadCode string `json:"payload_code"`
	// BinCount is 1 when the Edge has a carrier bound at the seat, else 0.
	BinCount int `json:"bin_count"`
	// BinUOP is the bound carrier's count: on a row with LogEra set, its
	// remaining_uop_cached as of the log head the row names; from an Edge
	// before the log, as of FlushedSeq, less what its accumulator held
	// unflushed for it. One carrier's count, not a sum; 0 when none is bound.
	// PIN: TestReportLinesideLevels_StatesTheCountAsOfTheLogHead, TestReportLinesideLevels_CountIsAtTheLogHeadWithoutFlushing
	BinUOP int `json:"bin_uop"`
	// BucketQty is the seat's active pile for PayloadCode, as of the last pile
	// level the Edge flushed.
	BucketQty int `json:"bucket_qty"`
	// BinID and BinEpoch name the bound carrier and its generation (the Edge's
	// active_bin_id and active_bin_epoch). BinID is omitted when none is bound,
	// and BinEpoch then still carries the last carrier's generation, which Core
	// does not read without a BinID. A nil BinID with BinCount 1 is an Edge that
	// predates these keys, and Core compares no carrier for that row.
	BinID    *int64 `json:"bin_id,omitempty"`
	BinEpoch int64  `json:"bin_epoch,omitempty"`
	// FlushedSeq is the last delta SequenceID the Edge allocated for the
	// carrier's (bin, epoch) scope (inventory_delta_seq.next_seq, despite its
	// name), 0 when nothing was flushed for the generation. The Edge reads it
	// with the counts and enqueues the report under its accumulator's flush
	// lock, so the deltas the count includes are ahead of the report; it
	// overstates by one while an enqueue has just failed, which can hold a
	// divergence back and open none. Core compares the count when its last_seq
	// for the scope equals this, and not at epoch 0 with nothing flushed.
	FlushedSeq int64 `json:"flushed_seq,omitempty"`
	// LogEra and LogID are the Edge's station-log head as the count was read
	// (stationlog.Head), on a row that states BinUOP as of that row rather than
	// FlushedSeq. Core judges the count only when its applied row for the
	// station (station_log_applied) equals them, and reads no FlushedSeq then.
	// Omitted (0) from an Edge before the log, which states the count as of
	// FlushedSeq.
	// PIN: TestLinesideLevelEntry_LogHeadKeysRoundTrip
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
}

// LinesideLevelReport is the Edge's lineside report, sent at a 60 s interval:
// one entry per consume seat its running styles claim, an empty seat as an
// entry with nothing bound, and no entries when it runs no consume seat. A seat
// whose carrier nobody identified is left out. The station is the envelope's
// src.station. Core keeps each seat's latest row by ReportedAt, and its
// HandleLinesideLevelReport says which reports it compares.
// PIN: TestReportLinesideLevels_AnEmptySeatIsReportedEmpty
// PIN: TestReportLinesideLevels_NoSeatsStillSendsAnEmptyReport
// PIN: TestReportLinesideLevels_WithholdsAnUnidentifiedCarrier
type LinesideLevelReport struct {
	ReportedAt time.Time            `json:"reported_at"`
	Entries    []LinesideLevelEntry `json:"entries"`
}
