package store

import (
	"fmt"
	"time"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// orphan_trend.go holds the orphan reads a page renders: the rate over time and
// the per-site lane. ListOrphanFindings is unbounded (it answers the level), so
// these are aggregates bounded by bucket count and by station count. The trend
// keys on orders.created_at, the one timestamp every order has, which the rate's
// denominator needs (domain.OrphanBucket gives the reasons).

// OrphanBucket and OrphanSite are domain-owned; www may not import store.
type (
	OrphanBucket = domain.OrphanBucket
	OrphanSite   = domain.OrphanSite
)

// OrphanRateBuckets returns per-bucket orphan and total order counts since
// `since`, keyed on orders.created_at.
//
// Only non-empty buckets come back: www.BuildOrphanTrend generates the full
// series and renders the gaps, keeping "an empty bucket is unmeasured, not zero"
// where a unit test reaches it. COUNT(*) FILTER takes numerator and denominator
// from one scan, so a row created between two queries cannot skew the rate.
// PIN: TestOrphanRateBuckets_BucketsOnCreatedAt
func (db *DB) OrphanRateBuckets(since time.Time, bucket time.Duration) ([]OrphanBucket, error) {
	secs := bucket.Seconds()
	if secs <= 0 {
		return nil, fmt.Errorf("orphan rate buckets: bucket width must be positive, got %s", bucket)
	}

	// The epoch arithmetic is cast to double precision explicitly at both
	// sites. extract(epoch ...) returns numeric on PG 14+ and double precision
	// before it, and to_timestamp takes double precision — left implicit, the
	// query resolves differently across the versions a plant and the dev stack
	// might be running.
	rows, err := db.Query(`
		SELECT to_timestamp(
		           floor(extract(epoch FROM created_at)::double precision / $1::double precision)
		           * $1::double precision) AS bucket_start,
		       COUNT(*) FILTER (WHERE origin_class = $2) AS orphans,
		       COUNT(*) AS orders
		  FROM orders
		 WHERE created_at >= $3
		 GROUP BY bucket_start
		 ORDER BY bucket_start`, secs, protocol.OriginClassOrphan, since)
	if err != nil {
		return nil, fmt.Errorf("orphan rate buckets: %w", err)
	}
	defer rows.Close()

	var out []OrphanBucket
	for rows.Next() {
		var b OrphanBucket
		if err := rows.Scan(&b.Start, &b.Orphans, &b.Orders); err != nil {
			return nil, fmt.Errorf("scan orphan bucket: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SummarizeOrphansBySite returns the orphan lane: per-station live and aged
// counts, worst first.
//
// Live and aged are counted in one pass with FILTER, so Live + Aged equals
// Total while a sweep stamps the table. OldestLive is MIN(created_at) over live
// rows, nil when a station has none. Bounded by station count, so safe to
// render whole. PIN: TestSummarizeOrphansBySite_NullOldestLiveScansAsNil
func (db *DB) SummarizeOrphansBySite() ([]OrphanSite, error) {
	// Grouped by the requester, the value station_id held before v185: a Core
	// actor's orphans (the Kafka test tab's, say) stay under its name.
	rows, err := db.Query(`
		SELECT `+helpers.RequesterSQL("")+` AS st,
		       COUNT(*) FILTER (WHERE orphan_aged_at IS NULL)     AS live,
		       COUNT(*) FILTER (WHERE orphan_aged_at IS NOT NULL) AS aged,
		       COUNT(*)                                           AS total,
		       MIN(created_at) FILTER (WHERE orphan_aged_at IS NULL) AS oldest_live
		  FROM orders
		 WHERE origin_class = $1
		 GROUP BY st
		 ORDER BY live DESC, total DESC, st`, protocol.OriginClassOrphan)
	if err != nil {
		return nil, fmt.Errorf("summarize orphans by site: %w", err)
	}
	defer rows.Close()

	var out []OrphanSite
	for rows.Next() {
		var s OrphanSite
		if err := rows.Scan(&s.StationID, &s.Live, &s.Aged, &s.Total, &s.OldestLive); err != nil {
			return nil, fmt.Errorf("scan orphan site: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
