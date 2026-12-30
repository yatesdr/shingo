package processes

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
)

// KeptSpot is a keep-staged claim's spot as it stood before a write: the
// claim by (style, line node) and the node its spare stands on. A door hands
// the spots it may have moved or cleared to CheckKeepStagedSpots.
type KeptSpot struct {
	StyleID int64
	Line    string
	Spot    string
}

// SpotLines is a spot's lines: the process node and the claim that keep a spare
// on it now, and the process node of the line that left it last while Core has
// not cleared it since (LeaveSpot). Each is 0 for none.
type SpotLines struct{ Node, Claim, LeftBy int64 }

// SpotKeeper is spot's lines in one statement. The claim that keeps it is the
// style's a process runs, or, from a changeover's START to its cutover, the
// style's it is changing to.
// PIN: TestSpotKeeper
func SpotKeeper(db DBTX, spot string) (SpotLines, error) {
	var l SpotLines
	if spot == "" {
		return l, nil
	}
	err := db.QueryRow(`SELECT COALESCE(k.node, 0), COALESCE(k.claim, 0),
			COALESCE((SELECT s.process_node_id FROM keeper_states s, json_each(s.left_spots) l WHERE l.value = ?1), 0)
		FROM (SELECT 1) LEFT JOIN (SELECT n.id AS node, c.id AS claim FROM style_node_claims c
			JOIN processes p ON c.style_id = COALESCE(p.target_style_id, p.active_style_id)
			JOIN process_nodes n ON n.process_id = p.id AND n.core_node_name = c.core_node_name AND n.deleted_at IS NULL
			WHERE c.keep_staged_node = ?1 AND c.retired_at IS NULL
			ORDER BY c.id LIMIT 1) k`, spot).Scan(&l.Node, &l.Claim, &l.LeftBy)
	return l, err
}

// LeaveSpot records that no line keeps spot from now and that processNodeID's
// kept it last: whatever stands there is owed a trip home until Core has
// nothing left to do at the spot (ForgetLeftSpot). It is written in the
// transaction that left it, a save, a START or a CANCEL, on the line's
// keep-staged row, which outlives the position while the spot is owed
// (dropKeepers). A spot is one line's, the last to leave it.
// PIN: TestLeftSpot_ASavesOutlastsARestart, TestLeftSpot_ARestartAsksForItAgain
func LeaveSpot(tx DBTX, processNodeID int64, spot string) error {
	if err := ForgetLeftSpot(tx, spot, 0); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO keeper_states (process_node_id, keeper, left_spots) VALUES (?1, ?2, json_array(?3))
		ON CONFLICT (process_node_id, keeper) DO UPDATE SET left_spots = json_insert(left_spots, '$[#]', ?3)`,
		processNodeID, string(domain.KeeperKeepStaged), spot); err != nil {
		return fmt.Errorf("leave spot %s, kept by node %d: %w", spot, processNodeID, err)
	}
	return nil
}

// ForgetLeftSpot ends what LeaveSpot recorded for spot by processNodeID's line,
// or by any for 0: Core has cleared it, a line keeps it again, or a person's
// stop leaves the bin. A retired position's row goes with its last spot.
func ForgetLeftSpot(db DBTX, spot string, processNodeID int64) error {
	n, err := oneRow(db.Exec(`UPDATE keeper_states
		SET left_spots = (SELECT json_group_array(l.value) FROM json_each(keeper_states.left_spots) l WHERE l.value <> ?1)
		WHERE (?2 = 0 OR process_node_id = ?2)
		  AND EXISTS (SELECT 1 FROM json_each(keeper_states.left_spots) l WHERE l.value = ?1)`, spot, processNodeID))
	if err == nil && n {
		_, err = db.Exec(`DELETE FROM keeper_states WHERE left_spots = '[]'
			AND process_node_id IN (SELECT id FROM process_nodes WHERE deleted_at IS NOT NULL)`)
	}
	if err != nil {
		return fmt.Errorf("forget left spot %s: %w", spot, err)
	}
	return nil
}

// LeftSpots is every spot still owed (LeaveSpot), in one statement: what the
// minute's sweep asks Core about again.
func LeftSpots(db DBTX) ([]string, error) {
	rows, err := db.Query(`SELECT l.value FROM keeper_states s, json_each(s.left_spots) l ORDER BY l.value`)
	if err != nil {
		return nil, fmt.Errorf("the spots left with no line: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var spot string
		if err := rows.Scan(&spot); err != nil {
			return nil, err
		}
		out = append(out, spot)
	}
	return out, rows.Err()
}

// leaveMoved is LeaveSpot for each spot of moved that the style its process
// keeps spots by (SpotKeeper) has left and no line keeps now: a style not
// running has no spare standing anywhere.
func leaveMoved(tx DBTX, moved []KeptSpot) error {
	for _, m := range moved {
		var node int64
		err := tx.QueryRow(`SELECT n.id FROM processes p
			JOIN process_nodes n ON n.process_id = p.id AND n.core_node_name = ? AND n.deleted_at IS NULL
			WHERE COALESCE(p.target_style_id, p.active_style_id) = ?`, m.Line, m.StyleID).Scan(&node)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("the line that kept %s: %w", m.Spot, err)
		}
		at, err := SpotKeeper(tx, m.Spot)
		if err != nil {
			return fmt.Errorf("who keeps %s now: %w", m.Spot, err)
		}
		if at.Claim != 0 {
			continue
		}
		if err := LeaveSpot(tx, node, m.Spot); err != nil {
			return err
		}
	}
	return nil
}

// CheckKeepStagedSpots is the dedicated-spot rule over the finished table, run
// once after a claim-writing transaction's last write and before its commit
// (mid-transaction, a spot the composer moves is named by both cells). A
// keep-staged claim's spot (keep_staged_node) holds the spare its swap
// fetches, so nothing else may put a bin on it or take one off:
//
//   - another claim of the style, or a claim of another process's style, may
//     not name it in any routing column (spotColumns);
//   - another style of the same process may name it only as a staging or as
//     its own spot: styles of one process never run at once, but a line
//     position has a runtime row an admin move can bind;
//   - the claim's own routes may not name it, but its inbound_staging may: a
//     robot waiting under the spare it is about to lift.
//
// A spot moved or cleared while orders still deliver to it is refused. Each other
// one no line keeps now is recorded as left (leaveMoved), and all are returned to
// be asked for after the commit. Two Edges naming one node are not caught.
func CheckKeepStagedSpots(tx DBTX, before []KeptSpot) ([]KeptSpot, error) {
	rows, err := readSpotClaims(tx)
	if err != nil {
		return nil, fmt.Errorf("keep_staged_node spot check: %w", err)
	}
	if err := spotConflict(rows); err != nil {
		return nil, err
	}
	moved, err := refuseMovingABusySpot(tx, rows, before)
	if err != nil {
		return nil, err
	}
	return moved, leaveMoved(tx, moved)
}

// spotColumns are the claim columns through which a claim puts a bin on a node
// or takes one off it, in the order an error reports them.
var spotColumns = []string{
	"core_node_name", "inbound_staging", "outbound_staging", "paired_core_node",
	"inbound_source", "outbound_destination",
	"containment_destination", "partial_destination", "changeover_evac_nodes",
	"keep_staged_node",
}

// spotClaim is one live claim as the check reads it: who it is and every node
// it names, column by column.
type spotClaim struct {
	processKey int64 // the style's process; a style with none is its own
	styleID    int64
	style      string
	line       string
	names      map[string][]string // spot column -> nodes it names
}

func (c spotClaim) label() string { return fmt.Sprintf("style %q line %s", c.style, c.line) }

func (c spotClaim) spot() string {
	return firstOf(c.names["keep_staged_node"])
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// The one SELECT. Retired claims are left out: an upsert that revives one runs
// this check after it (UpsertClaimChecked, the composer). Retired
// STYLES are kept in: RestoreStyle brings a style back without touching its
// claims, so its spots must stay counted while it is away.
const spotClaimsSQL = `SELECT s.process_id, c.style_id, s.name, c.core_node_name,
	c.inbound_staging, c.outbound_staging, c.paired_core_node,
	c.inbound_source, c.outbound_destination, c.containment_destination, c.partial_destination,
	c.changeover_evac_nodes, c.keep_staged_node
	FROM style_node_claims c JOIN styles s ON s.id = c.style_id
	WHERE c.retired_at IS NULL
	ORDER BY c.id`

func readSpotClaims(db DBTX) ([]spotClaim, error) {
	rs, err := db.Query(spotClaimsSQL)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []spotClaim
	for rs.Next() {
		var c spotClaim
		var process sql.NullInt64
		vals := make([]string, len(spotColumns))
		if err := rs.Scan(&process, &c.styleID, &c.style, &vals[0],
			&vals[1], &vals[2], &vals[3], &vals[4], &vals[5], &vals[6], &vals[7], &vals[8], &vals[9]); err != nil {
			return nil, err
		}
		c.processKey = process.Int64
		if !process.Valid {
			c.processKey = -c.styleID
		}
		c.line = vals[0]
		c.names = make(map[string][]string, len(spotColumns))
		for i, col := range spotColumns {
			if col == "changeover_evac_nodes" {
				// A JSON array, or '' for none (marshalEvacNodes).
				var nodes []string
				_ = json.Unmarshal([]byte(vals[i]), &nodes)
				c.names[col] = nodes
				continue
			}
			if vals[i] != "" {
				c.names[col] = []string{vals[i]}
			}
		}
		out = append(out, c)
	}
	return out, rs.Err()
}

// spotConflict applies the rule to the finished table and reports every
// conflict it finds, so one refused save names them all.
func spotConflict(rows []spotClaim) error {
	var errs []error
	for i, k := range rows {
		spot := k.spot()
		if spot == "" {
			continue
		}
		for _, col := range spotColumns {
			if col == "inbound_staging" || col == "keep_staged_node" {
				continue
			}
			for _, n := range k.names[col] {
				if n == spot {
					errs = append(errs, fmt.Errorf("%w: %s keeps its spare at %s and also names it as %s; "+
						"a kept spare's spot cannot be one of its own line's routes other than its inbound staging",
						domain.ErrKeepStagedSpot, k.label(), spot, col))
				}
			}
		}
		for j, c := range rows {
			if i == j {
				continue
			}
			sameProcessOtherStyle := c.processKey == k.processKey && c.styleID != k.styleID
			for _, col := range spotColumns {
				if sameProcessOtherStyle && (col == "inbound_staging" || col == "outbound_staging" || col == "keep_staged_node") {
					continue
				}
				// Two kept spots on one node are one conflict, reported once.
				if col == "keep_staged_node" && j < i && c.spot() == spot {
					continue
				}
				for _, n := range c.names[col] {
					if n != spot {
						continue
					}
					where := "in the same style"
					switch {
					case sameProcessOtherStyle:
						where = "in another style of the same process, which may reuse it as staging only"
					case c.processKey != k.processKey:
						where = "in another process"
					}
					errs = append(errs, fmt.Errorf("%w: node %s is the kept spot (keep_staged_node) of %s, "+
						"and %s names it as %s, %s. Checked across this Edge's claims only",
						domain.ErrKeepStagedSpot, spot, k.label(), c.label(), col, where))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// refuseMovingABusySpot refuses a transaction that moved or cleared a spot
// (keep_staged_node changed or cleared, or the claim removed)
// while a non-terminal order still delivers to the old spot: that order is a
// refill for a spare the line no longer keeps there. The orders read runs only
// when a spot did move.
func refuseMovingABusySpot(db DBTX, rows []spotClaim, before []KeptSpot) ([]KeptSpot, error) {
	if len(before) == 0 {
		return nil, nil
	}
	type key struct {
		style int64
		line  string
	}
	now := make(map[key]string, len(rows))
	styleNames := map[int64]string{}
	for _, c := range rows {
		styleNames[c.styleID] = c.style
		if s := c.spot(); s != "" {
			now[key{c.styleID, c.line}] = s
		}
	}
	var moved []KeptSpot
	seen := map[string]bool{}
	for _, b := range before {
		if b.Spot == "" || now[key{b.StyleID, b.Line}] == b.Spot || seen[b.Spot] {
			continue
		}
		seen[b.Spot] = true
		moved = append(moved, b)
	}
	if len(moved) == 0 {
		return nil, nil
	}
	args := make([]any, len(moved))
	for i, m := range moved {
		args[i] = m.Spot
	}
	rs, err := db.Query(fmt.Sprintf(`SELECT delivery_node, COUNT(*) FROM orders
		WHERE delivery_node IN (%s) AND status NOT IN (%s) GROUP BY delivery_node`,
		strings.TrimSuffix(strings.Repeat("?,", len(moved)), ","), protocol.TerminalStatusSQLList()), args...)
	if err != nil {
		return nil, fmt.Errorf("keep_staged_node spot check: open orders: %w", err)
	}
	defer rs.Close()
	open := map[string]int{}
	for rs.Next() {
		var node string
		var n int
		if err := rs.Scan(&node, &n); err != nil {
			return nil, err
		}
		open[node] = n
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	var errs []error
	for _, m := range moved {
		if n := open[m.Spot]; n > 0 {
			style := styleNames[m.StyleID]
			if style == "" {
				style = fmt.Sprintf("#%d", m.StyleID)
			}
			errs = append(errs, fmt.Errorf("%w: style %q line %s kept its spare at %s and %d open order(s) "+
				"still deliver there; let them finish or cancel them before moving or clearing the spot",
				domain.ErrKeepStagedSpot, style, m.Line, m.Spot, n))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return moved, nil
}
