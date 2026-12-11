// Package deviceconfigstore persists the Device Config tab's pulls
// (robot_deviceconfig_pulls, born on the baseline's v184 and pruned to
// latest-only by migration v198): ONE row per robot — the LATEST pull.
//
// GRAIN: robot, latest pull only (owner ruling 2026-12-11: the tab is a
// verification tool and keeps no pull history — a new pull replaces the
// robot's row; "it is the practice of storing unneeded data that I don't
// want"; v198 pruned the rows the live period had accumulated). params is
// the flattened leaf set the matrix reads — a tab open never re-parses
// 14 × 330 KB — and config is the SANITIZED whole model (credential values
// are fingerprints before either column is written; the pull handler runs
// deviceconfig.Sanitize first). model_md5 is the hash of the RAW bytes at
// pull time, kept as provenance: measured live 2026-11-19 it matches no
// robot's file on the wire, so it is carried for the record, not as a
// staleness signal.
//
// Pure SQL on *sql.DB; the read side reaches it through
// store/deviceconfig.go (the robothours pattern).
package deviceconfigstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Pull is one stored pull. Params is the JSONB leaf set verbatim. Pull has no
// config field, so LatestPulls cannot drag the whole model into a tab open.
type Pull struct {
	Vehicle  string
	PulledAt time.Time
	ModelMD5 string
	Params   json.RawMessage
}

// SavePull replaces this robot's pull — the latest only, by the owner's
// 2026-12-11 no-history ruling. The upsert targets the unique index on
// vehicle_id (migration v198), so the one-row-per-robot invariant is held
// by the database, not by caller discipline. PulledAt is the caller's stamp
// verbatim (both callers set it; a default here would silently date a pull
// at the store's clock instead of the pull's).
func SavePull(ctx context.Context, db *sql.DB, p Pull, config json.RawMessage) error {
	_, err := db.ExecContext(ctx, `INSERT INTO robot_deviceconfig_pulls
			(vehicle_id, pulled_at, model_md5, params, config)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (vehicle_id) DO UPDATE SET
			pulled_at = EXCLUDED.pulled_at,
			model_md5 = EXCLUDED.model_md5,
			params = EXCLUDED.params,
			config = EXCLUDED.config`,
		p.Vehicle, p.PulledAt.UTC(), p.ModelMD5, []byte(p.Params), []byte(config))
	if err != nil {
		return fmt.Errorf("deviceconfig pull save: %w", err)
	}
	return nil
}

// LatestPulls reads every robot's row, ordered by vehicle. With one row per
// robot (the v198 unique index — this package's own writes cannot add a
// second) the DISTINCT ON is belt, kept because the statement stays one
// index-backed query rather than N; the id tiebreak documents that "latest"
// is the newest INSERT, never the wall clock.
// PIN: TestSavePullKeepsLatestOnly
func LatestPulls(ctx context.Context, db *sql.DB) ([]Pull, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT ON (vehicle_id)
			vehicle_id, pulled_at, model_md5, params
		FROM robot_deviceconfig_pulls
		ORDER BY vehicle_id, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("deviceconfig latest pulls: %w", err)
	}
	defer rows.Close()
	var out []Pull
	for rows.Next() {
		var p Pull
		if err := rows.Scan(&p.Vehicle, &p.PulledAt, &p.ModelMD5, &p.Params); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
