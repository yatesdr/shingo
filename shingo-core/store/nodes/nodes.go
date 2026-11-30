// Package nodes holds node-aggregate persistence for shingo-core: node CRUD,
// node types, group and lane layout, node properties, station and payload
// bindings, and node-state queries. The outer store/ keeps one-line delegate
// methods on *store.DB; callers name nodes.Node and its siblings directly.
// Readers that join bins or payloads (GetGroupLayout, ListNodeStates,
// GetEffectivePayloads, FindSourceBinInLane) are composition methods at the
// outer store/ level.
package nodes

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/reservations"
)

// Node is the node domain entity. The struct lives in shingocore/domain; this
// alias keeps the nodes.Node name used by every read helper, ScanNode,
// Create/Update, and cross-aggregate callers at the outer store/ level.
type Node = domain.Node

// SelectCols and FromClause are exported so cross-aggregate readers
// at the outer store/ level can compose their own WHERE clauses.
const SelectCols = `n.id, n.name, COALESCE(n.display_name, ''), n.is_synthetic, n.zone, n.enabled, n.depth, n.created_at, n.updated_at, n.node_type_id, n.parent_id, COALESCE(nt.code, ''), COALESCE(pn.name, ''), n.claimed_by`
const FromClause = `FROM nodes n LEFT JOIN node_types nt ON nt.id = n.node_type_id LEFT JOIN nodes pn ON pn.id = n.parent_id`

// ScanNode reads a single nodes row (with joined node_type and parent name).
// Exported for cross-aggregate readers at the outer store/ level.
func ScanNode(row interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var depth sql.NullInt32
	var nodeTypeID, parentID, claimedBy sql.NullInt64
	err := row.Scan(&n.ID, &n.Name, &n.DisplayName, &n.IsSynthetic, &n.Zone, &n.Enabled, &depth, &n.CreatedAt, &n.UpdatedAt,
		&nodeTypeID, &parentID, &n.NodeTypeCode, &n.ParentName, &claimedBy)
	if err != nil {
		return nil, err
	}
	if depth.Valid {
		d := int(depth.Int32)
		n.Depth = &d
	}
	if nodeTypeID.Valid {
		n.NodeTypeID = &nodeTypeID.Int64
	}
	if parentID.Valid {
		n.ParentID = &parentID.Int64
	}
	if claimedBy.Valid {
		n.ClaimedBy = &claimedBy.Int64
	}
	return &n, nil
}

// LoaderPinJoin and LoaderPinCols are a group child's part pin, read in the
// child list's own statement (Node.Pin, Node.LoaderHome): the home of a live
// dedicated loader standing on the node (n), and that home's part.
// bin_loader_homes is unique per position node, so the join adds no row. A
// shared window's row is not a pin (its windows stage whatever the loader
// stages), nor is an archived loader's.
const (
	LoaderPinJoin = ` LEFT JOIN (bin_loader_homes lp JOIN bin_loaders lpl ON lpl.id = lp.loader_id
		AND lpl.archived_at IS NULL AND lpl.layout = '` + protocol.LoaderLayoutDedicatedPositions + `')
		ON lp.position_node_id = n.id`
	LoaderPinCols = `COALESCE(lp.payload_code, ''), COALESCE(lp.home_kind = '` + protocol.LoaderHomeKindHome + `', false)`
)

// ScanChildNode reads a nodes row with LoaderPinCols after SelectCols, and any
// extra columns after those.
func ScanChildNode(row interface{ Scan(...any) error }, extra ...any) (*Node, error) {
	var pin string
	var home bool
	n, err := ScanNode(withTrailingCols{row, append([]any{&pin, &home}, extra...)})
	if err != nil {
		return nil, err
	}
	n.Pin, n.LoaderHome = pin, home
	return n, nil
}

// ScanNodes reads all nodes rows from a *sql.Rows.
func ScanNodes(rows *sql.Rows) ([]*Node, error) {
	var nodes []*Node
	for rows.Next() {
		n, err := ScanNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// ClaimSlotTx is the reservation-guarded slot claim, the slot mirror of
// bins.ClaimTx, run in the caller's transaction so the claim and the
// reservation's confirm commit together (store.DB.ConfirmSlotClaim). It claims
// a slot unclaimed or already the order's (a claimed, still-pending slot heals
// on retry), only under the order's own pending slot reservation, for an order
// not ended (ErrOwnerEnded), and with no bin on the node as the plan will find
// it: less the bins in takenFirst this order still holds (dispatch's
// binsAtStep), and less partnerTaken's bins while partnerID holds each by a
// confirmed claim, is not terminal and is this order's linked sibling. Holds are
// re-read inside the statement. The un-reserved ClaimSlot is gone.
// PIN: TestConfirmSlotClaim_RefusesWithoutReservation, TestConfirmSlotClaim_RefusesThePlansOwnBinOnceItLosesTheHold
// PIN: TestConfirmSlotClaim_ClearsABinThePlanTakesFirst, TestClaimSlotPartner_CreditsALiveSiblingsHeldBin
// PIN: TestClaimSlotPartner_RefusesWhenThePartnerReleasedItsBin, TestClaimSlotPartner_RefusesASiblingLinkMismatch
func ClaimSlotTx(tx *sql.Tx, nodeID, orderID int64, takenFirst []int64, partnerID int64, partnerTaken []int64) error {
	if takenFirst == nil {
		takenFirst = []int64{} // an array, not NULL: NULL would make the clause vacuous
	}
	if partnerTaken == nil || partnerID == 0 {
		partnerTaken = []int64{}
	}
	// The owner test is taken before this UPDATE's row lock, the transaction's
	// first (reservations.OwnerLiveSQL); the partner arm reads the partner's
	// row without locking it. IS NOT DISTINCT FROM, not =: an unclaimed bin's NULL
	// claimed_by inside the NOT would drop the bin from the subquery and wave
	// the claim through on the bin it must refuse.
	var live bool
	var n int
	err := tx.QueryRow(`WITH live AS (SELECT `+reservations.OwnerLiveSQL(1)+` AS ok),
		upd AS (
		UPDATE nodes SET claimed_by=$1, updated_at=NOW()
		WHERE id=$2 AND (claimed_by IS NULL OR claimed_by=$1)
		  AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = $2
		      AND NOT ((b.id = ANY($3::bigint[])
		               AND (b.claimed_by IS NOT DISTINCT FROM $1 OR EXISTS (SELECT 1 FROM reservations r
		                    WHERE r.bin_id = b.id AND r.order_id = $1 AND `+reservations.ActiveStateSQL("r.")+`)))
		            OR (b.id = ANY($5::bigint[])
		               AND b.claimed_by IS NOT DISTINCT FROM $4::bigint
		               AND EXISTS (SELECT 1 FROM reservations pr
		                    WHERE pr.bin_id = b.id AND pr.order_id = $4::bigint AND pr.state = '`+string(reservations.StateConfirmed)+`')
		               AND EXISTS (SELECT 1 FROM orders p JOIN orders l ON l.id = $1
		                    WHERE p.id = $4::bigint AND l.sibling_order_uuid = p.edge_uuid
		                      AND p.status NOT IN (`+protocol.TerminalStatusSQLList()+`)))))
		  AND `+reservations.HeldByOwnerSQL(reservations.KindSlot, 1, 2)+`
		  AND (SELECT ok FROM live)
		RETURNING 1)
		SELECT (SELECT ok FROM live), (SELECT count(*) FROM upd)`,
		orderID, nodeID, takenFirst, partnerID, partnerTaken).Scan(&live, &n)
	if err != nil {
		return err
	}
	if !live {
		return reservations.ErrOwnerEnded
	}
	if n == 0 {
		return fmt.Errorf("slot %d claim refused: already claimed, occupied, or no pending reservation", nodeID)
	}
	return nil
}

// UnclaimSlot releases a single slot's claim. Mirrors bins.Unclaim.
func UnclaimSlot(db *sql.DB, nodeID int64) error {
	_, err := db.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE id=$1`, nodeID)
	return err
}

// UnclaimOrderSlots releases every slot claimed by orderID. The arrival path
// calls it once the order's bins have landed
// (engine.Engine.applyBinArrivalForOrder); the terminal path clears slot
// claims in its own statement (store.releaseOrderHoldingsTx).
func UnclaimOrderSlots(db *sql.DB, orderID int64) error {
	_, err := db.Exec(`UPDATE nodes SET claimed_by=NULL, updated_at=NOW() WHERE claimed_by=$1`, orderID)
	return err
}

// ErrNameBlank refuses a node, group or lane with no name. The fleet, the
// stations and every order know a node by its name, and "" is what an order's
// source or delivery holds when it names no node, so a node with no name could
// be the pickup or the drop of no order.
// PIN: TestNodeName_TheFourWritesOfANodesName
var ErrNameBlank = errors.New("a node needs a name: the fleet, the stations and every order know a node by it")

// NameIsBlank is the one rule for a node's name: a name with nothing in it but
// white space is none. The four statements that write a name refuse one
// (Create, Update, CreateGroup, AddLane); scene sync skips a fleet location so
// named; Core's boot report names a stored node so named.
func NameIsBlank(name string) bool { return strings.TrimSpace(name) == "" }

// Create inserts a new node and sets n.ID on success.
func Create(db *sql.DB, n *Node) error {
	// Trimmed here as well as at the form: scene sync and the other
	// non-handler callers write through this door too. Silent, no warning log.
	n.Name = strings.TrimSpace(n.Name)
	if NameIsBlank(n.Name) {
		return fmt.Errorf("create node: %w", ErrNameBlank)
	}
	if err := requireMarkedGroup(db, n); err != nil {
		return err
	}
	id, err := helpers.InsertID(db, `INSERT INTO nodes (name, is_synthetic, zone, enabled, depth, node_type_id, parent_id) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		n.Name, n.IsSynthetic, n.Zone, n.Enabled, helpers.NullableInt(n.Depth), helpers.NullableInt64(n.NodeTypeID), helpers.NullableInt64(n.ParentID))
	if err != nil {
		return fmt.Errorf("create node: %w", err)
	}
	n.ID = id
	return flattenOffLane(db, id)
}

// flattenOffLaneSQL is the one rule for a depth directly under a group. Depth
// is a slot's place in a LANE, front to back; a physical node directly under an
// NGRP is a flat position, and its depth is 1 (plantspec's rule for a
// position). It rewrites node $1 and its children, so a lane retyped as a group
// takes its slots with it. Synthetic nodes keep theirs (a LANE's own depth
// ranks the lane in its group). A node with no parent has no depth: ClearParent
// and DeleteGroup clear it as they unparent. A depth left behind matters because
// storage ranks a flat group's spots by depth (binresolver.candidateBetter).
// PIN: TestNodeLeavingALaneIsAFlatPosition, TestNodeFormOutOfALaneIsAFlatPosition, TestDeleteGroupLeavesNoDepth
const flattenOffLaneSQL = `
	UPDATE nodes c SET depth = 1, updated_at = NOW()
	WHERE (c.id = $1 OR c.parent_id = $1)
	  AND c.is_synthetic = false
	  AND c.depth IS DISTINCT FROM 1 AND c.depth IS NOT NULL
	  AND EXISTS (SELECT 1 FROM nodes p WHERE p.id = c.parent_id
	              AND p.node_type_id = (SELECT id FROM node_types WHERE code = 'NGRP'))`

// flattenOffLane applies flattenOffLaneSQL to node id and its children.
func flattenOffLane(q Execer, id int64) error {
	if _, err := q.Exec(flattenOffLaneSQL, id); err != nil {
		return fmt.Errorf("flatten depth off lane for node %d: %w", id, err)
	}
	return nil
}

// Update writes the mutable columns on a node.
//
// Parentage is guarded here rather than at the caller: this statement sets
// parent_id directly (it does not go through SetParent), and the node form posts
// straight into it. A guard a caller has to remember is a guard that gets
// forgotten — and the thing it prevents makes every recursive walk over the tree
// run forever.
func Update(db *sql.DB, n *Node) error {
	n.Name = strings.TrimSpace(n.Name)
	if NameIsBlank(n.Name) {
		return fmt.Errorf("update node %d: %w", n.ID, ErrNameBlank)
	}
	if n.ParentID != nil {
		if err := CheckParentage(db, n.ID, *n.ParentID); err != nil {
			return err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("update node: begin: %w", err)
	}
	defer tx.Rollback()

	if err := checkEnabledIsLaneGrain(tx, n); err != nil {
		return err
	}
	if err := requireMarkedGroup(tx, n); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE nodes SET name=$1, is_synthetic=$2, zone=$3, enabled=$4, depth=$5, node_type_id=$6, parent_id=$7, updated_at=NOW() WHERE id=$8`,
		n.Name, n.IsSynthetic, n.Zone, n.Enabled, helpers.NullableInt(n.Depth), helpers.NullableInt64(n.NodeTypeID), helpers.NullableInt64(n.ParentID), n.ID); err != nil {
		return fmt.Errorf("update node: %w", err)
	}
	if err := cascadeEnabledToSlots(tx, n); err != nil {
		return err
	}
	if err := flattenOffLane(tx, n.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrSlotEnabledFollowsLane refuses to switch one slot of a lane on or off.
// Disable is lane-grain: one switch for a lane and everything under it. A lane
// is a physical corridor (a robot reaches slot 3 by passing slots 1 and 2), so
// one dead slot in the middle is not a state the plant can act on: readers that
// honour enabled would route around a slot still physically in the way, while
// the geometry readers (helpers.LaneBlockerPredicate and everything composed
// from it) do not read enabled, since occupancy is physical. Refusing the state
// leaves no mixed lane to reconcile.
// PIN: TestDeadNode_OneSlotInALaneCannotBeSwitchedOff
var ErrSlotEnabledFollowsLane = errors.New("a slot's enabled state follows its lane; disable the lane, not one slot in it")

// checkEnabledIsLaneGrain refuses an enabled flip on a node that is a slot in a
// lane. It compares against the STORED value rather than refusing outright, so
// every ordinary edit of a slot — renaming it, re-zoning it, reordering depth —
// still passes; only a change to `enabled` itself is refused.
// PIN: TestDeadNode_OrdinaryEditsOfASlotStillPass
func checkEnabledIsLaneGrain(tx *sql.Tx, n *Node) error {
	var (
		parentIsLane  bool
		storedEnabled bool
	)
	err := tx.QueryRow(`
		SELECT COALESCE(pt.code, '') = $2, n.enabled
		FROM nodes n
		LEFT JOIN nodes p    ON p.id  = n.parent_id
		LEFT JOIN node_types pt ON pt.id = p.node_type_id
		WHERE n.id = $1`, n.ID, protocol.NodeClassLANE).Scan(&parentIsLane, &storedEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // a row that is not there is not a slot; the UPDATE will no-op
	}
	if err != nil {
		return fmt.Errorf("update node %d: read lane grain: %w", n.ID, err)
	}
	if parentIsLane && n.Enabled != storedEnabled {
		return fmt.Errorf("%w (node %d)", ErrSlotEnabledFollowsLane, n.ID)
	}
	return nil
}

// cascadeEnabledToSlots carries a LANE's enabled state to every slot under it,
// so a lane switched off leaves no slot that a reader honouring the flag would
// still source from, dig in, deliver to or count stock at. It runs on every
// lane update, not only when the flag changed: that heals a lane whose slots
// drifted before the grain was enforced, the next time the lane is saved.
// Writing the value a slot already holds touches no row.
// PIN: TestDeadNode_DisablingALaneDisablesEverySlotUnderIt, TestDeadNode_EnablingALaneHealsAMixedLane
func cascadeEnabledToSlots(tx *sql.Tx, n *Node) error {
	if n.NodeTypeCode != protocol.NodeClassLANE {
		return nil
	}
	if _, err := tx.Exec(`UPDATE nodes SET enabled = $1, updated_at = NOW()
		WHERE parent_id = $2 AND enabled <> $1`, n.Enabled, n.ID); err != nil {
		return fmt.Errorf("update node %d: cascade enabled to slots: %w", n.ID, err)
	}
	return nil
}

// Delete removes a node by ID.
func Delete(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM nodes WHERE id=$1`, id)
	return keptBy(db, err, id)
}

// Get fetches a node by ID.
func Get(db *sql.DB, id int64) (*Node, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s %s WHERE n.id=$1`, SelectCols, FromClause), id)
	return ScanNode(row)
}

// GetByName fetches a node by its unique name.
func GetByName(db *sql.DB, name string) (*Node, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s %s WHERE n.name=$1`, SelectCols, FromClause), name)
	return ScanNode(row)
}

// GetByDotName resolves a node name that may use dot-notation (PARENT.CHILD).
// If the name contains a dot, it looks up the child under the given parent.
// Otherwise it falls back to GetByName.
func GetByDotName(db *sql.DB, name string) (*Node, error) {
	parts := strings.SplitN(name, ".", 2)
	if len(parts) != 2 {
		return GetByName(db, name)
	}
	row := db.QueryRow(fmt.Sprintf(`SELECT %s %s WHERE n.name=$1 AND n.parent_id IN (SELECT id FROM nodes WHERE name=$2)`, SelectCols, FromClause), parts[1], parts[0])
	return ScanNode(row)
}

// GetByDotNames is GetByDotName over many names in one statement. The map holds
// each name that resolved, keyed by the name as asked; a name GetByDotName
// answers sql.ErrNoRows for is absent. Both arms are GetByDotName's: a name is
// split at its first dot only, so "A.B.C" asks for a child named "B.C" under a
// node named "A", and a name with no dot is matched whole. nodes.name is
// UNIQUE, so no name can resolve to two rows.
// PIN: TestGetByDotNames_AgreesWithGetByDotName
func GetByDotNames(db helpers.RowsQuerier, names []string) (map[string]*Node, error) {
	found := make(map[string]*Node, len(names))
	if len(names) == 0 {
		return found, nil
	}
	// One VALUES row per distinct name: (asked, parent, child), parent NULL for
	// a bare name. Explicit placeholders, as bins.ListByNodes builds its list.
	seen := make(map[string]bool, len(names))
	var values []string
	var args []any
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		var parent any
		child := name
		if parts := strings.SplitN(name, ".", 2); len(parts) == 2 {
			parent, child = parts[0], parts[1]
		}
		i := len(args)
		values = append(values, fmt.Sprintf("($%d::text, $%d::text, $%d::text)", i+1, i+2, i+3))
		args = append(args, name, parent, child)
	}
	query := fmt.Sprintf(`SELECT q.asked, %s
		FROM (VALUES %s) AS q(asked, parent, child)
		JOIN nodes n ON n.name = q.child
		LEFT JOIN node_types nt ON nt.id = n.node_type_id
		LEFT JOIN nodes pn ON pn.id = n.parent_id
		WHERE q.parent IS NULL OR n.parent_id IN (SELECT id FROM nodes WHERE name = q.parent)`,
		SelectCols, strings.Join(values, ", "))
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var asked string
		n, err := ScanNode(askedThenNode{rows, &asked})
		if err != nil {
			return nil, err
		}
		found[asked] = n
	}
	return found, rows.Err()
}

// askedThenNode reads GetByDotNames' first column (the name as asked) into
// asked and hands the rest to ScanNode's destinations.
type askedThenNode struct {
	rows  *sql.Rows
	asked *string
}

func (a askedThenNode) Scan(dest ...any) error {
	return a.rows.Scan(append([]any{a.asked}, dest...)...)
}

// DeleteCarrierNodeIfEmpty removes a per-robot carrier node (`_ROBOT:<vehicle>`)
// once no bin is on it. Carrier nodes are created lazily as robots pick bins
// up (engine's carrierNode), so without this they would accumulate, one per
// vehicle that ever carried a stranded bin, on a table operators read.
//
// One statement, and its NOT EXISTS is the interlock: a park that has created
// the node but not yet moved its bin onto it either lands first, and the delete
// declines, or finds the node gone and its move fails. A node with a bin on it
// is not deleted. The is_synthetic guard spares a hand-made physical node that
// happens to be named `_ROBOT:something`.
func DeleteCarrierNodeIfEmpty(db *sql.DB, name string) error {
	_, err := db.Exec(`DELETE FROM nodes n WHERE n.name=$1 AND n.is_synthetic
		AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id)`, name)
	return err
}

// RetireEmptyCarrierNodes removes every carrier node (synthetic, its name
// starting with prefix) that holds no bin, and returns how many went and how
// many are left, each still carrying a bin, in one statement: the outer SELECT
// reads the table as it stood before the DELETE, so the deleted rows are
// subtracted. The engine sweeps by shape (engine.Engine.retireEmptyCarrierNodes)
// because a recovery order's unload ends in arrival handling that knows nothing
// of carrier nodes. The name test is starts_with, a literal prefix: a LIKE
// would read the prefix's `_` as any one character. One node a foreign key
// holds fails the whole statement; the engine then retires node by node.
func RetireEmptyCarrierNodes(db *sql.DB, prefix string) (deleted, left int64, err error) {
	err = db.QueryRow(`WITH gone AS (
			DELETE FROM nodes n WHERE n.is_synthetic AND starts_with(n.name, $1)
				AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id)
			RETURNING 1)
		SELECT (SELECT COUNT(*) FROM gone),
			(SELECT COUNT(*) FROM nodes n WHERE n.is_synthetic AND starts_with(n.name, $1)) - (SELECT COUNT(*) FROM gone)`,
		prefix).Scan(&deleted, &left)
	return deleted, left, err
}

// List returns every node ordered by name.
func List(db *sql.DB) ([]*Node, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s ORDER BY n.name`, SelectCols, FromClause))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanNodes(rows)
}

// ListChildren returns all direct children of a parent ordered by name.
func ListChildren(db *sql.DB, parentID int64) ([]*Node, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s WHERE n.parent_id=$1 ORDER BY n.name`, SelectCols, FromClause), parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanNodes(rows)
}

// ListPhysicalChildren is the direct non-synthetic children of many parents in
// one statement, each parent's in name order: ListChildren with synthetic
// children dropped, batched. A parent with no such child is absent. The bins
// feed reads a watched group's members with it (messaging's readWatch).
// PIN: TestListPhysicalChildren_AgreesWithListChildren
func ListPhysicalChildren(db helpers.RowsQuerier, parentIDs []int64) (map[int64][]*Node, error) {
	out := make(map[int64][]*Node, len(parentIDs))
	if len(parentIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(parentIDs))
	args := make([]any, len(parentIDs))
	for i, id := range parentIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT %s %s WHERE n.parent_id IN (%s) AND NOT n.is_synthetic ORDER BY n.parent_id, n.name`,
		SelectCols, FromClause, strings.Join(placeholders, ",")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	children, err := ScanNodes(rows)
	if err != nil {
		return nil, err
	}
	for _, c := range children {
		out[*c.ParentID] = append(out[*c.ParentID], c)
	}
	return out, nil
}

// SetParent assigns a node to a parent.
//
// Guarded, and this is the reparent path: the drag-and-drop endpoint and the
// lane-slot reorder both arrive here through Reparent. See CheckParentage.
func SetParent(db *sql.DB, nodeID, parentID int64) error {
	if err := CheckParentage(db, nodeID, parentID); err != nil {
		return err
	}
	if err := requireMarkedParent(db, nodeID, &parentID); err != nil {
		return err
	}
	if _, err := db.Exec(`UPDATE nodes SET parent_id=$1, updated_at=NOW() WHERE id=$2`, parentID, nodeID); err != nil {
		return err
	}
	return flattenOffLane(db, nodeID)
}

// SetDisplayName writes the node's person-readable name. The node's own Name
// is the fleet's identity and should not be edited from shingo: the Nodes page
// sends it back unchanged, though /nodes/update writes whatever name a request
// sends. Renamed, a top-level physical node is deleted by the next scene sync;
// a node in a group or lane is kept, and the sync adds a second node under the
// fleet's name (scenesync.SyncFleetNodes). Empty clears, which renders the
// fleet's name again. It writes display_name alone, leaving the fleet's name as
// it is.
func SetDisplayName(db *sql.DB, nodeID int64, displayName string) error {
	_, err := db.Exec(`UPDATE nodes SET display_name=$1, updated_at=NOW() WHERE id=$2`, displayName, nodeID)
	return err
}

// ClearParent removes a node's parent assignment.
func ClearParent(db *sql.DB, nodeID int64) error {
	if err := requireMarkedParent(db, nodeID, nil); err != nil {
		return err
	}
	_, err := db.Exec(`UPDATE nodes SET parent_id=NULL, depth=NULL, updated_at=NOW() WHERE id=$1`, nodeID)
	return err
}

// Reparent moves a node into a new parent (or removes it from a parent).
// When adopting into a lane, it sets the depth based on position; anywhere
// else the node is a flat position (flattenOffLane). When orphaning, it clears
// depth and role properties.
func Reparent(db *sql.DB, nodeID int64, parentID *int64, position int) error {
	if parentID == nil {
		if err := ClearParent(db, nodeID); err != nil {
			return err
		}
		DeleteProperty(db, nodeID, "role")
		return nil
	}
	if err := SetParent(db, nodeID, *parentID); err != nil {
		return err
	}
	if position > 0 {
		if _, err := db.Exec(`UPDATE nodes SET depth=$1 WHERE id=$2`, position, nodeID); err != nil {
			return err
		}
		return flattenOffLane(db, nodeID)
	}
	return nil
}

// ReorderLaneSlots updates depth for all slots in a lane based on
// the provided ordered list of node IDs.
func ReorderLaneSlots(db *sql.DB, laneID int64, orderedNodeIDs []int64) error {
	for i, nid := range orderedNodeIDs {
		depth := i + 1
		if _, err := db.Exec(`UPDATE nodes SET depth=$1 WHERE id=$2`, depth, nid); err != nil {
			return err
		}
	}
	return nil
}
