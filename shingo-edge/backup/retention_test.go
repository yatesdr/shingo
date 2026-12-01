package backup

import (
	"testing"
	"time"
)

func TestRetainedKeysKeepsLatestAndBuckets(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 3, 21, 15, 0, 0, 0, time.UTC)
	items := []SnapshotInfo{
		{Key: "latest", CreatedAt: timePtr(base)},
		{Key: "hour-1", CreatedAt: timePtr(base.Add(-1 * time.Hour))},
		{Key: "hour-2", CreatedAt: timePtr(base.Add(-2 * time.Hour))},
		{Key: "day-1", CreatedAt: timePtr(base.Add(-24 * time.Hour))},
		{Key: "week-1", CreatedAt: timePtr(base.Add(-7 * 24 * time.Hour))},
		{Key: "month-1", CreatedAt: timePtr(base.AddDate(0, -1, 0))},
	}

	keep := retainedKeys(items, 2, 2, 1, 1)

	for _, key := range []string{"latest", "hour-1", "day-1"} {
		if _, ok := keep[key]; !ok {
			t.Fatalf("expected key %q to be retained", key)
		}
	}
	if _, ok := keep["hour-2"]; ok {
		t.Fatalf("expected older hourly snapshot to be pruned")
	}
	if len(keep) < 3 {
		t.Fatalf("expected at least three retained snapshots, got %d", len(keep))
	}
}

// TestRetainedKeys_AWeekIsItsCalendarAndISOYearAndWeek pins the weekly bucket:
// one snapshot per calendar year, ISO year and ISO week. December 29 and 30,
// 2026 fall in one bucket; January 1, 2027 is the same ISO week (2026-W53) in
// another calendar year, so it is a bucket of its own.
func TestRetainedKeys_AWeekIsItsCalendarAndISOYearAndWeek(t *testing.T) {
	t.Parallel()
	at := func(m time.Month, d, y int) *time.Time { return timePtr(time.Date(y, m, d, 12, 0, 0, 0, time.UTC)) }
	items := []SnapshotInfo{
		{Key: "latest", CreatedAt: at(time.January, 20, 2027)},
		{Key: "jan-1", CreatedAt: at(time.January, 1, 2027)},
		{Key: "dec-30", CreatedAt: at(time.December, 30, 2026)},
		{Key: "dec-29", CreatedAt: at(time.December, 29, 2026)},
	}
	keep := retainedKeys(items, 0, 0, 3, 0)
	for _, key := range []string{"latest", "jan-1", "dec-30"} {
		if _, ok := keep[key]; !ok {
			t.Errorf("%s was not kept: %v", key, keep)
		}
	}
	if _, ok := keep["dec-29"]; ok || len(keep) != 3 {
		t.Errorf("kept %v, want latest, jan-1 and dec-30 (dec-29 shares dec-30's week)", keep)
	}
}

func timePtr(v time.Time) *time.Time { return &v }
