package planttime

import (
	"encoding/json"
	"html/template"
	"strconv"
	"time"

	"shingo/protocol/clock"
)

// ServerClock is what the page needs to compute "now" the way the server does:
// every elapsed reading in the UI (live durations, "as of" stamps, the header
// clock) differences against the server's now, never the browser's wall
// clock, which a wrong laptop clock or a sim stack's simulated time would
// skew. On a plant Speed is 1 and this is the server's wall clock.
// PIN: TestServerClock_SimReportsSimulatedNowAndLabelsItself
type ServerClock struct {
	// Now is the server's current time, RFC3339 UTC: simulated on a sim stack,
	// wall time on a plant.
	Now string `json:"now"`
	// Speed is the rate Now advances against the viewer's wall clock. The page
	// extrapolates now + speed x (browserNow - browserNowAtPaint), so a tab
	// left open still reads true (shared/clock.js serverNow).
	Speed float64 `json:"speed"`
	// Sim is whether this is simulated time, so the page can say so.
	Sim bool `json:"sim"`
}

// CurrentServerClock reads the process clock: clock.Now() is a *SimClock on a
// sim stack (installed at startup) and the real clock everywhere else.
func CurrentServerClock() ServerClock {
	sc := ServerClock{Now: clock.Now().UTC().Format(time.RFC3339Nano), Speed: 1}
	if s := clock.AsSimClock(); s != nil {
		sc.Sim = true
		if sp := s.Speed(); sp > 0 {
			sc.Speed = sp
		}
	}
	return sc
}

// ServerClockJS renders the inline the page head carries as
// window.SHINGO_CLOCK, feeding shared/clock.js's clock. Inline and
// synchronous, as window.PLANT_TZ is, so the first paint is right. Marshalled,
// not concatenated, so no value can break the literal.
// PIN: TestServerClockJS_IsParseableJSON
func ServerClockJS() template.JS {
	b, err := json.Marshal(CurrentServerClock())
	if err != nil {
		// Unreachable for three scalars; null degrades the page to the
		// browser clock rather than a syntax error that stops every script.
		return template.JS("null")
	}
	return template.JS(b)
}

// SimBadge renders the marker a sim stack wears next to its clock, with the
// speed multiplier, and nothing on a plant: a sim page otherwise looks like a
// plant's, and "SIM" alone does not say how fast an age on it runs. Absent,
// not hidden, on a plant, so no CSS rule stands between a production page and
// a false claim about itself.
// PIN: TestServerClock_PlantIsWallAtOneTimesAndUnbadged, TestServerClock_SimReportsSimulatedNowAndLabelsItself
func SimBadge(loc *time.Location) template.HTML {
	sc := CurrentServerClock()
	if !sc.Sim {
		return ""
	}
	now, err := time.Parse(time.RFC3339Nano, sc.Now)
	if err != nil {
		now = time.Now()
	}
	speed := strconv.FormatFloat(sc.Speed, 'f', -1, 64)
	return template.HTML(`<span class="sim-badge" title="Simulated time, ` +
		template.HTMLEscapeString(speed) +
		`x wall. Ages and durations on this page are in simulated time.">SIM ` +
		template.HTMLEscapeString(speed) + `&times; &middot; ` +
		template.HTMLEscapeString(Clock(now, loc)) + `</span>`)
}
