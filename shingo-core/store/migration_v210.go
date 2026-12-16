package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v210 keeps what an era close needs read after it. station_log_eras gains
// next_era, the era a close moved the station into (stationlog's recordClose),
// and declared_through, the highest bin_declarations id when it closed, which
// orders a person's count after the close with no clock; both NULL for an
// open era and a close before v210. station_log_first_since_close holds the
// rows the page apply judges a counter's first count since a close: their
// draws are flagged, and the readers that count leave them out. The comments
// say a closed era's rows count as Core counted them, and name m6_row 9. Down
// drops the columns and the table and puts back v201's and v203's comments.
// One transaction.
// PIN: TestV210_UpAndDown

// v201ErasComment is station_log_eras' comment as v201 wrote it, put back by
// v210's down.
const v201ErasComment = `'Each live era of a station''s log Core has left (v200, v201): closed ` +
	`(closed_before, when the Edge''s file went back: Core''s rows from it on stay in the era and do not count; ` +
	`the Edge''s move to the next), or open (closed_before NULL: Core took a higher era the Edge named, or holds ` +
	`the era an Edge writes in below Core''s, and takes pages there); applied_id, the highest row Core has ` +
	`applied in the era. A closed era is named on the heartbeat ack to an Edge still writing in it, an open one ` +
	`on every ack (LogAnswer.Eras).'`

// v203VerdictsComment is station_log_verdicts' comment as v203 wrote it, put
// back by v210's down.
const v203VerdictsComment = `'Each row of a station''s log that moves or may move a cart, ` +
	`judged once by its key (v203): a draw by the table of whose parts (m6_row 0 to 8; NULL for a row the ` +
	`fold reads unjudged, a capture), its verdict (stands, charged_to, waits, flagged), the cart it moves and ` +
	`by how many parts (signed, as the cart''s count moves), the stamp of the placement that began that ` +
	`cart''s stay, the seat''s told stamp, whether the rule re-run agrees with the Edge''s outcome, row 4''s ` +
	`cart for the seat, and a waiting row''s lift and ack mark.'`

// v210Up is migration 210's apply function.
func v210Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE station_log_eras ADD COLUMN IF NOT EXISTS next_era bigint,
			ADD COLUMN IF NOT EXISTS declared_through bigint`,
		`CREATE TABLE IF NOT EXISTS station_log_first_since_close (
			station_uid text NOT NULL,
			era bigint NOT NULL,
			id bigint NOT NULL,
			marked_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_first_since_close_pkey PRIMARY KEY (station_uid, era, id))`,
		`COMMENT ON TABLE station_log_eras IS 'Each live era of a station''s log Core has left (v200, v201, v210): ` +
			`closed (closed_before, when the Edge''s file went back: Core''s rows from it on stay in the era and count ` +
			`as Core counted them; next_era, the era the close moved the station into, where the Edge re-keys its rows; ` +
			`declared_through, the highest bin_declarations id at the close; both NULL for a close before v210), or ` +
			`open (closed_before NULL: Core took a higher era the Edge named, or holds the era an Edge writes in below ` +
			`Core''s, and takes pages there); applied_id, the highest row Core has applied in the era. A closed era is ` +
			`named on the heartbeat ack to an Edge still writing in it, an open one on every ack (LogAnswer.Eras).'`,
		`COMMENT ON TABLE station_log_first_since_close IS 'The rows of a station''s log the page apply judged a ` +
			`counter''s first counted reading since the station''s era closed, and that reading''s draws (v210): a ` +
			`reading in a close''s next era caught up from a start (catch_up "start") with no earlier reading of its ` +
			`counter (its point, or its station counter) in that era, and the draws after it in the era with no other ` +
			`reading between. Their draws are flagged (m6_row 9) and count nothing, and the readers of the rows that ` +
			`count leave them out. Kept with no purge: a row per counter and seat per restore.'`,
		`COMMENT ON TABLE station_log_verdicts IS 'Each row of a station''s log that moves or may move a cart, ` +
			`judged once by its key (v203, v210): a draw by the table of whose parts (m6_row 0 to 8, or 9 for the ` +
			`first count of its counter since the station''s era closed, flagged with its parts kept; NULL for a row ` +
			`the fold reads unjudged, a capture), its verdict (stands, charged_to, waits, flagged), the cart it moves ` +
			`and by how many parts (signed, as the cart''s count moves), the stamp of the placement that began that ` +
			`cart''s stay, the seat''s told stamp, whether the rule re-run agrees with the Edge''s outcome, row 4''s ` +
			`cart for the seat, and a waiting row''s lift and ack mark.'`,
	} {
		if err := migrationExec(tx, "v210", q); err != nil {
			return err
		}
	}
	return nil
}

// v210Verify is v210's post-condition: the two columns and the table are
// there. Catalog reads only.
func v210Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "station_log_eras", "next_era") &&
		schema.ColumnExists(q, "station_log_eras", "declared_through") &&
		schema.TableExists(q, "station_log_first_since_close")
}

// v210Down drops the table and the columns and puts back v201's comment on
// station_log_eras and v203's on station_log_verdicts.
func v210Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP TABLE IF EXISTS station_log_first_since_close`,
		`ALTER TABLE station_log_eras DROP COLUMN IF EXISTS next_era, DROP COLUMN IF EXISTS declared_through`,
		`COMMENT ON TABLE station_log_eras IS ` + v201ErasComment,
		`COMMENT ON TABLE station_log_verdicts IS ` + v203VerdictsComment,
	} {
		if err := migrationExec(tx, "v210 down", q); err != nil {
			return err
		}
	}
	return nil
}
