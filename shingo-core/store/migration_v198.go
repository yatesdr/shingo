package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v198 - the Device Config pull store becomes latest-only: the owner's
// no-history decision on v184's DEPLOYED table (unlike v197, born with
// the shape, this prunes what the live period accumulated — max(id) per
// vehicle is the row the tab serves today). The unique index pins
// one-row-per-robot for the store's upsert; the vehicle_time index goes,
// dead weight at one row per vehicle. Down restores the append-only
// SHAPE, not the pruned rows (the v190 convention). The between-pull
// diff the old comments kept history for never shipped and is foreclosed.
// PIN: TestSavePullKeepsLatestOnly (store/deviceconfig, docker).
func v198Up(tx *sql.Tx) error {
	for _, s := range []string{
		`DELETE FROM robot_deviceconfig_pulls
			WHERE id NOT IN (SELECT max(id) FROM robot_deviceconfig_pulls GROUP BY vehicle_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_robot_deviceconfig_pulls_vehicle
			ON robot_deviceconfig_pulls (vehicle_id)`,
		`DROP INDEX IF EXISTS idx_robot_deviceconfig_pulls_vehicle_time`,
		// The table's comment said "pull history, one append-only row per
		// robot per pull"; the shape this leaves is the opposite, and a
		// comment changed later is a migration that applies it again
		// (comments.sql's rule). The statement is comments.sql's row,
		// duplicated here so an upgraded database reads what it now holds.
		`COMMENT ON TABLE robot_deviceconfig_pulls IS 'The Device Config tab''s pull store (v184, latest-only since v198): ONE row per robot — the latest pull; a pull replaces the robot''s row (owner ruling 2026-12-11: a verification tool keeps no pull history). params is the flattened leaf set the matrix reads (a tab open never re-parses a robot''s whole model); config is the SANITIZED whole model: credential values are SHA-256 fingerprints before either column is written, because a robot''s live model carries a wifi password in the clear. model_md5 hashes the raw bytes at pull time, kept as provenance only: the fleet''s status envelope model_md5 matches no robot''s file, so it is not a staleness signal and nothing reads this column for one.'`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v198 deviceconfig latest-only: %w", err)
		}
	}
	return nil
}

func v198Verify(q schema.Querier) bool {
	return schema.IndexExists(q, "idx_robot_deviceconfig_pulls_vehicle")
}

func v198Down(tx *sql.Tx) error {
	for _, s := range []string{
		`DROP INDEX IF EXISTS idx_robot_deviceconfig_pulls_vehicle`,
		`CREATE INDEX IF NOT EXISTS idx_robot_deviceconfig_pulls_vehicle_time
			ON robot_deviceconfig_pulls (vehicle_id, pulled_at DESC)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v198 deviceconfig latest-only down: %w", err)
		}
	}
	return nil
}
