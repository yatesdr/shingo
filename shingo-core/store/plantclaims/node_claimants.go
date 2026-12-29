package plantclaims

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
)

// node_claimants.go — a physical node as more than one station names it. A
// report naming a node another station holds is refused there (refuseHeld);
// a double claim the mirror held before that rule is kept and flagged
// (SharedNodes). Groups and other synthetic nodes are shareable and are in no
// read here.

// Refusal is a physical node a report named that another station held: the
// report's claims naming it (own or paired) and its position there were not
// mirrored. Holders are the stations holding it, by uid, sorted.
type Refusal struct {
	Node    string
	Holders []string
}

// mirrorLockSQL takes the claims mirror's transaction-scoped advisory lock, in
// the two-key form, whose key space never meets the one-key locks
// (reservations.LockLanesTx).
const mirrorLockSQL = `SELECT pg_advisory_xact_lock(1885563757, 1)`

// lockMirror takes the mirror's lock on tx. Every replace, a station's removal
// and a refused report's row hold it, so each reads who holds a node with the
// writes of the one before committed. One statement.
func lockMirror(tx *sql.Tx) error {
	if _, err := tx.Exec(mirrorLockSQL); err != nil {
		return fmt.Errorf("lock the claims mirror: %w", err)
	}
	return nil
}

// heldSQL is every hold on a node named in named (a CTE of the caller's): a
// claim's own or paired node and a position, one row each, as (name, station,
// process), from processes with a recorded station.
const heldSQL = `SELECT v.name, ps.station_uid AS station, sc.process_id AS process
	  FROM style_claims sc
	  JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
	 CROSS JOIN LATERAL (VALUES (sc.core_node_name), (sc.paired_core_node)) v(name)
	 WHERE ps.station_uid IS NOT NULL AND v.name IN (SELECT name FROM named)
	UNION ALL
	SELECT pp.core_node_name, ps.station_uid, pp.process_id
	  FROM process_positions pp
	  JOIN process_styles ps ON ps.process_id = pp.process_id
	 WHERE ps.station_uid IS NOT NULL AND pp.core_node_name IN (SELECT name FROM named)`

// refuseHeld is what a report of station for process may not mirror, on tx
// under the mirror's lock: each physical node it names, by a claim (own or
// paired) or a position, that another station holds through another process,
// by either. A group, being synthetic, is shared. A node the station already
// holds, in any process, is not refused: a double claim the mirror held before
// the rule stays, flagged (SharedNodes). Nothing for a station of "" or a
// report naming no node; else one statement.
// PIN: TestPlantClaims_ASecondStationIsRefusedAtANodeAnotherHolds
func refuseHeld(tx *sql.Tx, processID, stationID string, claims []ClaimRow, positions []string) ([]Refusal, error) {
	if stationID == "" {
		return nil, nil
	}
	var names []string
	for _, c := range claims {
		for _, n := range []string{c.CoreNodeName, c.PairedCoreNode} {
			if n != "" {
				names = append(names, n)
			}
		}
	}
	for _, p := range positions {
		if p != "" {
			names = append(names, p)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`WITH named(name) AS (SELECT DISTINCT unnest($3::text[])),
		held AS (`+heldSQL+`)
		SELECT DISTINCT n.name, h.station
		  FROM named n
		  JOIN nodes nd ON nd.name = n.name AND NOT nd.is_synthetic
		  JOIN held h ON h.name = n.name AND h.station <> $2 AND h.process <> $1
		 WHERE NOT EXISTS (SELECT 1 FROM held o WHERE o.name = n.name AND o.station = $2)
		 ORDER BY 1, 2`, processID, stationID, names)
	if err != nil {
		return nil, fmt.Errorf("read who holds the nodes of %s: %w", stationID, err)
	}
	defer rows.Close()
	var out []Refusal
	for rows.Next() {
		var node, holder string
		if err := rows.Scan(&node, &holder); err != nil {
			return nil, fmt.Errorf("read who holds the nodes of %s: %w", stationID, err)
		}
		if len(out) == 0 || out[len(out)-1].Node != node {
			out = append(out, Refusal{Node: node})
		}
		last := &out[len(out)-1]
		last.Holders = append(last.Holders, holder)
	}
	return out, rows.Err()
}

// withoutRefused is a report's claims and positions less what refused names:
// a claim naming a refused node as its own or paired one, and a position at
// one.
func withoutRefused(refused []Refusal, claims []ClaimRow, positions []string) ([]ClaimRow, []string) {
	if len(refused) == 0 {
		return claims, positions
	}
	gone := map[string]bool{}
	for _, r := range refused {
		gone[r.Node] = true
	}
	keptClaims := make([]ClaimRow, 0, len(claims))
	for _, c := range claims {
		if !gone[c.CoreNodeName] && !gone[c.PairedCoreNode] {
			keptClaims = append(keptClaims, c)
		}
	}
	keptPositions := make([]string, 0, len(positions))
	for _, p := range positions {
		if !gone[p] {
			keptPositions = append(keptPositions, p)
		}
	}
	return keptClaims, keptPositions
}

// freedNodes is what a replace let go of, sorted: a node the process named
// before, by a claim or a position, and names by neither now. A claim become a
// position still holds its node (refuseHeld).
// PIN: TestPlantClaims_ARefusedStationReportsAgainWhenTheNodeIsFreed
func freedNodes(claimsBefore map[string]bool, positionsBefore []string, claimsAfter map[string]bool,
	positionsAfter []string) []string {
	freed := map[string]bool{}
	gone := func(n string) bool { return !claimsAfter[n] && !slices.Contains(positionsAfter, n) }
	for n := range claimsBefore {
		if gone(n) {
			freed[n] = true
		}
	}
	for _, n := range positionsBefore {
		if gone(n) {
			freed[n] = true
		}
	}
	return slices.Sorted(maps.Keys(freed))
}

// resendRefused empties the digest of every report row refused at a node in
// freed, on tx: Core then quotes that station an empty digest on its heartbeat
// ack, the station sends the report again, and the replace judges it afresh.
// One statement; none when nothing was freed.
// PIN: TestScenario_OneClaimant
func resendRefused(tx *sql.Tx, freed []string) error {
	if len(freed) == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE plant_claims_reports SET digest = '' WHERE refused_nodes && $1::text[]`,
		freed); err != nil {
		return fmt.Errorf("ask the stations refused at %v to report again: %w", freed, err)
	}
	return nil
}

// RefusedNodes maps each node station's report rows were refused at to the
// stations holding it now, by uid, sorted: what its node list and its
// Edges-page row say, each naming them as a person reads them from its own
// registry read. A node no other station holds any more is absent
// (resendRefused asked for the report again). Never nil on success. One
// statement, which reads no registry.
// PIN: TestNodeList_ARefusedNodeNamesItsHolder
func RefusedNodes(db *sql.DB, station string) (map[string][]string, error) {
	rows, err := db.Query(`SELECT DISTINCT r.node, c.station
		  FROM (SELECT DISTINCT unnest(refused_nodes) AS node FROM plant_claims_reports WHERE station_uid = $1) r
		 CROSS JOIN LATERAL (`+ClaimingStationsSQL("r.node")+`) c(station)
		 WHERE c.station <> $1
		 ORDER BY 1, 2`, station)
	if err != nil {
		return nil, fmt.Errorf("plantclaims refused nodes %s: %w", station, err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var node, holder string
		if err := rows.Scan(&node, &holder); err != nil {
			return nil, fmt.Errorf("plantclaims refused nodes %s: scan: %w", station, err)
		}
		out[node] = append(out[node], holder)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims refused nodes %s: %w", station, err)
	}
	return out, nil
}

// claimedNodesSQL is the physical nodes each station claims, one row a claim
// as (node, station): a claim's own position and its paired ones, under any
// style, active or not, as ClaimingStationsSQL counts them.
const claimedNodesSQL = `SELECT n.name AS node, ps.station_uid AS station
	  FROM style_claims sc
	  JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
	 CROSS JOIN LATERAL (VALUES (sc.core_node_name), (sc.paired_core_node)) v(name)
	  JOIN nodes n ON n.name = v.name AND NOT n.is_synthetic
	 WHERE ps.station_uid IS NOT NULL`

// stationLabelSQL is a station as a person reads it: the display name, else
// the uid.
const stationLabelSQL = `COALESCE(NULLIF(er.display_name, ''), c.station)`

// SharedNode is one physical node several stations name, by a claim or a
// position, with those stations as a person reads them.
type SharedNode struct {
	Node     string
	Stations []string
}

// SharedNodes lists the physical nodes station and another station both name,
// by node, each by a claim or a position (the two sources of
// ClaimingStationsSQL): a double claim the mirror held before one node, one
// station (refuseHeld refuses a new one). One statement.
// PIN: TestEdgeFeedFlags_ANodeTwoStationsName
func SharedNodes(db *sql.DB, station string) ([]SharedNode, error) {
	rows, err := db.Query(`WITH named AS (`+claimedNodesSQL+`
		UNION ALL
		SELECT n.name, ps.station_uid
		  FROM process_positions pp
		  JOIN process_styles ps ON ps.process_id = pp.process_id
		  JOIN nodes n ON n.name = pp.core_node_name AND NOT n.is_synthetic
		 WHERE ps.station_uid IS NOT NULL
		), shared AS (
		SELECT node FROM named GROUP BY node
		HAVING count(DISTINCT station) > 1 AND bool_or(station = $1)
		)
		SELECT c.node, `+stationLabelSQL+`
		  FROM (SELECT DISTINCT node, station FROM named WHERE node IN (SELECT node FROM shared)) c
		  LEFT JOIN edge_registry er ON er.station_uid = c.station
		 ORDER BY 1, 2`, station)
	if err != nil {
		return nil, fmt.Errorf("plantclaims shared nodes %s: %w", station, err)
	}
	defer rows.Close()
	var out []SharedNode
	for rows.Next() {
		var node, who string
		if err := rows.Scan(&node, &who); err != nil {
			return nil, fmt.Errorf("plantclaims shared nodes %s: scan: %w", station, err)
		}
		if len(out) == 0 || out[len(out)-1].Node != node {
			out = append(out, SharedNode{Node: node})
		}
		last := &out[len(out)-1]
		last.Stations = append(last.Stations, who)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims shared nodes %s: %w", station, err)
	}
	return out, nil
}

// ClaimedElsewhere maps each physical node a station other than station claims
// to those stations' uids, sorted: what that station's node list marks
// (protocol.NodeInfo.ClaimedBy, named by the node-list build from the registry
// read it already makes for loaders, and only when there is a claim to name).
// Positions alone are not claims, and the station's own claims are never in
// its answer. One statement, of the claims mirror alone.
func ClaimedElsewhere(db *sql.DB, station string) (map[string][]string, error) {
	rows, err := db.Query(`SELECT DISTINCT node, station FROM (`+claimedNodesSQL+`) claimed
		 WHERE station <> $1 ORDER BY 1, 2`, station)
	if err != nil {
		return nil, fmt.Errorf("plantclaims claimed elsewhere %s: %w", station, err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var node, who string
		if err := rows.Scan(&node, &who); err != nil {
			return nil, fmt.Errorf("plantclaims claimed elsewhere %s: scan: %w", station, err)
		}
		out[node] = append(out[node], who)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims claimed elsewhere %s: %w", station, err)
	}
	return out, nil
}

// deleteNodesOf deletes the claims and positions of processes on tx and
// returns every node they named (own, paired, position), sorted. Two
// statements.
func deleteNodesOf(tx *sql.Tx, processes []string) ([]string, error) {
	named := map[string]bool{}
	for _, q := range []string{
		`DELETE FROM style_claims WHERE process_id = ANY($1::text[]) RETURNING core_node_name, paired_core_node`,
		`DELETE FROM process_positions WHERE process_id = ANY($1::text[]) RETURNING core_node_name, ''`,
	} {
		rows, err := tx.Query(q, processes)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var own, paired string
			if err := rows.Scan(&own, &paired); err != nil {
				rows.Close()
				return nil, err
			}
			addClaimedNodes(named, own, paired)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return slices.Sorted(maps.Keys(named)), nil
}
