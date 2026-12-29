package messaging

import (
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// The plant-claims direction of the feed digests (Edge → Core). Core keeps, per
// station and process, the digest of the last report that station sent
// (plant_claims_reports), and quotes each station its own digests back on its
// heartbeat ack. The Edge re-sends what differs; Core does not recompute a
// digest from its mirror.

// recordClaimsReport writes a report's row after its mirror replace succeeded,
// with the nodes the replace refused, and says whether the station's refusals
// changed (refused now, or before). A failed write is logged and left: the row
// quotes an older digest, so the Edge re-sends, which retries the write.
// The row is keyed by station and process, the mirror by process alone: a
// second station reporting a process takes the mirror over (HandlePlantClaims)
// and each keeps its own row, quoted its own digest, so neither re-sends what
// it sent. An empty report replaced the process's mirror whole, so it deletes
// every station's row for it, and a station that still has it re-sends.
// PIN: TestScenario_TwoStationsOneProcess_EachSendsOnce
func (s *CoreDataService) recordClaimsReport(env *protocol.Envelope, report *protocol.PlantClaimsReport, refused []string) (refusalsMoved bool) {
	station := ""
	if env != nil { // a message off the wire always has one; some tests pass nil
		station = env.Src.Station
	}
	if len(report.Styles) == 0 {
		gone, err := s.db.DeletePlantClaimsReport(report.ProcessID)
		if err != nil {
			log.Printf("core_handler: plant.claims report row %s: delete: %v", report.ProcessID, err)
			return false
		}
		if len(gone) > 0 && (len(gone) > 1 || gone[0] != station) {
			log.Printf("core_handler: plant.claims %s emptied by %s; the report rows of %s go with the mirror, and a station that still has it re-sends it",
				report.ProcessID, station, strings.Join(gone, ", "))
		}
		return len(gone) > 0 // a refused row may have gone with them
	}
	wasRefused, err := s.db.RecordPlantClaimsReport(report.ProcessID, station, report.Digest, refused, clock.Now().UTC())
	if err != nil {
		log.Printf("core_handler: plant.claims report row %s: %v", report.ProcessID, err)
		return len(refused) > 0
	}
	return wasRefused || len(refused) > 0
}

// claimsFlags is a station's Edges-page flag for each process it and another
// station both report, read from the report rows: it stands while both hold a
// row and goes when one stops (its empty report deletes the process's rows).
// Read, not kept in memory, so a Core restart does not lose it: neither station
// re-sends a report Core quotes back to it, so nothing would raise it again. A
// failed read is a flag of its own, never the absence of one.
func (s *CoreDataService) claimsFlags(station string) []string {
	shared, err := s.db.SharedPlantClaimsReports(station)
	if err != nil {
		log.Printf("core_feeds: plant claims shared by %s: %v", station, err)
		return []string{"plant claims: could not read which processes another station also reports"}
	}
	out := make([]string, 0, len(shared))
	for process, stations := range shared {
		who := strings.Join(stations[:len(stations)-1], ", ") + " and " + stations[len(stations)-1]
		if len(stations) == 2 {
			who = "both " + who
		}
		out = append(out, fmt.Sprintf("process %s reported by %s", process, who))
	}
	return out
}
