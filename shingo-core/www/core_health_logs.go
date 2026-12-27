package www

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"shingocore/domain"
)

// core_health_logs.go: what the Core Health strip says of the stations' logs,
// each a row Core counts bins from.

// StationLogLine is a line of the strip's list. Reason is the verdict's
// sentence for it, "" for a line that degrades nothing.
type StationLogLine struct {
	Text   string `json:"text"`
	Reason string `json:"reason,omitempty"`
}

const (
	// logAsideWindow is how far back the strip counts rows set aside and presses
	// given up, and logAsideDegrades how many of a station's in it, the two
	// together, degrade the verdict.
	logAsideWindow   = 24 * time.Hour
	logAsideDegrades = 3
	// logStoodDegrades is how many heartbeats a station's oldest row Core has
	// not applied stands (RegistryEdge.LogStoodAcks) before the strip names it:
	// a page on its way at one heartbeat should be in by the next.
	logStoodDegrades = 3
)

// stationLogLines is a line for each active station whose log waits at a row,
// with since when and why where a page of it failed (LogPageFault), and one for
// each station with rows set aside, or presses Core could not do, in
// logAsideWindow. What could not be read (edgesErr: the registry the edges are of)
// is said, and degrades nothing: it is neither a fault nor its absence.
// PIN: TestCoreHealth_TheStripNamesAStationWhoseLogWaits
// PIN: TestCoreHealth_TheStripCountsTheRowsSetAside
// PIN: TestCoreHealth_TheStripCountsThePressesGivenUp
func (h *Handlers) stationLogLines(edges []domain.RegistryEdge, edgesErr error) []StationLogLine {
	svc := h.engine.NodeService()
	var out []StationLogLine
	if edgesErr != nil {
		out = append(out, StationLogLine{Text: "could not read which stations' logs wait: " + edgesErr.Error()})
	}
	for _, e := range edges {
		if e.Status != "active" || e.LogStoodAcks < logStoodDegrades || e.LogCoreEra == nil || e.LogApplied == nil {
			continue
		}
		l := StationLogLine{Reason: fmt.Sprintf("%s: its counts wait at row %d of its log (era %d)",
			svc.StationName(e.StationUID), *e.LogApplied+1, *e.LogCoreEra)}
		if f, failing := svc.LogPageFault(e.StationUID, *e.LogCoreEra); failing {
			l.Text = fmt.Sprintf("%s since %s: %s", l.Reason, f.Since.In(plantLocation).Format("Jan 02 15:04"), f.Reason)
		} else {
			l.Text = fmt.Sprintf("%s, and no page has applied in %d heartbeats", l.Reason, e.LogStoodAcks)
		}
		out = append(out, l)
	}
	aside, err := svc.CountLogSetAside(logAsideWindow)
	if err != nil {
		out = append(out, StationLogLine{Text: "could not read the rows set aside: " + err.Error()})
	}
	gaveUp, err := svc.CountPressesGivenUp(logAsideWindow)
	if err != nil {
		out = append(out, StationLogLine{Text: "could not read the presses given up: " + err.Error()})
	}
	both := map[string]int{}
	for _, counts := range []map[string]int{aside, gaveUp} {
		for uid, n := range counts {
			both[uid] += n
		}
	}
	for _, uid := range slices.Sorted(maps.Keys(both)) {
		var what []string
		lost := ""
		if n := aside[uid]; n > 0 {
			what = append(what, fmt.Sprintf("%d %s of its log set aside", n, plural(n, "row", "rows")))
			lost = plural(n, ", what it counted is on no bin", ", what they counted is on no bin")
		}
		if n := gaveUp[uid]; n > 0 {
			what = append(what, fmt.Sprintf("%d %s Core could not do", n, plural(n, "press", "presses")))
		}
		said := fmt.Sprintf("%s: %s in the last %d hours", svc.StationName(uid), strings.Join(what, " and "), int(logAsideWindow.Hours()))
		l := StationLogLine{Text: said + lost}
		if both[uid] >= logAsideDegrades {
			l.Reason = said
		}
		out = append(out, l)
	}
	return out
}
