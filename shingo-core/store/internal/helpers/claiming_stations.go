package helpers

// ClaimingStationsSQL is the stations that claim or publish the node nameExpr
// names: a style_claims row naming it as its own position or a paired one, or
// a process_positions row, each through process_styles.station_uid. The text
// plantclaims.ClaimingStationsSQL re-exports (its doc says who reads it); it
// lives here so NodeNotASeatSQL, in this package, reads the same claimants as
// the landing's address without importing plantclaims, which imports this
// package.
func ClaimingStationsSQL(nameExpr string) string {
	return `SELECT ps.station_uid FROM style_claims sc
		  JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
		 WHERE ` + nameExpr + ` IN (sc.core_node_name, sc.paired_core_node)
		   AND ps.station_uid IS NOT NULL
		UNION
		SELECT ps.station_uid FROM process_positions pp
		  JOIN process_styles ps ON ps.process_id = pp.process_id
		 WHERE pp.core_node_name = ` + nameExpr + ` AND ps.station_uid IS NOT NULL`
}
