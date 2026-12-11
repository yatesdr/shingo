// Package globalparamsstore persists the Global Parameter tab's pulls
// (migration v197): ONE row per robot — the LATEST pull.
//
// GRAIN: robot, latest pull only (owner ruling 2026-12-11: the tab is a
// verification tool and keeps no pull history — a new pull replaces the
// robot's row; "it is the practice of storing unneeded data that I don't
// want"). params is the FULL flattened set (the globalparams project's
// option B: every value kept, so firmware-default drift is visible; a
// modified-only store measured blind to it). raw_sha256 is the hash of the
// RAW response bytes at pull time, provenance only.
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

// SavePull replaces this robot's pull — the latest only, by the owner's
// 2026-12-11 no-history ruling. The upsert targets the unique index on
// vehicle_id, so the one-row-per-robot invariant is held by the database,
// not by caller discipline. PulledAt is the caller's stamp verbatim (the
// v184 rule: a default here would silently date a pull at the store's
// clock instead of the pull's).
func SavePull(ctx context.Context, db *sql.DB, p Pull) error {
	_, err := db.ExecContext(ctx, `INSERT INTO robot_globalparams_pulls
			(vehicle_id, pulled_at, raw_sha256, params)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (vehicle_id) DO UPDATE SET
			pulled_at = EXCLUDED.pulled_at,
			raw_sha256 = EXCLUDED.raw_sha256,
			params = EXCLUDED.params`,
		p.Vehicle, p.PulledAt.UTC(), p.RawSHA, []byte(p.Params))
	if err != nil {
		return fmt.Errorf("globalparams pull save: %w", err)
	}
	return nil
}

// LatestPulls reads every robot's row, ordered by vehicle. With one row per
// robot (the unique index — this package's own writes cannot add a second)
// the DISTINCT ON is belt, kept because the statement stays one
// index-backed query rather than N; the id tiebreak documents that "latest"
// is the newest INSERT, never the wall clock.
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
