package audit

import (
	"database/sql"
	"fmt"
	"time"

	"shingocore/domain"
	"shingocore/store/stationlog"
)

// cycle_time.go — the read side of cycle time: one query, whose rows
// domain/cycle_time.go differences, buckets and classifies. The differencing is
// not a LAG window here because the rules that decide what a cycle is (which
// reasons count, a blank payload reported not bucketed, no gap across a key
// boundary, a negative gap is clock skew) belong where a unit test reaches them
// without Postgres. There is no dedup pass: every stroke is one row of its
// station's log (stationlog.DrawsSQL), so a dedup would discard real events.

// OpBinUOPDelta is the op tag on an applied BinUOPDelta's ledger row. The
// deleted delta applier wrote it; its rows stand on disk, and the carrier
// rows read past them (partsOnlyOps).
const OpBinUOPDelta = "bin_uop_delta"

// ListCycleEvents returns the strokes a cycle distribution is built from,
// oldest first, and whether the row cap bit: each stroke that moved a cart's
// count, once, with its station and when it was made (stationlog.DrawsSQL's
// at), made and applied since since (the apply bounds the read). The grain is
// the station. The cap keeps the newest contiguous run by made time, so every gap is
// between adjacent events; the bool lets the page say the window narrowed.
// PIN: TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip
// PIN: TestDraws_ALogStrokeIsMadeAtItsReading
func ListCycleEvents(db *sql.DB, since time.Time, limit int) ([]domain.CycleEvent, bool, error) {
	if limit <= 0 {
		limit = 20000
	}
	rows, err := db.Query(`SELECT d.station_uid, d.payload_code, d.reason, d.at
		FROM (`+stationlog.DrawsSQL()+`) d
		WHERE d.applied_at >= $1 AND d.at >= $1
		  AND d.reason IN ($2, $3)
		ORDER BY d.at DESC, d.era DESC, d.id DESC
		LIMIT $4`,
		since, domain.CycleDirectionProduce, domain.CycleDirectionConsume, limit)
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
