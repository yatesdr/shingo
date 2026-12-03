package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v195 - Cleaning becomes Maintenance, and the schedule dies.
//
// The air-knife loop was a clock; maintenance is a person's act: pick a robot
// and a move point, call it over, release it later. cleaning_mission_setup
// becomes maintenance_setup minus frequency and the never-read hours;
// cleaning_missions becomes maintenance_calls recording PEOPLE (point,
// called_by, released_by; state and reason dropped) with one open call per
// robot; cleaning_opt_outs is dropped. Every step guards itself, so a
// database already carrying a renamed table takes the rest.
func v195Up(tx *sql.Tx) error {
	steps := []struct {
		name string
		sql  string
	}{
		{"rename setup", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'cleaning_mission_setup') THEN
				ALTER TABLE cleaning_mission_setup RENAME TO maintenance_setup;
			END IF; END $$`},
		{"setup constraint", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.table_constraints
				WHERE table_name = 'maintenance_setup' AND constraint_name = 'cleaning_mission_setup_id_check') THEN
				ALTER TABLE maintenance_setup RENAME CONSTRAINT cleaning_mission_setup_id_check TO maintenance_setup_id_check;
			END IF; END $$`},
		{"drop frequency", `ALTER TABLE maintenance_setup DROP COLUMN IF EXISTS frequency`},
		{"drop active_from", `ALTER TABLE maintenance_setup DROP COLUMN IF EXISTS active_from`},
		{"drop active_to", `ALTER TABLE maintenance_setup DROP COLUMN IF EXISTS active_to`},
		{"rename missions", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'cleaning_missions') THEN
				ALTER TABLE cleaning_missions RENAME TO maintenance_calls;
			END IF; END $$`},
		{"calls key", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.table_constraints
				WHERE table_name = 'maintenance_calls' AND constraint_name = 'cleaning_missions_pkey') THEN
				ALTER TABLE maintenance_calls RENAME CONSTRAINT cleaning_missions_pkey TO maintenance_calls_pkey;
			END IF; END $$`},
		{"calls sequence", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.sequences WHERE sequence_name = 'cleaning_missions_id_seq') THEN
				ALTER SEQUENCE cleaning_missions_id_seq RENAME TO maintenance_calls_id_seq;
			END IF; END $$`},
		{"drop state", `ALTER TABLE maintenance_calls DROP COLUMN IF EXISTS state`},
		{"drop reason", `ALTER TABLE maintenance_calls DROP COLUMN IF EXISTS reason`},
		{"called_at", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_name = 'maintenance_calls' AND column_name = 'dispatched_at') THEN
				ALTER TABLE maintenance_calls RENAME COLUMN dispatched_at TO called_at;
			END IF; END $$`},
		{"released_at", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_name = 'maintenance_calls' AND column_name = 'finished_at') THEN
				ALTER TABLE maintenance_calls RENAME COLUMN finished_at TO released_at;
			END IF; END $$`},
		{"point", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS point text NOT NULL DEFAULT ''`},
		{"called_by", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS called_by text NOT NULL DEFAULT ''`},
		{"released_by", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS released_by text NOT NULL DEFAULT ''`},
		{"time index", `ALTER INDEX IF EXISTS idx_cleaning_missions_time RENAME TO idx_maintenance_calls_time`},
		{"vehicle index", `ALTER INDEX IF EXISTS idx_cleaning_missions_vehicle_time RENAME TO idx_maintenance_calls_vehicle_time`},
		{"one open call per robot", `CREATE UNIQUE INDEX IF NOT EXISTS uq_maintenance_calls_open
			ON maintenance_calls (vehicle_id) WHERE released_at IS NULL`},
		{"drop opt-outs", `DROP TABLE IF EXISTS cleaning_opt_outs`},
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.sql); err != nil {
			return fmt.Errorf("v195 %s: %w", s.name, err)
		}
	}
	// The renamed tables' comments, read from comments.sql and applied AFTER
	// the renames: the comments name the maintenance tables, which do not
	// exist until this migration's renames have run — a step built before the
	// loop would check existence against the v184 names and silently drop
	// them. ONLY these two: comments.sql is the v185 comment set, and the
	// migrations above it own their comment changes (v186's
	// plant_claims_reports, v188's edge_registry) — applying the file whole
	// here would revert them on every vintage this migration walks up.
	for _, prefix := range []string{"COMMENT ON TABLE maintenance_setup IS ", "COMMENT ON TABLE maintenance_calls IS "} {
		c, err := v185Comment(prefix)
		if err != nil {
			return fmt.Errorf("v195 %s: %w", prefix, err)
		}
		if _, err := tx.Exec(c); err != nil {
			return fmt.Errorf("v195 %s: %w", prefix, err)
		}
	}
	return nil
}

func v195Verify(q schema.Querier) bool {
	return schema.TableExists(q, "maintenance_setup") &&
		schema.TableExists(q, "maintenance_calls") &&
		schema.TableAbsent(q, "cleaning_opt_outs") &&
		schema.ColumnExists(q, "maintenance_setup", "min_battery") &&
		schema.ColumnAbsent(q, "maintenance_setup", "frequency") &&
		schema.ColumnExists(q, "maintenance_calls", "point") &&
		schema.ColumnExists(q, "maintenance_calls", "called_at") &&
		schema.ColumnExists(q, "maintenance_calls", "released_at") &&
		schema.ColumnExists(q, "maintenance_calls", "called_by") &&
		schema.ColumnExists(q, "maintenance_calls", "released_by") &&
		schema.IndexExists(q, "uq_maintenance_calls_open")
}

func v195Down(tx *sql.Tx) error {
	steps := []struct {
		name string
		sql  string
	}{
		{"opt-outs", `CREATE TABLE IF NOT EXISTS cleaning_opt_outs (vehicle_id text NOT NULL, CONSTRAINT cleaning_opt_outs_pkey PRIMARY KEY (vehicle_id))`},
		{"open index", `DROP INDEX IF EXISTS uq_maintenance_calls_open`},
		{"vehicle index", `ALTER INDEX IF EXISTS idx_maintenance_calls_vehicle_time RENAME TO idx_cleaning_missions_vehicle_time`},
		{"time index", `ALTER INDEX IF EXISTS idx_maintenance_calls_time RENAME TO idx_cleaning_missions_time`},
		{"released_by", `ALTER TABLE maintenance_calls DROP COLUMN IF EXISTS released_by`},
		{"called_by", `ALTER TABLE maintenance_calls DROP COLUMN IF EXISTS called_by`},
		{"point", `ALTER TABLE maintenance_calls DROP COLUMN IF EXISTS point`},
		{"finished_at", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_name = 'maintenance_calls' AND column_name = 'released_at') THEN
				ALTER TABLE maintenance_calls RENAME COLUMN released_at TO finished_at;
			END IF; END $$`},
		{"dispatched_at", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_name = 'maintenance_calls' AND column_name = 'called_at') THEN
				ALTER TABLE maintenance_calls RENAME COLUMN called_at TO dispatched_at;
			END IF; END $$`},
		// The v184 columns carried no default: added with one for the rows
		// that are there, the default dropped after, so the shape is v184's.
		{"reason", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT ''`},
		{"reason default off", `ALTER TABLE maintenance_calls ALTER COLUMN reason DROP DEFAULT`},
		{"state", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS state text NOT NULL DEFAULT 'finished'`},
		{"state default off", `ALTER TABLE maintenance_calls ALTER COLUMN state DROP DEFAULT`},
		{"missions name", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'maintenance_calls') THEN
				ALTER TABLE maintenance_calls RENAME TO cleaning_missions;
			END IF; END $$`},
		{"missions key", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.table_constraints
				WHERE table_name = 'cleaning_missions' AND constraint_name = 'maintenance_calls_pkey') THEN
				ALTER TABLE cleaning_missions RENAME CONSTRAINT maintenance_calls_pkey TO cleaning_missions_pkey;
			END IF; END $$`},
		{"missions sequence", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.sequences WHERE sequence_name = 'maintenance_calls_id_seq') THEN
				ALTER SEQUENCE maintenance_calls_id_seq RENAME TO cleaning_missions_id_seq;
			END IF; END $$`},
		{"active_to", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS active_to time without time zone NOT NULL DEFAULT '00:00'`},
		{"active_to default off", `ALTER TABLE maintenance_setup ALTER COLUMN active_to DROP DEFAULT`},
		{"active_from", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS active_from time without time zone NOT NULL DEFAULT '00:00'`},
		{"active_from default off", `ALTER TABLE maintenance_setup ALTER COLUMN active_from DROP DEFAULT`},
		{"frequency", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS frequency interval NOT NULL DEFAULT '24h'`},
		{"frequency default off", `ALTER TABLE maintenance_setup ALTER COLUMN frequency DROP DEFAULT`},
		{"setup name", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'maintenance_setup') THEN
				ALTER TABLE maintenance_setup RENAME TO cleaning_mission_setup;
			END IF; END $$`},
		{"setup key", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.table_constraints
				WHERE table_name = 'cleaning_mission_setup' AND constraint_name = 'maintenance_setup_id_check') THEN
				ALTER TABLE cleaning_mission_setup RENAME CONSTRAINT maintenance_setup_id_check TO cleaning_mission_setup_id_check;
			END IF; END $$`},
		// The comments travel with the renames: a re-run of v185 at a later
		// version applied them to the maintenance names, and the renames back
		// carried them here — a v184 database carried none.
		{"missions comment off", `COMMENT ON TABLE cleaning_missions IS NULL`},
		{"setup comment off", `COMMENT ON TABLE cleaning_mission_setup IS NULL`},
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.sql); err != nil {
			return fmt.Errorf("v195 down %s: %w", s.name, err)
		}
	}
	return nil
}
