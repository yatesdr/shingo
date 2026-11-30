package eta

import (
	"time"

	"shingo/protocol/clock"
)

// Stamp returns the RFC 3339 time an order on the source/delivery route is
// expected to be delivered: clock.Now() plus cache.Lookup's padded transit
// (the route's p70, else the global p70, else defaultTransit). It returns ""
// for a nil cache. It reads clock.Now(), the clock order rows are stamped on,
// so the ETA and the times Edge shows beside it agree; nothing decides on an
// ETA, it is display.
// PIN: TestStamp_ReadsTheProcessClock
//
// The engine sets it on OrderUpdate.ETA when an order enters in_transit and
// on a board order in transit; Edge parses it back and buckets the pill.
func Stamp(cache *Cache, source, delivery string) string {
	if cache == nil {
		return ""
	}
	d, _ := cache.Lookup(source, delivery)
	if d <= 0 {
		return ""
	}
	return clock.Now().Add(d).UTC().Format(time.RFC3339)
}

// StampFrom is Stamp measured from inTransitAt rather than now, for the
// engine's boot backfill of orders already in transit: an order 30 s into its
// transit gets an ETA 30 s nearer. It returns "" for a nil cache, and when the
// ETA is more than grace behind clock.Now(), which Edge would show as running
// late on first render.
func StampFrom(cache *Cache, source, delivery string, inTransitAt time.Time, grace time.Duration) string {
	if cache == nil {
		return ""
	}
	d, _ := cache.Lookup(source, delivery)
	if d <= 0 {
		return ""
	}
	// inTransitAt comes off an order row, which is sim-stamped, so the "how
	// overdue is this" comparison has to be made on the same clock.
	// PIN: TestStamp_ReadsTheProcessClock
	eta := inTransitAt.Add(d)
	if clock.Now().Sub(eta) > grace {
		return ""
	}
	return eta.UTC().Format(time.RFC3339)
}
