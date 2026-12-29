package store

import (
	"database/sql"
)

// v213 declares each bin that has no declaration (bin_declarations) at its
// count, bins.uop_remaining, with op upgrade (v213Op): a cart's fold starts
// from its latest declaration, and a cart with none gets no count correction
// (stationlog's recountCarts). Each is anchored as a count made at Core is
// (audit's appendDeclaration): at the applied row of the one station claiming
// the bin's node, whatever its era (era 0 and row 0, before any row of its log,
// for a station that has sent no page), else at none; its stamp is the bin's
// latest placement. It writes no ledger row and no correction.
// Down deletes the rows of op upgrade and puts back v207's comment. One
// transaction; up passes a bin that has a declaration, so a second writes none.
// PIN: TestV213_DeclaresEachBinWithNoneOnceAndDownRemovesThem
// PIN: TestDeclaration_V213AtAStationBeforeItsFirstPageCountsItsDraws

// v213Op is the op of the declarations v213 writes and the mark its down
// deletes by; no other writer of bin_declarations should use it.
const v213Op = "upgrade"

// v213DeclareSQL is v213's declarations, with the claimants as v199 froze
// them (v199ClaimantsSQL, which helpers.ClaimingStationsSQL matches at v213).
const v213DeclareSQL = `WITH bare AS (
		SELECT b.id, b.node_id, b.uop_remaining FROM bins b
		 WHERE NOT EXISTS (SELECT 1 FROM bin_declarations d WHERE d.bin_id = b.id)),
	st AS (
		SELECT b.id, min(c.station_uid) AS station_uid
		  FROM bare b JOIN nodes n ON n.id = b.node_id
		 CROSS JOIN LATERAL (` + v199ClaimantsSQL + `) c(station_uid)
		 GROUP BY b.id HAVING count(DISTINCT c.station_uid) = 1),
	anchor AS (
		SELECT st.id, st.station_uid, COALESCE(a.era, 0) AS era, COALESCE(a.applied_id, 0) AS applied_id
		  FROM st LEFT JOIN station_log_applied a ON a.station_uid = st.station_uid)
	INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
	SELECT b.id, b.uop_remaining, '` + v213Op + `', a.station_uid, a.era, a.applied_id, false,
	       COALESCE((SELECT max(p.seq) FROM bin_placements p WHERE p.bin_id = b.id), 0)
	  FROM bare b LEFT JOIN anchor a ON a.id = b.id
	 ORDER BY b.id`

// v213Up is migration 213's apply function.
func v213Up(tx *sql.Tx) error {
	for _, q := range []string{
		v213DeclareSQL,
		`COMMENT ON TABLE bin_declarations IS 'Each count declared for a cart (v203, v207, v213): the count, the ` +
			`ledger op that wrote it (cutover for the count Core declared at a station''s cutover row, upgrade for ` +
			`the count v213 declared for each cart that had none, neither of which a ledger row writes), and its ` +
			`anchor: the log row an Edge count names (edge), the applied row of the one station claiming the node ` +
			`the cart stood at for a count made at Core (era 0 and row 0, before any row of its log, for a station ` +
			`that has sent no page), or none (station_uid NULL) elsewhere; stamp is the ` +
			`placement sequence as the count was recorded. The fold adds to the latest the verdicts above it.'`,
	} {
		if err := migrationExec(tx, "v213", q); err != nil {
			return err
		}
	}
	return nil
}

// v213Down deletes the declarations v213 wrote and puts back v207's comment.
func v213Down(tx *sql.Tx) error {
	for _, q := range []string{
		`DELETE FROM bin_declarations WHERE op = '` + v213Op + `'`,
		`COMMENT ON TABLE bin_declarations IS ` + v207DeclarationsComment,
	} {
		if err := migrationExec(tx, "v213 down", q); err != nil {
			return err
		}
	}
	return nil
}
