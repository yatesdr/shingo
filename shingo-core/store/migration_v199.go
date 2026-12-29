package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v199 adds the placements and the station logs. station_log is Core's copy of
// each station's Edge log, keyed (station_uid, era, id); station_log_applied is
// each station's era and the highest row Core applied from it, the row a move
// locks shared and a page apply locks for update (helpers.LockMovesTx,
// helpers.LockStationForApplyTx); bin_placements is one row per stamp drawn at a
// node a station claims (helpers.WritePlacementTx). Up writes one upgrade
// placement, a fresh stamp, per cart standing at a claimed node, and an applied
// row for every station a process names. PIN: TestV199_UpPlacesEveryCartAtAClaimedNodeOnce
// Down drops the three tables; the stamps up drew stay drawn. One transaction.

// v199ClaimantsSQL is the stations claiming the node named n.name, as
// helpers.ClaimingStationsSQL spells it at this version: frozen here, so a later
// change to that read does not change what this migration wrote.
const v199ClaimantsSQL = `SELECT ps.station_uid FROM style_claims sc
	  JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
	 WHERE n.name IN (sc.core_node_name, sc.paired_core_node) AND ps.station_uid IS NOT NULL
	UNION
	SELECT ps.station_uid FROM process_positions pp
	  JOIN process_styles ps ON ps.process_id = pp.process_id
	 WHERE pp.core_node_name = n.name AND ps.station_uid IS NOT NULL`

// v199UpgradePlacementsSQL is the upgrade placement: one row per cart standing
// at a node some station claims, a fresh stamp each, the node's station named
// only where exactly one station claims it, at era 0 and applied row 0.
const v199UpgradePlacementsSQL = `
INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
SELECT nextval('bin_placement_seq'), c.bin_id, 'upgrade', c.node_id,
       c.only_station, CASE WHEN c.only_station IS NOT NULL THEN 0 END, CASE WHEN c.only_station IS NOT NULL THEN 0 END
  FROM (SELECT b.id AS bin_id, b.node_id,
               (SELECT min(s.station_uid) FROM (` + v199ClaimantsSQL + `) s(station_uid) HAVING count(*) = 1) AS only_station
          FROM bins b JOIN nodes n ON n.id = b.node_id
         WHERE b.status <> 'retired' AND EXISTS (` + v199ClaimantsSQL + `)
         ORDER BY b.id) c`

// v199Up is migration 199's apply function.
func v199Up(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS station_log (
			station_uid text NOT NULL,
			era bigint NOT NULL,
			id bigint NOT NULL,
			kind text NOT NULL,
			body jsonb NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_pkey PRIMARY KEY (station_uid, era, id))`,
		`CREATE INDEX IF NOT EXISTS idx_station_log_applied_at ON station_log (applied_at)`,
		`COMMENT ON TABLE station_log IS 'Each station''s Edge log as Core holds it (v199): one row per log row the ` +
			`station shipped, keyed by its station, era and id, as the Edge wrote it (kind: a reading, a draw, a ` +
			`cart word told, a seat change, a RELEASE, a count, a start and the other kinds the Edge log writes; ` +
			`body: the row). Applied a page at a time, in id order, above the station''s applied row ` +
			`(station_log_applied).'`,
		`CREATE TABLE IF NOT EXISTS station_log_applied (
			station_uid text NOT NULL,
			era bigint NOT NULL DEFAULT 0,
			applied_id bigint NOT NULL DEFAULT 0,
			updated_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT station_log_applied_pkey PRIMARY KEY (station_uid))`,
		`COMMENT ON TABLE station_log_applied IS 'Each station''s log era and the highest row Core has applied ` +
			`from it (v199); 0 and 0 for a station that has shipped nothing. A move takes the row FOR SHARE before ` +
			`it writes a bin and records era and applied_id on its placement; a page apply takes it FOR UPDATE first, ` +
			`so a page is judged with every placement that committed before it.'`,
		`CREATE TABLE IF NOT EXISTS bin_placements (
			seq bigint NOT NULL,
			bin_id bigint NOT NULL,
			source text NOT NULL,
			from_node_id bigint,
			to_node_id bigint,
			from_station_uid text,
			from_era bigint,
			from_applied bigint,
			to_station_uid text,
			to_era bigint,
			to_applied bigint,
			placed_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT bin_placements_pkey PRIMARY KEY (seq))`,
		`CREATE INDEX IF NOT EXISTS idx_bin_placements_from_node ON bin_placements (from_node_id, seq)
			WHERE from_node_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_bin_placements_to_node ON bin_placements (to_node_id, seq)
			WHERE to_node_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_bin_placements_bin ON bin_placements (bin_id, seq)`,
		`COMMENT ON TABLE bin_placements IS 'One row per placement stamp (bin_placement_seq) Core drew moving a ` +
			`cart off or onto a node a station claims (v199): the cart, the node it left and the node it reached ` +
			`(NULL for none: a create, a retire), the writer (source; upgrade is the row v199 wrote per cart ` +
			`standing at a claimed node), and for each of the two nodes the one station claiming it with that ` +
			`station''s era and applied row as the move read them under its lock (NULL where no station, or ` +
			`more than one, claims the node). Stamps drawn at nodes no station claims have no row. Kept 90 days, ` +
			`and the latest row of every cart and at every node however old.'`,
		`INSERT INTO station_log_applied (station_uid)
			SELECT DISTINCT station_uid FROM process_styles WHERE station_uid IS NOT NULL
			ON CONFLICT (station_uid) DO NOTHING`,
		v199UpgradePlacementsSQL,
	} {
		if err := migrationExec(tx, "v199", q); err != nil {
			return err
		}
	}
	return nil
}

// v199Verify is v199's post-condition: the three tables are there. Catalog
// reads only.
func v199Verify(q schema.Querier) bool {
	return schema.TableExists(q, "station_log") && schema.TableExists(q, "station_log_applied") &&
		schema.TableExists(q, "bin_placements")
}

// v199Down drops the three tables (TestV199_UpPlacesEveryCartAtAClaimedNodeOnce).
// bin_placement_seq keeps the values up drew.
func v199Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DROP TABLE IF EXISTS bin_placements`,
		`DROP TABLE IF EXISTS station_log_applied`,
		`DROP TABLE IF EXISTS station_log`,
	} {
		if err := migrationExec(tx, "v199 down", q); err != nil {
			return err
		}
	}
	return nil
}
