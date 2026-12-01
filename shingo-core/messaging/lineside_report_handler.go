package messaging

import (
	"log"

	"shingo/protocol"
	"shingocore/store"
)

// HandleLinesideLevelReport stores the Edge's periodic per-seat lineside report
// and compares it with Core's replica (service.LinesideDivergenceService opens
// and closes report_divergence episodes). The report is a checksum: it triggers
// no evaluation, and every replenishment decision reads Core's count. Each
// entry upserts its edge_lineside_reports row, latest-wins on reported_at, and
// the report is compared only when a row moved, so a redelivered or requeued
// stale report (TypeData has no inbox dedup) opens and closes nothing; a failed
// upsert leaves its entry out. A report with no rows (no consume seat runs) is
// compared only when newer than every row the station has stored.
// PIN: TestLinesideReport_StatementsPerEnvelope, TestLinesideReport_NewerIdenticalValuesStillMovesTheRow,
// TestLinesideReport_UpsertErrorSkipsOnlyThatEntry
func (s *CoreDataService) HandleLinesideLevelReport(env *protocol.Envelope, r *protocol.LinesideLevelReport) {
	// The station is the envelope's, as it is for the register, the heartbeat
	// and every Edge-sent count: the body names none. env is the router's and
	// never nil.
	// PIN: TestLinesideReport_TheStationIsTheEnvelopes.
	station := env.Src.Station
	if station == "" {
		return
	}

	moved := false
	stored := make([]protocol.LinesideLevelEntry, 0, len(r.Entries))
	for _, e := range r.Entries {
		if e.CoreNodeName == "" {
			continue
		}
		m, err := s.db.UpsertEdgeLinesideReport(store.EdgeLinesideReport{
			StationUID:   station,
			CoreNodeName: e.CoreNodeName,
			PayloadCode:  e.PayloadCode,
			ReportedAt:   r.ReportedAt,
		})
		if err != nil {
			log.Printf("core_handler: upsert lineside report station=%s node=%s payload=%s: %v",
				station, e.CoreNodeName, e.PayloadCode, err)
			continue
		}
		moved = moved || m
		stored = append(stored, e)
	}
	if len(r.Entries) == 0 {
		latest, ok, err := s.db.LatestLinesideReportAt(station)
		if err != nil {
			log.Printf("core_handler: lineside report with no rows station=%s: %v (not compared)", station, err)
			return
		}
		moved = !ok || r.ReportedAt.After(latest)
	}

	s.resp.dbg("lineside_level_report station=%s entries=%d moved=%t", station, len(r.Entries), moved)
	if !moved || s.linesideDivergence == nil {
		return
	}
	if _, _, err := s.linesideDivergence.CheckReport(station, stored); err != nil {
		log.Printf("core_handler: lineside report comparison station=%s: %v (no episode opened or closed)", station, err)
	}
}
