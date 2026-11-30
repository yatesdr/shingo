package eta

import (
	"testing"
	"time"

	"shingo/protocol/clock"
)

// TestStamp_ReadsTheProcessClock pins that Stamp and StampFrom measure on
// clock.Now(), the clock order rows are stamped on, and not on wall time. The
// fixture is an empty cache, so Lookup answers defaultTransit, under a manual
// clock a day ahead of wall: a wall-time stamp lands a day early, and a
// wall-time overdue check passes an ETA the process clock has left behind.
//
// Scar: both stamps were once made of time.Now() while every order time shown
// beside the pill came from clock.Now(). On a sim clock running ahead of wall,
// a thirty-second transit got an ETA most of half an hour out, and Edge's
// late and early buckets mis-sorted every pill for the whole run.
//
// serial: swaps the process clock (clock.SetDefault).
func TestStamp_ReadsTheProcessClock(t *testing.T) {
	start := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	prev := clock.Default()
	clock.SetDefault(clock.NewManual(start))
	t.Cleanup(func() { clock.SetDefault(prev) })
	c := NewCache(nil)

	if got, want := Stamp(c, "SRC", "DST"), start.Add(defaultTransit).Format(time.RFC3339); got != want {
		t.Errorf("Stamp = %q, want %q (clock.Now() plus defaultTransit)", got, want)
	}

	// Ten minutes into a two-minute transit: eight minutes overdue on the
	// process clock, so past a one-minute grace.
	overdue := start.Add(-10 * time.Minute)
	if got := StampFrom(c, "SRC", "DST", overdue, time.Minute); got != "" {
		t.Errorf("StampFrom(overdue) = %q, want \"\" (its overdue check reads clock.Now())", got)
	}
	fresh := start.Add(-30 * time.Second)
	if got, want := StampFrom(c, "SRC", "DST", fresh, time.Minute), fresh.Add(defaultTransit).Format(time.RFC3339); got != want {
		t.Errorf("StampFrom(30 s in) = %q, want %q", got, want)
	}
}
