package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v200 adds station_log_exceptions, the log rows a page apply could not store
// (stationlog.ApplyPage), each kept with the bytes received and why, keyed as
// the row it stands in for; station_log_eras, where Core closed a station's
// era (stationlog.AnswerHeartbeat); and edge_registry's log_* columns, each
// station's log as its last heartbeat named it and Core's answer. One
// transaction; down drops all three.
// PIN: TestV200_UpAndDown

// v200Up is migration 200's apply function.
func v200Up(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS station_log_exceptions (
			station_uid text NOT NULL,
			era bigint NOT NULL,
			id bigint NOT NULL,
			kind text NOT NULL,
			raw bytea NOT NULL,
			reason text NOT NULL,
			set_aside_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_exceptions_pkey PRIMARY KEY (station_uid, era, id))`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_exceptions_set_aside_at ON station_log_exceptions (set_aside_at)`,
		`COMMENT ON TABLE station_log_exceptions IS 'The rows of a station''s log page that Core could not store in ` +
			`station_log (v200): one per row, keyed by its station, era and place in the page, with the kind it named ` +
			`('''' when unreadable), the bytes received (raw) and the reason. The page''s other rows apply, and its ` +
			`applied row counts these.'`,
		`CREATE TABLE IF NOT EXISTS station_log_eras (
			station_uid text NOT NULL,
			era bigint NOT NULL,
			closed_before bigint NOT NULL,
			closed_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_eras_pkey PRIMARY KEY (station_uid, era))`,
		`COMMENT ON TABLE station_log_eras IS 'Each era of a station''s log Core closed (v200), when the Edge''s file ` +
			`went back: the era, the row it closed before (Core''s rows from it on stay in the era; the Edge''s move to ` +
			`the next), and when. Named on the heartbeat ack to an Edge still writing in the era.'`,
		`ALTER TABLE edge_registry
			ADD COLUMN IF NOT EXISTS log_era bigint,
			ADD COLUMN IF NOT EXISTS log_head bigint,
			ADD COLUMN IF NOT EXISTS log_core_era bigint,
			ADD COLUMN IF NOT EXISTS log_applied bigint,
			ADD COLUMN IF NOT EXISTS log_stood_acks integer NOT NULL DEFAULT 0`,
	} {
		if err := migrationExec(tx, "v200", q); err != nil {
			return err
		}
	}
	return nil
}

// v200Verify is v200's post-condition: the tables and the columns are there.
// Catalog reads only.
func v200Verify(q schema.Querier) bool {
	there := schema.TableExists(q, "station_log_exceptions") && schema.TableExists(q, "station_log_eras")
	for _, c := range v200Columns {
		there = there && schema.ColumnExists(q, "edge_registry", c)
	}
	return there
}

// v200Columns are the edge_registry columns v200 adds.
var v200Columns = []string{"log_era", "log_head", "log_core_era", "log_applied", "log_stood_acks"}

// v200Down drops the two tables and the columns.
func v200Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP TABLE IF EXISTS station_log_exceptions`,
		`DROP TABLE IF EXISTS station_log_eras`,
		`ALTER TABLE edge_registry DROP COLUMN IF EXISTS log_era, DROP COLUMN IF EXISTS log_head,
			DROP COLUMN IF EXISTS log_core_era, DROP COLUMN IF EXISTS log_applied, DROP COLUMN IF EXISTS log_stood_acks`,
	} {
		if err := migrationExec(tx, "v200 down", q); err != nil {
			return err
		}
	}
	return nil
}
