package engine

import (
	"fmt"
	"log"
	"time"

	"shingo/protocol/clock"
	"shingoedge/store"
	"shingoedge/store/counters"
)

// HourlyTracker accumulates counter deltas into hourly buckets in the
// database. It holds no location: buckets are UTC (counters.HourBucket), so
// the writer makes no zone decision and cannot drift from the reader.
type HourlyTracker struct {
	db *store.DB
}

// ReportingLocation resolves the plant's IANA zone (e.g. "America/Chicago"),
// the zone a stored UTC bucket is reported in. It decides nothing stored, so a
// wrong value is cosmetic and fixed by restarting with the right one. An empty
// or invalid zone is UTC, as www.resolvePlantLocation resolves it, not the
// box's own zone; the log names the source, so "which knob made this clock"
// stays answerable from journald.
// Scar: edge-engine-reporting-zone-box-fallback
func ReportingLocation(timezone string) *time.Location {
	if timezone == "" {
		log.Printf("reporting zone: timezone unset in shingoedge.yaml — using UTC. " +
			"Set timezone: to the PLANT zone (the box's OS zone is not it)")
		return time.UTC
	}
	parsed, err := time.LoadLocation(timezone)
	if err != nil {
		log.Printf("reporting zone: invalid timezone %q, using UTC: %v", timezone, err)
		return time.UTC
	}
	return parsed
}

// NewHourlyTracker creates a new HourlyTracker. It takes no timezone, because
// the buckets it writes are UTC.
func NewHourlyTracker(db *store.DB) *HourlyTracker {
	return &HourlyTracker{db: db}
}

// HandleDelta records a counter delta into the current UTC hour bucket, under
// the style the tick was attributed to; a delta with no process or style is
// dropped. A jump or a reset is production like any delta: the PLC is the
// truth. It writes on ex, the count's transaction (Engine.inCountTx), and
// returns the failed write, which rolls the count back.
func (ht *HourlyTracker) HandleDelta(ex counters.DBTX, delta CounterDeltaEvent) error {
	if delta.ProcessID == 0 || delta.StyleID == 0 {
		return nil
	}

	bucket := counters.HourBucket(clock.Now())

	if err := counters.UpsertHourly(ex, delta.ProcessID, delta.StyleID, bucket, delta.Delta); err != nil {
		return fmt.Errorf("hourly tracker upsert: %w", err)
	}
	return nil
}
