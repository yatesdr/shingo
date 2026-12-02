// origin_queries.go — reading orders by the demand episode that caused them.
// ListDemandEpisodes counts an episode's orders ("how many"); this answers
// "which ones": given one demand, every order it spawned, in the order they
// happened. The join is orders.origin_id, stamped forward at the create site
// rather than rebuilt by walking parent_order_id (domain.Order's OriginID says
// why that walk dead-ends), so it reaches a compound child directly.

package orders

import (
	"database/sql"
	"fmt"
)

// ListByOrigin returns every order stamped with originID, oldest first, capped
// at limit, and whether the cap bit. Oldest first, unlike the admin listings:
// "what did this demand cause" reads forward from the moment it asked, so the
// first order, whose lateness explains the rest, heads the page. id breaks a
// created_at tie, since orders minted in one sim tick share a timestamp. The
// cap is reported, as ListDemandEpisodes reports its own, because a truncated
// list shown as complete understates what a demand cost. It runs on
// idx_orders_origin_id (partial, origin_id IS NOT NULL); an empty originID is
// refused rather than issued, since "no origin" is not an episode.
// PIN: TestListByOrigin_ReadsForwardFromTheDemand
// PIN: TestListByOrigin_CapIsReportedNotSilent
// PIN: TestListByOrigin_EmptyOriginIsRejected
func ListByOrigin(db *sql.DB, originID string, limit int) (out []*Order, truncated bool, err error) {
	if originID == "" {
		return nil, false, fmt.Errorf("list orders by origin: empty origin id")
	}
	if limit <= 0 {
		limit = 500
	}

	// limit+1 so the cap can be REPORTED rather than inferred. Asking for
	// exactly limit rows leaves "got limit rows" ambiguous between a full page
	// and a truncated one — ListDemandEpisodes uses the same construction.
	rows, err := db.Query(`SELECT `+SelectCols+`
		  FROM orders
		 WHERE origin_id = $1
		 ORDER BY created_at ASC, id ASC
		 LIMIT $2`, originID, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list orders by origin %s: %w", originID, err)
	}
	defer rows.Close()

	got, err := ScanOrders(rows)
	if err != nil {
		return nil, false, fmt.Errorf("scan orders by origin %s: %w", originID, err)
	}
	if len(got) > limit {
		return got[:limit], true, nil
	}
	return got, false, nil
}
