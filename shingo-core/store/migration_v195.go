package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v195 - Cleaning becomes Maintenance, and the schedule dies.
//
// The air-knife cleaning loop was a clock: a setup with a frequency sent the
// robot that had gone longest without a pass. Maintenance is a person's act:
// a person picks a robot and a move point and calls it over, and the robot is
// out of service until someone releases it. Nothing runs on a clock any more,
// so everything the clock needed goes away:
//
//   - cleaning_mission_setup → maintenance_setup, minus frequency and the
//     active_from/active_to hours (never read since v158 - the loop ran
//     around the clock). What remains is what a call-over reads: the move
//     points and the battery floor.
//   - cleaning_missions → maintenance_calls, and it records PEOPLE now:
//     point (where the robot was called to), called_by, released_by. The
//     dispatched/finished pair becomes called_at/released_at; state and
//     reason were the loop's bookkeeping and are dropped. An open call is
//     released_at IS NULL, and one robot can only be in maintenance once
//     (partial unique index).
//   - cleaning_opt_outs → dropped. The opt-out said which robots the
//     interval skipped; with no interval there is nothing to skip.
//
// EVERY STEP GUARDS ITSELF. A database that already carries a renamed table
// or column (a test rig migrated by a branch build, say) skips that step and
// takes the rest, so the chain lands complete whatever state it meets.
//
// DOWN restores the v158 shape: the tables, the dropped columns (empty),
// the opt-outs (empty - the robots they named are gone), and the index
// names. The call rows keep their new columns; a down is for the binary
// rollback, not for history.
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
		{"setup comment", `COMMENT ON TABLE maintenance_setup IS 'The move points and battery floor a call-over picks from (v195, was cleaning_mission_setup v158); read by the call-over doors and the Maintenance tab.'`},
		{"calls comment", `COMMENT ON TABLE maintenance_calls IS 'One row per call-over: a person sent a robot to a move point and it stays out of service until released (v195, was cleaning_missions v158). released_at IS NULL is in maintenance.'`},
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.sql); err != nil {
			return fmt.Errorf("v195 %s: %w", s.name, err)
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
		{"reason", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT ''`},
		{"state", `ALTER TABLE maintenance_calls ADD COLUMN IF NOT EXISTS state text NOT NULL DEFAULT 'finished'`},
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
		{"active_to", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS active_to text NOT NULL DEFAULT '00:00'`},
		{"active_from", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS active_from text NOT NULL DEFAULT '00:00'`},
		{"frequency", `ALTER TABLE maintenance_setup ADD COLUMN IF NOT EXISTS frequency interval NOT NULL DEFAULT '24h'`},
		{"setup name", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'maintenance_setup') THEN
				ALTER TABLE maintenance_setup RENAME TO cleaning_mission_setup;
			END IF; END $$`},
		{"setup key", `DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.table_constraints
				WHERE table_name = 'cleaning_mission_setup' AND constraint_name = 'maintenance_setup_id_check') THEN
				ALTER TABLE cleaning_mission_setup RENAME CONSTRAINT maintenance_setup_id_check TO cleaning_mission_setup_id_check;
			END IF; END $$`},
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.sql); err != nil {
			return fmt.Errorf("v195 down %s: %w", s.name, err)
		}
	}
	return nil
}
