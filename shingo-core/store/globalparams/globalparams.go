// Package globalparamsstore persists the Global Parameter tab's pulls
// (migration v185): one append-only row per robot per pull.
//
// GRAIN: robot per pull, forever — the v184 deviceconfig pattern. The tab
// reads the latest row per robot. params is the FULL flattened set (the
// globalparams project's option B: every value kept, so firmware-default
// drift is visible; a modified-only store measured blind to it). raw_sha256
// is the hash of the RAW response bytes at pull time, provenance only.
//
// Pure SQL on *sql.DB; the read side reaches it through
// store/globalparams.go (the robothours pattern).
package globalparamsstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Pull is one stored pull. Params is the JSONB row set verbatim; it is the
// whole set by design (see the package comment) — no caller ever receives a
// reduced view from here.
type Pull struct {
	Vehicle  string
	PulledAt time.Time
	RawSHA   string
	Params   json.RawMessage
}

// SavePull appends one row. Append-only by design: no upsert, no conflict
// target — history is the point. PulledAt is the caller's stamp verbatim
// (the v184 rule: a default here would silently date a pull at the store's
// clock instead of the pull's).
func SavePull(ctx context.Context, db *sql.DB, p Pull) error {
	_, err := db.ExecContext(ctx, `INSERT INTO robot_globalparams_pulls
			(vehicle_id, pulled_at, raw_sha256, params)
		VALUES ($1, $2, $3, $4)`,
		p.Vehicle, p.PulledAt.UTC(), p.RawSHA, []byte(p.Params))
	if err != nil {
		return fmt.Errorf("globalparams pull save: %w", err)
	}
	return nil
}

// LatestPulls reads the newest row per robot, ordered by vehicle. The
// DISTINCT ON keeps this one index-backed statement rather than N queries.
// "Newest" is the INSERT order (id), not pulled_at: the handler stamps
// wall-clock time, and a backward clock step (NTP correction) would date a
// later pull EARLIER — ordering by pulled_at then serves the stale row as
// latest indefinitely, silently (round 1, indigo-kestrel #2; the v184
// deviceconfig twin shares the shape and is noted for its own stream).
// Inserts are serialized by the handler's pull mutex, so id order is pull
// order.
func LatestPulls(ctx context.Context, db *sql.DB) ([]Pull, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT ON (vehicle_id)
			vehicle_id, pulled_at, raw_sha256, params
		FROM robot_globalparams_pulls
		ORDER BY vehicle_id, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("globalparams latest pulls: %w", err)
	}
	defer rows.Close()
	var out []Pull
	for rows.Next() {
		var p Pull
		if err := rows.Scan(&p.Vehicle, &p.PulledAt, &p.RawSHA, &p.Params); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
