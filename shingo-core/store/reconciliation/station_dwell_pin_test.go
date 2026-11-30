package reconciliation

import (
	"testing"

	"shingo/protocol"
)

// TestStationDwellRow_OnlyAStagedStationWaitIsADwell pins stationDwellRow: a
// staged order under station-wait or swap-partner-finished is a dwell with its
// own sentence, told to the station; the same cause on any other status, and
// any other cause on a staged order, is the ordinary stuck row.
//
// Scar: a staged order once stood four sim-hours holding a robot under a bare
// station-wait, read as an ordinary stuck order, and two investigations looked
// for a fence refusing it; nobody had been told it was their turn.
func TestStationDwellRow_OnlyAStagedStationWaitIsADwell(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status protocol.Status
		cause  string
		issue  string // "": the ordinary stuck row
	}{
		{protocol.StatusStaged, causeStationWaitLiteral, "station_wait_dwelling"},
		{protocol.StatusStaged, causeSwapPartnerFinishedLiteral, "swap_survivor_dwelling"},
		{protocol.StatusDispatched, causeStationWaitLiteral, ""},
		{protocol.StatusInTransit, causeSwapPartnerFinishedLiteral, ""},
		{protocol.StatusStaged, "lane-held-dig", ""},
	} {
		issue, action, detail, ok := stationDwellRow(string(tc.status), tc.cause)
		if ok != (tc.issue != "") || issue != tc.issue {
			t.Errorf("stationDwellRow(%s, %s) = %q (ok %v), want %q", tc.status, tc.cause, issue, ok, tc.issue)
			continue
		}
		if ok && (action != "tell_the_station" || detail == "") {
			t.Errorf("stationDwellRow(%s, %s): action %q, detail %q; want tell_the_station and a sentence",
				tc.status, tc.cause, action, detail)
		}
	}
}
