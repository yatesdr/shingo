package planttime

import (
	"html/template"
	"testing"
	"time"
)

func chicago(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	return loc
}

// TestFormatPlantLocalOutput pins the rendered string byte for byte, the zone
// label and the RFC3339 data-utc attribute included: both binaries' UIs
// render through Format, and their render tests assert this output.
func TestFormatPlantLocalOutput(t *testing.T) {
	loc := chicago(t)
	// 14:23:01 UTC is 09:23:01 CDT.
	in := time.Date(2026, 9, 5, 14, 23, 1, 0, time.UTC)
	want := template.HTML(`<time data-utc="2026-09-05T14:23:01Z">Sep 5, 2026 09:23 CDT</time>`)
	if got := Format(in, loc); got != want {
		t.Errorf("Format = %q, want %q", got, want)
	}
}

func TestFormatZeroAndNil(t *testing.T) {
	loc := chicago(t)
	if got := Format(time.Time{}, loc); got != template.HTML("-") {
		t.Errorf("Format(zero) = %q, want \"-\"", got)
	}
	if got := FormatPtr(nil, loc); got != template.HTML("-") {
		t.Errorf("FormatPtr(nil) = %q, want \"-\"", got)
	}
	// A non-nil pointer to the zero time must render the same as a zero
	// value — FormatPtr delegates, it does not have its own spelling.
	zv := time.Time{}
	if got := FormatPtr(&zv, loc); got != Format(zv, loc) {
		t.Errorf("FormatPtr(&zero) = %q, want Format(zero) = %q", got, Format(zv, loc))
	}
}

func TestFormatNilLocationFallsBackUTC(t *testing.T) {
	in := time.Date(2026, 9, 5, 14, 23, 1, 0, time.UTC)
	want := template.HTML(`<time data-utc="2026-09-05T14:23:01Z">Sep 5, 2026 14:23 UTC</time>`)
	if got := Format(in, nil); got != want {
		t.Errorf("Format(nil loc) = %q, want %q", got, want)
	}
}

// TestClockVariants pins the time-of-day shapes. These twin the JS
// formatClock in shared/clock.js — change them in both or in neither.
func TestClockVariants(t *testing.T) {
	loc := chicago(t)
	in := time.Date(2026, 9, 5, 14, 23, 1, 500000000, time.UTC)
	if got := Clock(in, loc); got != "09:23" {
		t.Errorf("Clock = %q, want 09:23", got)
	}
	if got := ClockSeconds(in, loc); got != "09:23:01.500" {
		t.Errorf("ClockSeconds = %q, want 09:23:01.500", got)
	}
}

func TestInSentence(t *testing.T) {
	in := time.Date(2026, 12, 23, 7, 12, 0, 0, time.UTC)
	if got := InSentence(in, chicago(t)); got != "Dec 23 at 01:12 CST" {
		t.Errorf("InSentence = %q, want Dec 23 at 01:12 CST", got)
	}
	if got := InSentence(in, nil); got != "Dec 23 at 07:12 UTC" {
		t.Errorf("InSentence with no zone = %q, want it to say UTC", got)
	}
}

// TestDSTBoundary names the convention's known cost: across the US fall-back
// transition one wall-clock hour occurs twice, and only displayLayout's zone
// abbreviation ("01:30 CDT", "01:30 CST") tells the pair apart.
func TestDSTBoundary(t *testing.T) {
	loc := chicago(t)
	first := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)  // 01:30 CDT
	second := time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC) // 01:30 CST
	f1, f2 := Format(first, loc), Format(second, loc)
	if f1 == f2 {
		t.Errorf("fall-back pair renders identically: %q vs %q", f1, f2)
	}
}
