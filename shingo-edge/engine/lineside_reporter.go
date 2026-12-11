package engine

import (
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingoedge/uop"
)

// The lineside reporter is a per-carrier checksum. Every interval the Edge
// sends Core a row per consume seat the running styles claim: the carrier it
// has bound (bin id and generation), that carrier's count, the node's pile for
// the carrier's part, and the last delta seq it allocated for the carrier. A
// seat with nothing bound is a row that says so, and a station with no consume
// seat sends a report with no rows, so Core can close an episode and see a
// carrier it placed at a seat the Edge has nothing bound at. The report
// decides nothing (protocol.SubjectLinesideLevelReport holds the contract).
// PIN: TestReportLinesideLevels_AnEmptySeatIsReportedEmpty, TestReportLinesideLevels_NoSeatsStillSendsAnEmptyReport

// linesideReportInterval is the reporter cadence.
const linesideReportInterval = 60 * time.Second

// startLinesideReporter spawns the lineside reporter goroutine.
func (e *Engine) startLinesideReporter() {
	e.loops.spawn(e.runLinesideReporter)
}

// runLinesideReporter sends this Edge's lineside report every
// linesideReportInterval until the engine stops (reportLinesideLevels).
func (e *Engine) runLinesideReporter() {
	ticker := time.NewTicker(linesideReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C:
			e.reportLinesideLevels()
		}
	}
}

// reportLinesideLevels sends one lineside report, each row's count as of its
// FlushedSeq: the runtime count minus what the accumulator holds unflushed for
// that carrier, and the active pile as the last level the accumulator sent,
// which is what Core holds once it has applied every seq up to FlushedSeq (a
// raw count would show a divergence on every running seat). The unflushed
// snapshot, the level SELECT and the enqueue happen in one instant: under the
// accumulator's flush lock (WithPending), so no flush lands between them, and
// under countMu, which every path that writes a seat's count and records the
// change holds across both, so no tick does.
// PIN: TestReportLinesideLevels_CountIsAsOfFlushedSeqWithoutFlushing, TestReportLinesideLevels_TicksRacingReportsNeverMoveTheStatedCount, TestReportLinesideLevels_FlushesRacingReportsStateTheNetAtFlushedSeq
func (e *Engine) reportLinesideLevels() {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	sink := e.deltaSink()
	if sink == nil {
		if err := e.buildAndEnqueueLinesideReport(uop.Pending{}); err != nil {
			log.Printf("lineside-reporter: %v", err)
		}
		return
	}
	if err := sink.WithPending(e.buildAndEnqueueLinesideReport); err != nil {
		log.Printf("lineside-reporter: %v", err)
	}
}

// buildAndEnqueueLinesideReport reads the levels, states each as of its
// FlushedSeq, and enqueues the report. Runs under countMu and, when there is an
// accumulator, its flush lock.
func (e *Engine) buildAndEnqueueLinesideReport(pending uop.Pending) error {
	levels, err := e.db.ListLinesideLevels()
	if err != nil {
		return fmt.Errorf("list levels: %w", err)
	}

	station := e.cfg.StationID()
	entries := make([]protocol.LinesideLevelEntry, 0, len(levels))
	var unknown []string
	for _, l := range levels {
		// A carrier nobody identified ships no row: the only guess, the claim,
		// is the requested identity. Core then sees the seat unbound and opens
		// an unbound_carrier episode for a carrier it placed there. An empty
		// seat, or a carrier known to be empty, ships a row with no part.
		// PIN: TestReportLinesideLevels_WithholdsAnUnidentifiedCarrier, TestReportLinesideLevels_ShipsAKnownEmptyCarrier
		if !l.PayloadKnown && (l.BinID != nil || l.BucketQty > 0) {
			unknown = append(unknown, l.CoreNodeName)
			continue
		}
		payload := l.PayloadCode
		if !l.PayloadKnown {
			payload = ""
		}
		binUOP := l.BinUOP
		if l.BinID != nil {
			binUOP -= pending.Bin(*l.BinID, l.BinEpoch)
		}
		// The seat's active pile level as Core holds it: the last level the
		// accumulator enqueued for it, when it has one; otherwise the table,
		// which nothing has changed unsent.
		bucketQty := l.BucketQty
		if sent, ok := pending.Bucket(l.CoreNodeName, payload); ok {
			bucketQty = sent
		}
		entries = append(entries, protocol.LinesideLevelEntry{
			CoreNodeName: l.CoreNodeName,
			PayloadCode:  payload,
			BinCount:     l.BinCount,
			BinUOP:       binUOP,
			BucketQty:    bucketQty,
			BinID:        l.BinID,
			BinEpoch:     l.BinEpoch,
			FlushedSeq:   l.FlushedSeq,
		})
	}
	// Loud, because a node dropping out of the report is a seat Core can no
	// longer check, and the operator-visible symptom is nothing at all. A node
	// that stays here across many reports has a carrier no delivery envelope and
	// no person has ever identified.
	if len(unknown) > 0 {
		log.Printf("lineside-reporter: %d node(s) withheld — no established carrier identity: %v",
			len(unknown), unknown)
	}

	env, err := protocol.NewDataEnvelope(
		protocol.SubjectLinesideLevelReport,
		protocol.Address{Role: protocol.RoleEdge, Station: station},
		protocol.Address{Role: protocol.RoleCore},
		&protocol.LinesideLevelReport{
			ReportedAt: time.Now().UTC(),
			Entries:    entries,
		},
	)
	if err != nil {
		return fmt.Errorf("build envelope: %w", err)
	}
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode envelope: %w", err)
	}
	// Snapshot enqueue: this report carries EVERY consuming node, so an unsent
	// predecessor is worthless. Without this, an outage leaves an hour of
	// superseded reports to publish in a burst on recovery — and Core discards
	// most of them for expiry on arrival anyway.
	if err := e.db.EnqueueSnapshotOutbox([][]byte{data}, protocol.SubjectLinesideLevelReport); err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	return nil
}
