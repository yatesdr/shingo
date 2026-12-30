package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v221 adds station_acts, what Core knows of each act of a station's log
// (protocol.LogAct, a person's press): where its row is, whether the station
// has listed it, the tries, how many were given back, and what it was closed
// with (stationlog's acts.go writes and reads it). Three partial indexes: a
// station's open acts in row order, the acts that name a bin, and the ones given
// up. station_log_exceptions counts the rows a record stands for, and its
// comment says that a row Core could store and not read, judge or count is there
// too. Up mends a table with neither column, and the index that knew the tries
// alone. Down drops the table and the count and puts v200's comment back.
// PIN: TestV221_UpAndDown

// v200ExceptionsComment is v200's comment on station_log_exceptions.
const v200ExceptionsComment = `'The rows of a station''s log page that Core could not store in ` +
	`station_log (v200): one per row, keyed by its station, era and place in the page, with the kind it named ` +
	`('''' when unreadable), the bytes received (raw) and the reason. The page''s other rows apply, and its ` +
	`applied row counts these.'`

// v221Up is migration 221's apply function.
func v221Up(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS station_acts (
			station_uid text NOT NULL,
			act text NOT NULL,
			era bigint NOT NULL,
			row_id bigint NOT NULL,
			kind text NOT NULL,
			bin_id bigint NOT NULL DEFAULT 0,
			listed_at timestamptz,
			stored_at timestamptz,
			tries integer NOT NULL DEFAULT 0,
			tried_at timestamptz,
			closed_at timestamptz,
			status integer,
			sentence text NOT NULL DEFAULT '',
			answer jsonb,
			epoch bigint,
			CONSTRAINT station_acts_pkey PRIMARY KEY (station_uid, act))`,
		`ALTER TABLE station_acts ADD COLUMN IF NOT EXISTS given_back integer NOT NULL DEFAULT 0`,
		`ALTER TABLE station_log_exceptions ADD COLUMN IF NOT EXISTS rows integer NOT NULL DEFAULT 1`,
		`CREATE INDEX IF NOT EXISTS idx_station_acts_open ON station_acts (station_uid, era, row_id) WHERE closed_at IS NULL`,
		`CREATE INDEX IF NOT EXISTS idx_station_acts_bin ON station_acts (bin_id) WHERE bin_id <> 0`,
		`DROP INDEX IF EXISTS idx_station_acts_given_up`,
		`CREATE INDEX idx_station_acts_given_up ON station_acts (closed_at) WHERE tries >= 3 OR given_back >= 15`,
		`COMMENT ON TABLE station_acts IS 'Each act of a station''s log (v221): a person''s LOAD, CLEAR, PUSH, count, ` +
			`hold taken off, home''s clear or request, one row an act by its uuid, with the log row it is at (era, ` +
			`row_id) and the bin it names (0 for none). The request itself is the log row''s body. Core runs an act ` +
			`once it is stored and listed and no act before it that it waits for is open, and closes it once.'`,
		`COMMENT ON COLUMN station_acts.listed_at IS 'When the station named the act as waiting for its answer; NULL ` +
			`where a page has opened it at this row and no list since has named it. Core runs no act the station does not name.'`,
		`COMMENT ON COLUMN station_acts.stored_at IS 'When a page brought the act''s own row; NULL while only a list has ` +
			`named it, and for good where Core could not read the row.'`,
		`COMMENT ON COLUMN station_acts.given_back IS 'How often a try the connection failed was taken back off tries: ` +
			`the connection failed it, not the act. The act is given up at the fifteenth.'`,
		`COMMENT ON COLUMN station_log_exceptions.rows IS 'How many rows of the log the record stands for, from id on: ` +
			`1, or a run of rows the station no longer held and Core never had.'`,
		`COMMENT ON COLUMN station_acts.status IS 'What the act was closed with, as an ask is answered: 200 taken, 4xx ` +
			`refused, 500 Core could not. NULL while it is open, and where it was closed because the station named it no more.'`,
		`COMMENT ON COLUMN station_acts.answer IS 'What the answer carried beside its status and sentence: the ask''s ` +
			`response body and the number told to the seat. The bins'' rows of a refusal are read when it is sent.'`,
		`COMMENT ON COLUMN station_acts.epoch IS 'The load (bins.delta_epoch) the act''s bin was on when Core closed it as ` +
			`one it could not do; NULL else. A bin''s trip out waits while a LOAD Core could not do holds it on that load.'`,
		`COMMENT ON TABLE station_log_exceptions IS 'The rows of a station''s log Core set aside (v200): a row it could ` +
			`not store in station_log, and one it stored and could not read, judge or count, whose effect is left out. One ` +
			`per row, or for a run of rows that never came (rows), keyed by its station, era and place in the log, with the ` +
			`kind it named ('''' when unreadable), the bytes received (raw) and the reason. The page''s other rows apply, ` +
			`and its applied row counts these.'`,
	} {
		if err := migrationExec(tx, "v221", q); err != nil {
			return err
		}
	}
	return nil
}

// v221Verify is v221's post-condition: the table and both counts are there.
// Catalog reads only.
func v221Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "station_acts", "given_back") && schema.ColumnExists(q, "station_log_exceptions", "rows")
}

// v221Down drops the table and the exceptions' count and puts v200's comment
// back.
func v221Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP TABLE IF EXISTS station_acts`,
		`ALTER TABLE station_log_exceptions DROP COLUMN IF EXISTS rows`,
		`COMMENT ON TABLE station_log_exceptions IS ` + v200ExceptionsComment,
	} {
		if err := migrationExec(tx, "v221 down", q); err != nil {
			return err
		}
	}
	return nil
}
