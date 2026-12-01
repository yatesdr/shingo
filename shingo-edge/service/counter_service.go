package service

import (
	"time"

	"shingoedge/store"
	"shingoedge/store/counters"
)

// CounterService owns the counters aggregate's surface: reporting points (PLC
// tag to style mappings), the counter snapshots polled from those tags, and the
// hourly counts aggregated for production reporting, one data flow grouped in
// the store under store/counters. The engine's polling loops reach *store.DB
// directly. A jump or a reset is counted at the poll like any delta: nothing
// waits on an operator's confirmation.
type CounterService struct {
	db *store.DB
	// loc is the plant's reporting zone. Counts are STORED in UTC hour
	// buckets, so this is used only to turn a plant-local date into the UTC
	// range that covers it, and to label the hours coming back. Nil means UTC,
	// which is what an unconfigured edge reports — visibly wrong rather than
	// plausibly wrong. Captured at construction, like every other consumer of
	// cfg.Timezone, so a change takes effect on restart and the whole process
	// agrees about which clock it is on.
	loc *time.Location
}

// NewCounterService constructs a CounterService wrapping the shared
// *store.DB. loc is the plant reporting zone; nil means UTC.
func NewCounterService(db *store.DB, loc *time.Location) *CounterService {
	if loc == nil {
		loc = time.UTC
	}
	return &CounterService{db: db, loc: loc}
}

// No reporting-point CRUD here: reporting points are written by the counter
// sync (engine/warlink.go) and read by PLC polling (cmd/shingoedge/main.go),
// both straight off *store.DB.

// ── Hourly counts ────────────────────────────────────────────────

// ListHourlyCounts returns the hourly rows for one (process, style) whose UTC
// buckets fall inside the given PLANT-LOCAL calendar date.
func (s *CounterService) ListHourlyCounts(processID, styleID int64, countDate string) ([]counters.HourlyCount, error) {
	from, to, err := counters.DayBounds(countDate, s.loc)
	if err != nil {
		return nil, err
	}
	return s.db.ListHourlyCounts(processID, styleID, from, to)
}

// HourlyTotals returns totals for one (process, PLANT-LOCAL date) keyed by the
// plant-local HOUR OF DAY, summed across styles. Used by the production view,
// which renders them against shift boundaries.
//
// The key is a local hour, not a bucket: the store returns UTC buckets and
// this is where they become the operator's clock. On the autumn DST day two
// UTC buckets map to one local hour, and their totals are summed: that hour
// happened twice.
func (s *CounterService) HourlyTotals(processID int64, countDate string) (map[int]int64, error) {
	from, to, err := counters.DayBounds(countDate, s.loc)
	if err != nil {
		return nil, err
	}
	buckets, err := s.db.HourlyCountTotals(processID, from, to)
	if err != nil {
		return nil, err
	}
	totals := make(map[int]int64, len(buckets))
	for bucket, sum := range buckets {
		totals[time.Unix(bucket, 0).In(s.loc).Hour()] += sum
	}
	return totals, nil
}
