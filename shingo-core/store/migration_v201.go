package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v201 keeps what a restore loses. station_log_eras becomes every live era of
// a station Core has left: closed_before goes nullable, NULL for an era Core
// left open (it took a higher era the Edge named, or holds the era an Edge
// writes in below its own), and applied_id is the highest row Core has
// applied in the era, set on the rows already there from Core's copy
// (stationlog.AnswerHeartbeat writes it; stationlog.ApplyPage stores a page of
// an open era at it plus one). edge_registry.placed_seq_high is the highest
// placement stamp a station's heartbeat named, which a boot reads to move the
// sequence above (store.DB.CatchUpPlacementSeqToStations). One transaction;
// down deletes the open eras and takes both columns out.
// PIN: TestV201_UpAndDown

// v201Up is migration 201's apply function.
func v201Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE station_log_eras
			ADD COLUMN IF NOT EXISTS applied_id bigint NOT NULL DEFAULT 0,
			ALTER COLUMN closed_before DROP NOT NULL`,
		`UPDATE station_log_eras e SET applied_id = GREATEST(
			COALESCE((SELECT max(l.id) FROM station_log l WHERE l.station_uid = e.station_uid AND l.era = e.era), 0),
			COALESCE((SELECT max(x.id) FROM station_log_exceptions x WHERE x.station_uid = e.station_uid AND x.era = e.era), 0))`,
		`COMMENT ON TABLE station_log_eras IS 'Each live era of a station''s log Core has left (v200, v201): closed ` +
			`(closed_before, when the Edge''s file went back: Core''s rows from it on stay in the era and do not count; ` +
			`the Edge''s move to the next), or open (closed_before NULL: Core took a higher era the Edge named, or holds ` +
			`the era an Edge writes in below Core''s, and takes pages there); applied_id, the highest row Core has ` +
			`applied in the era. A closed era is named on the heartbeat ack to an Edge still writing in it, an open one ` +
			`on every ack (LogAnswer.Eras).'`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS placed_seq_high bigint`,
		`COMMENT ON COLUMN edge_registry.placed_seq_high IS 'The highest placement stamp the station''s heartbeats ` +
			`have named (protocol.EdgeHeartbeat.PlacedSeqHigh; v201), kept by the heartbeat''s UPDATE, never lowered. ` +
			`A boot moves the placement sequence above the highest of them before its first move. NULL until a ` +
			`heartbeat named one.'`,
	} {
		if err := migrationExec(tx, "v201", q); err != nil {
			return err
		}
	}
	return nil
}

// v201Verify is v201's post-condition: both columns are there. Catalog reads
// only.
func v201Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "station_log_eras", "applied_id") && schema.ColumnExists(q, "edge_registry", "placed_seq_high")
}

// v201Down deletes the open eras (v200 holds closed ones only), takes both
// columns out and puts v200's comment back.
func v201Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DELETE FROM station_log_eras WHERE closed_before IS NULL`,
		`ALTER TABLE station_log_eras DROP COLUMN IF EXISTS applied_id, ALTER COLUMN closed_before SET NOT NULL`,
		`COMMENT ON TABLE station_log_eras IS 'Each era of a station''s log Core closed (v200), when the Edge''s file ` +
			`went back: the era, the row it closed before (Core''s rows from it on stay in the era; the Edge''s move to ` +
			`the next), and when. Named on the heartbeat ack to an Edge still writing in the era.'`,
		`ALTER TABLE edge_registry DROP COLUMN IF EXISTS placed_seq_high`,
	} {
		if err := migrationExec(tx, "v201 down", q); err != nil {
			return err
		}
	}
	return nil
}
