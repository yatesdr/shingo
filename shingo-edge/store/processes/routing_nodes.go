// routing_nodes.go — the process routing set (process_routing_nodes): the
// nodes a process may route material through that are not its own positions.
// domain/routing_set.go says what the set is and why it is a table.

package processes

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// RoutingNode and RoutingNodeInput are the routing-set data types; the structs
// live in shingoedge/domain.
type (
	RoutingNode      = domain.RoutingNode
	RoutingNodeInput = domain.RoutingNodeInput
)

// ErrInvalidRoutingRole refuses a role outside source / staging / destination.
// 'waypoint' in particular is not a role: key routes are validated against
// the map, not against this list.
var ErrInvalidRoutingRole = errors.New("routing role must be source, staging or destination")

// ErrRoutingNodeIsPosition refuses a routing row for a node that is one of the
// process's own positions. Positions stay in process_nodes; the routing
// picture is the union of the two, and a node in both halves would be
// offered twice.
var ErrRoutingNodeIsPosition = errors.New("is a position of this process; positions stay in process_nodes")

// ErrRoutingNodeNotFound is a routing row id the process does not have.
var ErrRoutingNodeNotFound = errors.New("routing node not found in this process")

const routingSelect = `id, process_id, core_node_name, role, label, sequence, enabled, origin, called_by, created_at`

// routingRoleOrder groups a list source / staging / destination — the order
// material moves, and the order the desktop shows them.
const routingRoleOrder = `CASE role WHEN 'source' THEN 0 WHEN 'staging' THEN 1 ELSE 2 END`

func scanRoutingNode(scanner interface{ Scan(...any) error }) (RoutingNode, error) {
	var r RoutingNode
	var createdAt string
	if err := scanner.Scan(&r.ID, &r.ProcessID, &r.CoreNodeName, &r.Role, &r.Label, &r.Sequence,
		&r.Enabled, &r.Origin, &r.CalledBy, &createdAt); err != nil {
		return r, err
	}
	r.CreatedAt = helpers.ScanTime(createdAt)
	return r, nil
}

// ListRoutingNodes returns a process's routing set, grouped by role in
// source / staging / destination order, then by sequence and name. It carries
// no style counts: it is on the composer's hot path (the block, the preview,
// the save), and the counts are the Routing panel's (RoutingSet).
func ListRoutingNodes(db DBTX, processID int64) ([]RoutingNode, error) {
	rows, err := db.Query(`SELECT `+routingSelect+` FROM process_routing_nodes
		WHERE process_id = ? ORDER BY `+routingRoleOrder+`, sequence, core_node_name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RoutingNode
	for rows.Next() {
		r, err := scanRoutingNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRoutingNodesWithCounts is ListRoutingNodes with StyleCount filled: how
// many of the process's live styles name each node in that row's role, the
// evidence the Routing panel puts under a backfilled name. It counts per role
// (a live source may be nobody's destination) and in Go, from the claims it
// reads once, because the SQL form is unindexable. domain.CountRoutingStyles
// holds the matching rule; the removal warning states it again in SQL
// (routingFieldMatch).
// PIN: TestRoutingNodes_ListCountsTheStylesBehindEachName
func ListRoutingNodesWithCounts(db *sql.DB, processID int64) ([]RoutingNode, error) {
	rows, err := ListRoutingNodes(db, processID)
	if err != nil {
		return nil, err
	}
	claims, err := ListLiveClaimsByProcess(db, processID)
	if err != nil {
		return nil, err
	}
	domain.CountRoutingStyles(rows, claims)
	return rows, nil
}

// RoutingSetNames is the set of nodes a process may route through: its live
// positions and every member of its routing set, enabled or not, the universe
// a flow preset is validated against. Enabled is the engineer filtering what
// the composer offers, not what a flow may name: flow/save does not read it,
// so a filter here would refuse to name a flow the press runs.
// PIN: TestFlowPreset_RefusesANodeOutsidePositionsAndRoutingSet
func RoutingSetNames(db *sql.DB, processID int64) (map[string]bool, error) {
	rows, err := db.Query(`SELECT core_node_name FROM process_nodes WHERE process_id = ?1 AND deleted_at IS NULL
		AND derived = 0
		UNION SELECT core_node_name FROM process_routing_nodes WHERE process_id = ?1`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name = strings.TrimSpace(name); name != "" {
			out[name] = true
		}
	}
	return out, rows.Err()
}

// isLivePosition reports whether name is one of the process's live
// positions; a derived seat is none (Node.Derived), so a routing row may name
// a node the claims name as a pair, as it might before the seat derivation.
func isLivePosition(db DBTX, processID int64, name string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM process_nodes
		WHERE process_id = ? AND core_node_name = ? AND deleted_at IS NULL AND derived = 0`, processID, name).Scan(&n)
	return n > 0, err
}

// UpsertRoutingNode inserts a routing row or updates the one already there
// for the same (process, node, role), and returns the row id. A second role for
// the same node is a second row: a buffer can be a source and a destination.
// Origin defaults to engineer. kinds is Core's lane set, and a row naming a
// lane is refused in every role (domain.CoreNodeKinds.RefuseRoutingRow): the
// composer offers these rows on a claim's legs, and no leg may name a lane.
func UpsertRoutingNode(db DBTX, kinds domain.CoreNodeKinds, in RoutingNodeInput) (int64, error) {
	in.CoreNodeName = strings.TrimSpace(in.CoreNodeName)
	if in.CoreNodeName == "" {
		return 0, fmt.Errorf("routing node name is required")
	}
	if !domain.IsRoutingRole(in.Role) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidRoutingRole, in.Role)
	}
	if err := kinds.RefuseRoutingRow(in.Role, in.CoreNodeName); err != nil {
		return 0, err
	}
	if in.Origin == "" {
		in.Origin = domain.RoutingOriginEngineer
	}
	if in.Origin != domain.RoutingOriginEngineer && in.Origin != domain.RoutingOriginBackfill {
		return 0, fmt.Errorf("routing origin must be engineer or backfill, got %q", in.Origin)
	}
	if pos, err := isLivePosition(db, in.ProcessID, in.CoreNodeName); err != nil {
		return 0, err
	} else if pos {
		return 0, fmt.Errorf("%s %w", in.CoreNodeName, ErrRoutingNodeIsPosition)
	}
	if _, err := db.Exec(`INSERT INTO process_routing_nodes
		(process_id, core_node_name, role, label, sequence, enabled, origin, called_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(process_id, core_node_name, role) DO UPDATE SET
			label = excluded.label, sequence = excluded.sequence, enabled = excluded.enabled,
			origin = excluded.origin, called_by = excluded.called_by`,
		in.ProcessID, in.CoreNodeName, in.Role, in.Label, in.Sequence, in.Enabled, in.Origin, in.CalledBy); err != nil {
		return 0, err
	}
	var id int64
	err := db.QueryRow(`SELECT id FROM process_routing_nodes WHERE process_id = ? AND core_node_name = ? AND role = ?`,
		in.ProcessID, in.CoreNodeName, in.Role).Scan(&id)
	return id, err
}

// SetRoutingNodeEnabled flips one row of processID's set and records who in
// called_by. Switching a row on is the approval: an engineer saying operators
// may pick the name, so its origin becomes engineer. Switching it off leaves
// the origin, since an engineer has touched the row. Switching on a row the
// leg rule refuses (a lane, or a group member as a source or destination,
// stored before the saves refused one) is refused, with one SELECT, when a
// node list is heard; switching off is not refused. UpsertRoutingNode can
// write backfill, but its non-test callers stamp engineer (www
// apiUpsertRoutingNode, the root store's PutRoutingNodes).
// PIN: TestRoutingNodes_EnablingABackfillIsTheApproval
func SetRoutingNodeEnabled(db *sql.DB, kinds domain.CoreNodeKinds, processID, id int64, enabled bool, calledBy string) error {
	if enabled && !kinds.Empty() {
		var name, role string
		switch err := db.QueryRow(`SELECT core_node_name, role FROM process_routing_nodes
			WHERE id = ? AND process_id = ?`, id, processID).Scan(&name, &role); {
		case errors.Is(err, sql.ErrNoRows):
			return ErrRoutingNodeNotFound
		case err != nil:
			return err
		}
		if err := kinds.RefuseRoutingRow(role, name); err != nil {
			return err
		}
	}
	res, err := db.Exec(`UPDATE process_routing_nodes
		SET enabled = ?, called_by = ?,
		    origin = CASE WHEN ? = 1 THEN ? ELSE origin END
		WHERE id = ? AND process_id = ?`,
		enabled, calledBy, enabled, domain.RoutingOriginEngineer, id, processID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrRoutingNodeNotFound
	}
	return nil
}

// routingFieldMatch is the claim-side predicate for one role: which claim
// fields name a node in that role. The removal's warning matches the FIELD, not
// the name — a node that is a live source is nobody's destination.
func routingFieldMatch(role string) string {
	switch role {
	case domain.RoutingRoleSource:
		return `TRIM(c.inbound_source) = ?1`
	case domain.RoutingRoleStaging:
		return `(TRIM(c.inbound_staging) = ?1 OR TRIM(c.outbound_staging) = ?1)`
	default:
		return `TRIM(c.outbound_destination) = ?1`
	}
}

// RoutingDeletion is one row a routing set write took out: its node and role,
// and the live styles whose claims still name it in the matching field.
type RoutingDeletion struct {
	Name, Role string
	Styles     []string
}

// DeleteRoutingNode removes one row and returns its node and role with the
// live styles whose claims still name it in the matching field. It does not
// refuse over them: a removal warns what it orphans, and a claim is the
// style's own and goes on routing through the node.
// PIN: TestRoutingNodes_DeleteNamesTheStylesStillRoutingThroughIt
func DeleteRoutingNode(db DBTX, processID, id int64) (name, role string, styles []string, err error) {
	switch err := db.QueryRow(`SELECT core_node_name, role FROM process_routing_nodes
		WHERE id = ? AND process_id = ?`, id, processID).Scan(&name, &role); {
	case errors.Is(err, sql.ErrNoRows):
		return "", "", nil, ErrRoutingNodeNotFound
	case err != nil:
		return "", "", nil, err
	}
	rows, err := db.Query(`SELECT DISTINCT s.name FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.process_id = ?2 AND s.deleted_at IS NULL AND c.retired_at IS NULL AND `+routingFieldMatch(role)+`
		ORDER BY s.name`, name, processID)
	if err != nil {
		return "", "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", "", nil, err
		}
		styles = append(styles, s)
	}
	if err := rows.Err(); err != nil {
		return "", "", nil, err
	}
	if _, err := db.Exec(`DELETE FROM process_routing_nodes WHERE id = ? AND process_id = ?`, id, processID); err != nil {
		return "", "", nil, err
	}
	return name, role, styles, nil
}

// RoutingSet is the Routing tab's answer in two reads: the rows, and the
// process's live claims for each row's count of live styles naming it in its
// role (domain.CountRoutingStyles; the removal warning states the same rule in
// SQL, routingFieldMatch).
func RoutingSet(db *sql.DB, processID int64) ([]RoutingNode, error) {
	rows, err := ListRoutingNodes(db, processID)
	if err != nil {
		return nil, err
	}
	claims, err := ListLiveClaimsByProcess(db, processID)
	if err != nil {
		return nil, err
	}
	domain.CountRoutingStyles(rows, claims)
	return rows, nil
}
