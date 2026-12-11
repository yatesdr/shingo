package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v197 - the Global Parameter tab's pull store: ONE row per robot, the
// LATEST pull — the owner asked for no stored history ("it is the
// practice of storing unneeded data that I don't want"); SavePull upserts
// onto the unique index. params is the FULL flattened #1400 set (measured
// ~552 rows on SJV-SW600, 561 on a divergent firmware), not modified-only
// rows: firmware-default drift is at its own default on every robot and
// leaves no row in a modified-only store. raw_sha256 hashes the response
// bytes at pull time, provenance only.
// PIN: TestSavePullKeepsLatestOnly (store/globalparams, docker).
func v197Up(tx *sql.Tx) error {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS robot_globalparams_pulls (
			id         BIGSERIAL PRIMARY KEY,
			vehicle_id TEXT NOT NULL,
			pulled_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			raw_sha256 TEXT NOT NULL,
			params     JSONB NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_robot_globalparams_pulls_vehicle
			ON robot_globalparams_pulls (vehicle_id)`,
		`COMMENT ON TABLE robot_globalparams_pulls IS 'The Global Parameter tab''s pull store (v197): ONE row per robot — the latest pull; a pull replaces the robot''s row (the 2026-12-11 no-history ruling, applied to Device Config by v198). params is the FULL flattened #1400 set — every value kept, not just modified ones, because a parameter that differs between robots only through firmware-default drift is at its own default on every robot and would leave no row in a modified-only store. raw_sha256 hashes the response bytes at pull time, provenance only: carried for the record, compared by nothing.'`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v197 globalparams pulls: %w", err)
		}
	}
	return nil
}

func v197Verify(q schema.Querier) bool {
	return schema.TableExists(q, "robot_globalparams_pulls")
}

func v197Down(tx *sql.Tx) error {
	// The index is owned by the table; both go together. A database born
	// on the baseline that includes v197 never runs this.
	if _, err := tx.Exec(`DROP TABLE IF EXISTS robot_globalparams_pulls`); err != nil {
		return fmt.Errorf("v197 globalparams pulls down: %w", err)
	}
	return nil
}
