package audit

import (
	"database/sql"
	"fmt"
	"time"

	"shingocore/domain"
)

// cycle_time.go — the read side of cycle time: one query, whose rows
// domain/cycle_time.go differences, buckets and classifies. The differencing is
// not a LAG window here because the rules that decide what a cycle is (which
// reasons count, a blank payload reported not bucketed, no gap across a key
// boundary, a negative gap is clock skew) belong where a unit test reaches them
// without Postgres. There is no dedup pass, and there should not be one: the
// stale-epoch drop and its "replay — already applied" log line are one event
// logged twice, a genuine replay writes no row, so every row here was applied
// once and a dedup would discard real events.

// OpBinUOPDelta is the op tag on an applied BinUOPDelta, the row written in the
// transaction of the bins.uop_remaining update. The applier writes it as a
// literal in its INSERT, so this is a second spelling, held to the first.
// PIN: TestCycleOpMatchesTheApplier
const OpBinUOPDelta = "bin_uop_delta"

// ListCycleEvents returns the applied delta rows a cycle distribution is built
// from, oldest first, and whether the row cap bit. The station is station_uid,
// where the applied delta INSERT names the counting Edge. The surface is grained
// per station, not yet per (node, payload): node_id is NULL on every row from
// before the applier stamped it, with no honest backfill, so the re-grain waits
// for the column to fill. The cap takes the newest contiguous run (ORDER BY
// DESC, LIMIT), so every gap is between adjacent events; any other cap would
// invent long cycles. The bool lets the page say the window was narrowed.
// PIN: TestCycleSurfaceAwaitsTheNodeRegrain
func ListCycleEvents(db *sql.DB, since time.Time, limit int) ([]domain.CycleEvent, bool, error) {
	if limit <= 0 {
		limit = 20000
	}
	rows, err := db.Query(`SELECT station_uid, payload_code, metadata->>'reason', applied_at
		FROM bin_uop_ledger
		WHERE op = $1
		  AND applied_at >= $2
		  AND metadata->>'reason' IN ($3, $4)
		ORDER BY applied_at DESC
		LIMIT $5`,
		OpBinUOPDelta, since,
		domain.CycleDirectionProduce, domain.CycleDirectionConsume,
		limit)
	if err != nil {
		return nil, false, fmt.Errorf("list cycle events since %s: %w", since.Format(time.RFC3339), err)
	}
	defer rows.Close()

	out := make([]domain.CycleEvent, 0, 512)
	for rows.Next() {
		var station, payload sql.NullString
		var reason sql.NullString
		var at time.Time
		if err := rows.Scan(&station, &payload, &reason, &at); err != nil {
			return nil, false, fmt.Errorf("scan cycle event: %w", err)
		}
		out = append(out, domain.CycleEvent{
			CycleKey: domain.CycleKey{
				Station:   station.String,
				Payload:   payload.String,
				Direction: reason.String,
			},
			At: at,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read cycle events: %w", err)
	}

	truncated := len(out) >= limit

	// Reverse into chronological order. The query is DESC so the cap keeps the
	// NEWEST rows; the differencing wants oldest first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, truncated, nil
}
