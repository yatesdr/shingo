// System-wide in-loop totals for threshold-replenishment math: how many bins
// of a payload are physically in the loop, at storage, in transit, staged at a
// line or being filled at a loader, a bin part-consumed at the line included
// (PreflightAvailability is "available for sourcing now"). Out of the loop:
// flagged, maintenance and retired bins; no node filter, so an empty at the
// loader counts. A reject-list, spelled once (outOfLoopFilterSQL): a sourcing
// reader fails closed on an unknown status, a physical count fails open,
// since under-reporting stock that is there is the wrong error for a count;
// TestNoBinStatusRejectListSurvives (store/bins) names this file as its one
// frozen exception.

package service

import (
	"context"
	"fmt"
)

// outOfLoopFilterSQL is the lifecycle filter both system totals compose: the
// statuses production cannot rely on, so their bins are not loop inventory.
const outOfLoopFilterSQL = `status NOT IN ('flagged', 'maintenance', 'retired')`

// PayloadSystemUOP is the per-payload UOP total returned by
// SystemUOPForPayload: parts in the loop, not bins.
type PayloadSystemUOP struct {
	PayloadCode string `json:"payload_code"`
	BinUOP      int    `json:"bin_uop"`    // SUM(bins.uop_remaining)
	BucketUOP   int    `json:"bucket_uop"` // SUM(lineside_buckets.qty) over active piles
	TotalUOP    int    `json:"total_uop"`  // BinUOP + BucketUOP
}

// SystemUOPForPayloadResult carries per-payload UOP totals.
type SystemUOPForPayloadResult struct {
	Counts []PayloadSystemUOP `json:"counts"`
}

// SystemUOPForPayload returns the total in-loop UOP for each payload: the
// bins' remaining UOP plus the active lineside piles' qty (bucket.qty is UOP;
// a stranded pile never counts), which the UOP-threshold monitor compares
// with demand_registry.replenish_uop_threshold to decide on retrieve orders.
// Bins are filtered by outOfLoopFilterSQL, and a carrier stamped
// undeclared_carrier_at is left out, since nothing can fetch it. Every caller
// is reorder-facing (the monitor, the inventory page's rollup, the
// sourceability loader sample), so all three agree. Empty payload codes are
// rejected.
// PIN: TestSystemUOPForPayload_ExcludesOutOfLoop
func (s *InventoryService) SystemUOPForPayload(ctx context.Context, payloads []string) (SystemUOPForPayloadResult, error) {
	result := SystemUOPForPayloadResult{
		Counts: make([]PayloadSystemUOP, 0, len(payloads)),
	}
	if len(payloads) == 0 {
		return result, nil
	}

	type acc struct {
		bins    int
		buckets int
	}
	counts := make(map[string]*acc, len(payloads))
	for _, p := range payloads {
		if p == "" {
			return result, fmt.Errorf("system-uop: empty payload code in request")
		}
		counts[p] = &acc{}
	}

	placeholders := make([]byte, 0, len(payloads)*4)
	args := make([]any, 0, len(payloads))
	for i, p := range payloads {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '$')
		placeholders = append(placeholders, []byte(fmt.Sprintf("%d", i+1))...)
		args = append(args, p)
	}
	in := string(placeholders)

	// Bin sum, by outOfLoopFilterSQL, less a carrier stamped
	// undeclared_carrier_at: no sourcing reader fetches its parts, so the reorder
	// level cannot wait on them. It still counts on /material-flags.
	// Scar: service-undeclared-carrier-leaves-the-loop
	binQuery := `SELECT payload_code, COALESCE(SUM(uop_remaining), 0) AS total
		FROM bins
		WHERE payload_code IN (` + in + `)
		  AND ` + outOfLoopFilterSQL + `
		  AND undeclared_carrier_at IS NULL
		GROUP BY payload_code`
	binRows, err := s.db.QueryContext(ctx, binQuery, args...)
	if err != nil {
		return result, fmt.Errorf("system-uop: bins query: %w", err)
	}
	for binRows.Next() {
		var code string
		var n int
		if err := binRows.Scan(&code, &n); err != nil {
			binRows.Close()
			return result, fmt.Errorf("system-uop: bins scan: %w", err)
		}
		if a, ok := counts[code]; ok {
			a.bins = n
		}
	}
	binRows.Close()
	if err := binRows.Err(); err != nil {
		return result, fmt.Errorf("system-uop: bins rows: %w", err)
	}

	// Bucket sum: active piles only. A pile is on-hand from the pull until its
	// node's cutover, when the Edge strands it; a stranded row is a count-anomaly
	// record that counts on neither side. The state is a column the Edge sets, so
	// the rule is one predicate here and one on the Edge.
	bucketQuery := `SELECT lb.payload_code, COALESCE(SUM(lb.qty), 0) AS total
		FROM lineside_buckets lb
		WHERE lb.payload_code IN (` + in + `)
		  AND lb.state = 'active'
		GROUP BY lb.payload_code`
	bucketRows, err := s.db.QueryContext(ctx, bucketQuery, args...)
	if err != nil {
		return result, fmt.Errorf("system-uop: buckets query: %w", err)
	}
	for bucketRows.Next() {
		var code string
		var n int
		if err := bucketRows.Scan(&code, &n); err != nil {
			bucketRows.Close()
			return result, fmt.Errorf("system-uop: buckets scan: %w", err)
		}
		if a, ok := counts[code]; ok {
			a.buckets = n
		}
	}
	bucketRows.Close()
	if err := bucketRows.Err(); err != nil {
		return result, fmt.Errorf("system-uop: buckets rows: %w", err)
	}

	for _, p := range payloads {
		a := counts[p]
		result.Counts = append(result.Counts, PayloadSystemUOP{
			PayloadCode: p,
			BinUOP:      a.bins,
			BucketUOP:   a.buckets,
			TotalUOP:    a.bins + a.buckets,
		})
	}
	return result, nil
}
