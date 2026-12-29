package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v203 adds what Core computes from each station's log: station_log_verdicts,
// each draw and each row that moves a cart judged once, by key, with its
// verdict (stationlog.Judge) and the cart and parts it moves; bin_declarations,
// each count declared for a cart with its anchor in a station's log, the base
// the fold adds the verdicts to (stationlog.Fold); station_log_corrections, the
// corrections Core built for a station's seats (none sent yet); and
// station_log_applied.acks, the heartbeat acks Core answered a station, which a
// waiting verdict counts. One transaction; down drops all four.
// PIN: TestV203_UpAndDown

// v203Up is migration 203's apply function.
func v203Up(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS station_log_verdicts (
			station_uid text NOT NULL,
			era bigint NOT NULL,
			id bigint NOT NULL,
			kind text NOT NULL,
			seat bigint,
			node text,
			m6_row smallint,
			verdict text NOT NULL,
			cart bigint,
			parts integer NOT NULL DEFAULT 0,
			stay_seq bigint,
			told bigint,
			catch_up boolean NOT NULL DEFAULT false,
			rule_agrees boolean,
			correct_to bigint,
			reason text NOT NULL DEFAULT '',
			lift_seq bigint,
			lift_applied bigint,
			ack_mark bigint,
			decided_at timestamptz NOT NULL DEFAULT now(),
			settled_at timestamptz,
			CONSTRAINT station_log_verdicts_pkey PRIMARY KEY (station_uid, era, id))`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_verdicts_cart ON station_log_verdicts (cart)
			WHERE cart IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_verdicts_waits ON station_log_verdicts (station_uid)
			WHERE verdict = 'waits'`,
		`COMMENT ON TABLE station_log_verdicts IS 'Each row of a station''s log that moves or may move a cart, ` +
			`judged once by its key (v203): a draw by the table of whose parts (m6_row 0 to 8; NULL for a row the ` +
			`fold reads unjudged, a capture), its verdict (stands, charged_to, waits, flagged), the cart it moves and ` +
			`by how many parts (signed, as the cart''s count moves), the stamp of the placement that began that ` +
			`cart''s stay, the seat''s told stamp, whether the rule re-run agrees with the Edge''s outcome, row 4''s ` +
			`cart for the seat, and a waiting row''s lift and ack mark.'`,
		`CREATE TABLE IF NOT EXISTS bin_declarations (
			id bigserial PRIMARY KEY,
			bin_id bigint NOT NULL,
			count integer NOT NULL,
			op text NOT NULL,
			station_uid text,
			era bigint,
			anchor bigint,
			edge boolean NOT NULL DEFAULT false,
			stamp bigint NOT NULL,
			declared_at timestamptz NOT NULL DEFAULT now())`,
		`CREATE INDEX IF NOT EXISTS idx_bin_declarations_bin ON bin_declarations (bin_id, id)`,
		`COMMENT ON TABLE bin_declarations IS 'Each count declared for a cart (v203): the count, the ledger op that ` +
			`wrote it, and its anchor: the log row an Edge count names (edge), the applied row of the station whose ` +
			`node the cart stood at for a count made at Core, or none (station_uid NULL) at no log station''s node; ` +
			`stamp is the placement sequence as the count was recorded. The fold adds to the latest the verdicts ` +
			`above it.'`,
		`CREATE TABLE IF NOT EXISTS station_log_corrections (
			id bigserial PRIMARY KEY,
			station_uid text NOT NULL,
			seat bigint,
			node text NOT NULL,
			kind text NOT NULL,
			cart bigint NOT NULL DEFAULT 0,
			count integer,
			as_of_era bigint NOT NULL,
			as_of bigint NOT NULL,
			cause text NOT NULL,
			state text NOT NULL,
			made_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_corrections_once UNIQUE (station_uid, kind, node, cart, as_of_era, as_of))`,
		`COMMENT ON TABLE station_log_corrections IS 'Each correction Core built for a station''s seat (v203): the ` +
			`cart at the seat (kind seat, 0 for none) or that cart''s count (kind count) as of the station''s row ` +
			`as_of, why, and ` +
			`its state: held (built, not sent) or listed (never sent: the station has more than one live seat on ` +
			`the node).'`,
		`ALTER TABLE station_log_applied ADD COLUMN IF NOT EXISTS acks bigint NOT NULL DEFAULT 0`,
	} {
		if err := migrationExec(tx, "v203", q); err != nil {
			return err
		}
	}
	return nil
}

// v203Verify is v203's post-condition: the three tables and the column are
// there. Catalog reads only.
func v203Verify(q schema.Querier) bool {
	return schema.TableExists(q, "station_log_verdicts") && schema.TableExists(q, "bin_declarations") &&
		schema.TableExists(q, "station_log_corrections") && schema.ColumnExists(q, "station_log_applied", "acks")
}

// v203Down drops the three tables and the column.
func v203Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP TABLE IF EXISTS station_log_verdicts`,
		`DROP TABLE IF EXISTS bin_declarations`,
		`DROP TABLE IF EXISTS station_log_corrections`,
		`ALTER TABLE station_log_applied DROP COLUMN IF EXISTS acks`,
	} {
		if err := migrationExec(tx, "v203 down", q); err != nil {
			return err
		}
	}
	return nil
}
