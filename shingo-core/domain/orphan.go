// orphan.go: the read shapes of the orphan findings and their trend. An
// orphan is an order that should have carried a demand origin and did not
// (origin_class = 'orphan'): a reconciliation finding, kept, and not
// auto-attached. The trend is the number to act on; a level is almost always
// non-empty and rarely actionable.
//
// Here rather than in store/ because www may not import shingocore/store.

package domain

import "time"

// OrphanBucket is one time bucket of order creation: how many orders were
// created in it, and how many of those were orphans. Both, because a bare
// orphan count climbs with output at an unchanged failure rate. Both on
// orders.created_at, because orphan_aged_at cannot carry the trend: only aged
// orphans have it (no denominator on that axis), no orphan younger than the
// sweep's grace has it (blind to the recent past), and the sweep stamps it on
// its own schedule, so a widened ticker or a day's outage reshapes the line.
// orphan_aged_at serves OrphanSite's live/aged split, a question about the
// sweep.
// PIN: TestOrphanRateBuckets_BucketsOnCreatedAt
type OrphanBucket struct {
	// Start is the bucket's left edge, keyed on orders.created_at.
	Start time.Time

	// Orphans is orders created in this bucket with origin_class = 'orphan'.
	// A real measured count including zero: a bucket that had orders and none
	// of them orphaned is the healthy reading and renders as 0, not as an
	// absence.
	Orphans int

	// Orders is every order created in this bucket: the denominator. Zero is
	// not a zero rate: a bucket with no rows is unmeasured, which the style
	// guide files under no data (docs/ui-style-guide/06-data-visualization.md),
	// since 0% is also what a dead feed would read.
	Orders int
}

// OrphanSite is the orphan bucket for one station.
//
// The live/aged split is derived from orphan_aged_at IS NULL rather than stored
// as a class, because origin_class already answers a different question — how
// this order related to a demand at create time, a fact that stays true —
// and a sweep that rewrote it would overwrite a fact with a derivation.
type OrphanSite struct {
	StationID string

	// Live is findings nobody has stopped asking about. These are the
	// actionable ones.
	Live int

	// Aged is findings the sweep has retired. Still recorded, not deleted:
	// the bucket is the evidence that a reconciliation gap existed.
	Aged int

	Total int

	// OldestLive is when the oldest still-live finding was created, or nil when
	// there are none. Nil is not a zero time: a station with no live orphans
	// and a station whose oldest live orphan arrived at the epoch are different
	// readings, and time.Time's zero value cannot tell them apart.
	// PIN: TestSummarizeOrphansBySite_NullOldestLiveScansAsNil
	OldestLive *time.Time
}
