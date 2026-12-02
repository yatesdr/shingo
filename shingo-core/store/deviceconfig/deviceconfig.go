// Package deviceconfigstore holds the Device Config tab's pulls
// (robot_deviceconfig_pulls): one append-only row per robot per pull, kept for
// ever. The tab reads the latest row per robot; nothing reads the older rows or
// the config column yet. params is the flattened leaf set the matrix reads, so
// a tab open never re-parses a model; config is the sanitized whole model (the
// pull handler runs deviceconfig.Sanitize before either column is written, so a
// credential is stored as its fingerprint). model_md5 hashes the raw bytes at
// pull time as provenance: it matches no robot's file on the wire, so it is no
// staleness signal. The store reaches it through store/deviceconfig.go.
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

// SavePull appends one row: no upsert, no conflict target, because the history
// is the point. PulledAt is the caller's stamp verbatim (the pull handler sets
// it); a default here would date a pull at the database's clock, not the pull's.
func SavePull(ctx context.Context, db *sql.DB, p Pull, config json.RawMessage) error {
	_, err := db.ExecContext(ctx, `INSERT INTO robot_deviceconfig_pulls
			(vehicle_id, pulled_at, model_md5, params, config)
		VALUES ($1, $2, $3, $4, $5)`,
		p.Vehicle, p.PulledAt.UTC(), p.ModelMD5, []byte(p.Params), []byte(config))
	if err != nil {
		return fmt.Errorf("deviceconfig pull save: %w", err)
	}
	return nil
}

// LatestPulls reads the newest row per robot, ordered by vehicle, in one
// DISTINCT ON statement rather than a query per robot.
// PIN: TestLatestPullsReturnsNewestPerVehicle
func LatestPulls(ctx context.Context, db *sql.DB) ([]Pull, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT ON (vehicle_id)
			vehicle_id, pulled_at, model_md5, params
		FROM robot_deviceconfig_pulls
		ORDER BY vehicle_id, pulled_at DESC`)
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
