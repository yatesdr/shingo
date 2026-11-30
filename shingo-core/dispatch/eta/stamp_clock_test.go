package eta

import (
	"testing"
	"time"

	"shingo/protocol/clock"
)

// TestStamp_ReadsTheProcessClock pins that Stamp and StampFrom measure on
// clock.Now(), not wall time: under a manual clock a day ahead of wall and an
// empty cache (Lookup answers defaultTransit), a wall-time stamp lands a day
// early and a wall-time overdue check passes an ETA the clock has left behind.
//
// Scar: the stamps were made of time.Now() while the order times beside the
// pill came from clock.Now(); on a sim clock ahead of wall a thirty-second
// transit got an ETA half an hour out and Edge mis-bucketed every pill.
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
