package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v198 - the Device Config pull store becomes latest-only.
//
// The owner's 2026-12-11 retention ruling, applied to v184's table —
// DEPLOYED 2026-11-20 and live at the plants since, so unlike v197 (born
// with the shape) this is a real migration: each robot keeps only its
// LATEST pull. The tabs are verification tools; previous pulls serve
// nothing either one renders ("I don't want to keep previous data... it
// is the practice of storing unneeded data that I don't want").
//
// The DELETE prunes the history the live period accumulated (max(id) per
// vehicle = the newest INSERT = the row the tab serves today); the unique
// index then pins one-row-per-robot, which the store's upsert targets;
// the v184 vehicle_time index is dropped — with one row per vehicle it is
// dead weight on every write. The v2/v3 between-pull diff the old
// comments kept history for never shipped and is foreclosed by the
// ruling.
//
// Down restores the append-only SHAPE, not the pruned rows (the v190
// convention): the unique index goes, the vehicle_time index returns. The
// pruned history is not recoverable — that is the point.
//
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
