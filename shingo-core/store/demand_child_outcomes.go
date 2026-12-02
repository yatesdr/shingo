package store

import (
	"fmt"
	"time"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// demand_child_outcomes.go reads what became of each episode's child orders.
// The SQL groups and counts and classifies nothing: it returns the raw (origin,
// status, reached-vendor) tally, and www.ClassifyChild owns every rule, tested
// without Postgres. reached_vendor is computed in the GROUP BY because
// vendor_order_id has unbounded cardinality; the boolean's meaning is
// documented at the classifier. vendor_order_id is NOT NULL with a '' default,
// so the not-equal test has no NULL hole.

// ChildStatusCount is one (episode, status, reached-vendor) tally.
//
// Domain-owned for the depguard reason the whole demand grain is: www may not
// import shingocore/store, so any shape a handler names has to live where a
// handler can reach it.
type ChildStatusCount = domain.ChildStatusCount

// CountChildrenByStatus tallies child orders per episode, per status, per
// whether the fleet vendor ever acknowledged them.
//
// Its scope is ListDemandEpisodes' exactly (open, plus closed inside the
// window), so no listed row lacks its tally. No LIMIT: the window bounds it and
// the GROUP BY collapses each episode to at most statuses × 2 rows, and a LIMIT
// would cut an episode's mix mid-origin.
// PIN: TestCountChildrenByStatus_ScopeMatchesTheBrowser
func (db *DB) CountChildrenByStatus(since time.Time) ([]ChildStatusCount, error) {
	rows, err := db.Query(`
		SELECT o.origin_id, c.status, (c.vendor_order_id <> '') AS reached_vendor,
		       COUNT(*)
		  FROM demand_origins o
		  JOIN orders c ON c.origin_id = o.origin_id
		 WHERE `+helpers.DemandOpenSQL("o")+` OR (`+helpers.DemandSettledSQL("o")+` AND o.closed_at >= $1)
		 GROUP BY o.origin_id, c.status, (c.vendor_order_id <> '')`, since)
	if err != nil {
		return nil, fmt.Errorf("count children by status: %w", err)
	}
	defer rows.Close()

	var out []ChildStatusCount
	for rows.Next() {
		var c ChildStatusCount
		if err := rows.Scan(&c.OriginID, &c.Status, &c.ReachedVendor, &c.Count); err != nil {
			return nil, fmt.Errorf("scan child status count: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
