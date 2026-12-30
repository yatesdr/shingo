// Package planttime renders timestamps for plant-floor display in the plant's
// wall-clock zone, for Core and the Edge alike: a Core board and an Edge
// station showing one event on two clocks is a defect that reaches the floor.
// Storage is UTC everywhere and the wire is RFC3339 UTC; display is
// plant-local for every viewer, rendered by the server so the first paint is
// final. Date and hour bucketing for reports (the Edge's HourlyTracker) and
// anything on the wire are not here; the input is a resolved time.Location.
package planttime

import (
	"html/template"
	"time"
)

// displayLayout is the one wall-clock format for fixed-instant timestamps on
// both surfaces. It carries the zone's abbreviation, so a misconfigured zone
// shows at a glance.
const displayLayout = "Jan 2, 2006 15:04 MST"

// Format renders one fixed instant for display, plant-local and labeled, in a
// <time> element carrying the instant as RFC3339 UTC. A zero time renders "-",
// the one nil spelling on both surfaces; a nil loc is UTC.
// PIN: TestFormatPlantLocalOutput, TestFormatZeroAndNil
func Format(t time.Time, loc *time.Location) template.HTML {
	if t.IsZero() {
		return template.HTML("-")
	}
	if loc == nil {
		loc = time.UTC
	}
	return template.HTML(`<time data-utc="` + t.UTC().Format(time.RFC3339) + `">` +
		t.In(loc).Format(displayLayout) + `</time>`)
}

// FormatPtr is Format for nullable timestamps. Nil renders "-", Format's
// zero-time spelling.
func FormatPtr(t *time.Time, loc *time.Location) template.HTML {
	if t == nil {
		return template.HTML("-")
	}
	return Format(*t, loc)
}

// Clock renders the time of day plant-local ("15:04"), for wall-clock displays
// and log-style columns. Its JS twin is shared/clock.js formatClock, and the
// two should agree (TestClockVariants).
func Clock(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("15:04")
}

// InSentence writes a fixed instant inside a sentence for a person: its date and
// clock in the plant's zone, with the zone, so a Core with no zone set says UTC
// rather than passing for local time.
// PIN: TestInSentence
func InSentence(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("Jan 2 at 15:04 MST")
}

// ClockSeconds is Clock with seconds, for log views where the ordering of
// near-simultaneous lines is the point.
func ClockSeconds(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("15:04:05.000")
}
