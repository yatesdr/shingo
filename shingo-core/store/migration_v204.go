package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v204 is one node, one station. plant_claims_reports.refused_nodes is the
// nodes of a station's last report Core did not mirror because another station
// holds them (plantclaims.ReplaceProcessFromStation): read by the Edges page's
// flag, the station's node list, and a replace that frees one, which empties
// the row's digest so the station reports again. bin_placements'
// from_/to_claimed_by_several mark a side whose node several stations claim (a
// double claim made before the rule), so a NULL station there reads several,
// not none (helpers.WritePlacementTx); up marks v199's upgrade rows so. Down
// drops the columns.
// PIN: TestV204_UpAndDown

// v204Up is migration 204's apply function.
func v204Up(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE plant_claims_reports ADD COLUMN IF NOT EXISTS refused_nodes text[] NOT NULL DEFAULT '{}'`,
		`COMMENT ON COLUMN plant_claims_reports.refused_nodes IS 'The nodes of this report Core did not mirror ` +
			`(v204): each a physical node another station held by a claim or a position when the report arrived, ` +
			`which this station did not hold already. Its claims naming one (own or paired) and its position there ` +
			`were left out; the rest was mirrored. Empty when nothing was refused. A replace that frees one of ` +
			`them empties this row''s digest, so the station sends the report again.'`,
		`ALTER TABLE bin_placements ADD COLUMN IF NOT EXISTS from_claimed_by_several boolean NOT NULL DEFAULT false`,
		`ALTER TABLE bin_placements ADD COLUMN IF NOT EXISTS to_claimed_by_several boolean NOT NULL DEFAULT false`,
		`ALTER TABLE bin_placements DROP CONSTRAINT IF EXISTS bin_placements_several_names_none`,
		`ALTER TABLE bin_placements ADD CONSTRAINT bin_placements_several_names_none
			CHECK ((NOT from_claimed_by_several OR from_station_uid IS NULL) AND (NOT to_claimed_by_several OR to_station_uid IS NULL))`,
		`COMMENT ON COLUMN bin_placements.from_claimed_by_several IS 'The node left is claimed by several stations ` +
			`(v204): a node several stations named, by claims or positions, before Core refused a second station ` +
			`there, kept. from_station_uid is ` +
			`then NULL. A side reads one of three: one station (from_station_uid set), several (NULL and true), ` +
			`none (NULL and false).'`,
		`COMMENT ON COLUMN bin_placements.to_claimed_by_several IS 'The node reached is claimed by several stations ` +
			`(v204), as from_claimed_by_several says of the node left: to_station_uid NULL and true is several, NULL ` +
			`and false is none.'`,
		// v199's upgrade rows name a node some station claims, so a NULL
		// station there is several. Rows written since by a move between v199
		// and v204 (a development database only) stay false.
		`UPDATE bin_placements SET to_claimed_by_several = true
			WHERE source = 'upgrade' AND to_node_id IS NOT NULL AND to_station_uid IS NULL AND NOT to_claimed_by_several`,
	} {
		if err := migrationExec(tx, "v204", q); err != nil {
			return err
		}
	}
	return nil
}

// v204Verify is v204's post-condition: the three columns are there. Catalog
// reads only.
func v204Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "plant_claims_reports", "refused_nodes") &&
		schema.ColumnExists(q, "bin_placements", "from_claimed_by_several") &&
		schema.ColumnExists(q, "bin_placements", "to_claimed_by_several")
}

// v204Down drops the three columns (the check goes with its two).
func v204Down(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE bin_placements DROP COLUMN IF EXISTS to_claimed_by_several`,
		`ALTER TABLE bin_placements DROP COLUMN IF EXISTS from_claimed_by_several`,
		`ALTER TABLE plant_claims_reports DROP COLUMN IF EXISTS refused_nodes`,
	} {
		if err := migrationExec(tx, "v204 down", q); err != nil {
			return err
		}
	}
	return nil
}
