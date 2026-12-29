package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v207 is the log apply's count. station_log_verdicts.core_count is Core's
// count of the verdict's cart after the row, where the page apply counted it
// (stationlog's countDraws), NULL where it did not; idx_station_log_cutover
// finds a station's cutover row, where its count from the log starts
// (stationlog's cutoverAt), without reading its log; bin_declarations' comment
// names the cutover's own op, which no ledger row writes. Down drops the
// column and the index and puts back v203's comment. One transaction.
// PIN: TestV207_UpAndDown

// v203DeclarationsComment is bin_declarations' comment as v203 wrote it, put
// back by v207's down.
const v203DeclarationsComment = `'Each count declared for a cart (v203): the count, the ledger op that ` +
	`wrote it, and its anchor: the log row an Edge count names (edge), the applied row of the station whose ` +
	`node the cart stood at for a count made at Core, or none (station_uid NULL) at no log station''s node; ` +
	`stamp is the placement sequence as the count was recorded. The fold adds to the latest the verdicts ` +
	`above it.'`

// v207DeclarationsComment is bin_declarations' comment as v207 wrote it, put
// back by v213's down.
const v207DeclarationsComment = `'Each count declared for a cart (v203, v207): the count, the ledger ` +
	`op that wrote it (cutover for the count Core declared at a station''s cutover row, which no ledger row ` +
	`writes), and its anchor: the log row an Edge count names (edge), the applied row of the station whose ` +
	`node the cart stood at for a count made at Core, or none (station_uid NULL) at no log station''s node; ` +
	`stamp is the placement sequence as the count was recorded. The fold adds to the latest the verdicts ` +
	`above it.'`

// v207Up is migration 207's apply function.
func v207Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE station_log_verdicts ADD COLUMN IF NOT EXISTS core_count integer`,
		`COMMENT ON COLUMN station_log_verdicts.core_count IS 'The cart''s count at Core after this row, where ` +
			`the page apply counted the row (v207): a draw above the station''s cutover row, or from its log ` +
			`start with none; NULL where Core did not count it from the log.'`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_cutover ON station_log (station_uid, era, id) WHERE kind = 'cutover'`,
		`COMMENT ON TABLE bin_declarations IS ` + v207DeclarationsComment,
	} {
		if err := migrationExec(tx, "v207", q); err != nil {
			return err
		}
	}
	return nil
}

// v207Verify is v207's post-condition: the column and the index are there.
// Catalog reads only.
func v207Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "station_log_verdicts", "core_count") &&
		schema.IndexExists(q, "idx_station_log_cutover")
}

// v207Down drops the column and the index and puts back v203's comment on
// bin_declarations.
func v207Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP INDEX IF EXISTS idx_station_log_cutover`,
		`ALTER TABLE station_log_verdicts DROP COLUMN IF EXISTS core_count`,
		`COMMENT ON TABLE bin_declarations IS ` + v203DeclarationsComment,
	} {
		if err := migrationExec(tx, "v207 down", q); err != nil {
			return err
		}
	}
	return nil
}
