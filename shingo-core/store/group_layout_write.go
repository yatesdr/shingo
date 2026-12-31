package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"shingo/protocol"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// group_layout_write.go — the one write of a group's layout: which nodes stand
// in it, its lanes and their slot order, its waiting spots, and a one-lane
// group's one bin type. Its caller is to be the group pop-up's layout door,
// whose own refusals (bound orders, where a waiting spot may stand) run as its
// LayoutCheck inside the same transaction.

// ErrLayoutChanged refuses a write whose Was is not the stored version: the
// layout changed since the page read it.
// PIN: TestWriteGroupLayout_AConcurrentEditIsRefused
var ErrLayoutChanged = errors.New("changed since you opened it")

// ErrLayoutInvalid is wrapped by every LayoutInvalidError.
var ErrLayoutInvalid = errors.New("the layout cannot be written")

// LayoutInvalidError refuses a layout body that names what cannot be: an id
// listed twice, unknown, synthetic, the group or a group above it; a lane id
// that is not one of the group's lanes; a lane name another node holds; a bin
// type for a group that is not one lane.
type LayoutInvalidError struct{ Reason string }

func (e *LayoutInvalidError) Error() string { return e.Reason }
func (e *LayoutInvalidError) Unwrap() error { return ErrLayoutInvalid }

// ErrWaitPointTaken is wrapped by WaitPointTakenError.
var ErrWaitPointTaken = errors.New("a waiting spot belongs to another group")

// WaitPointTakenError names each spot another group lists, with that group
// (nodes.WaitPointsTaken's words).
type WaitPointTakenError struct{ Conflicts []string }

func (e *WaitPointTakenError) Error() string { return strings.Join(e.Conflicts, "; ") }
func (e *WaitPointTakenError) Unwrap() error { return ErrWaitPointTaken }

// GroupLayoutWrite is a group's whole layout after the write.
type GroupLayoutWrite struct {
	GroupID int64
	// Was is GroupLayoutVersion as the page read it.
	Was string
	// Direct is the physical nodes standing directly in the group, each a flat
	// position at depth 1. Any order.
	Direct []int64
	// Lanes is every lane the group keeps or makes. A LANE of the group not
	// listed is removed.
	Lanes []LayoutLane
	// WaitPoints is the group's whole waiting-spot list after the write;
	// blanks are dropped and none deletes the key.
	WaitPoints []string
	// BinTypeID, for a group whose only storage is one lane, is its one bin
	// type: the group's rows become that type, its bin_type_mode "specific".
	// nil leaves the group's types as they are. Refused for any other shape.
	BinTypeID *int64
}

// LayoutLane is one lane of a GroupLayoutWrite.
type LayoutLane struct {
	// ID is the lane's node id; 0 makes a lane (zone and enabled as AddLane).
	ID int64
	// Name is the lane's name; a changed name renames it.
	Name string
	// Slots is the lane's physical slots front to back: Slots[i] takes depth
	// i+1. The LANE node's own depth is never written.
	Slots []int64
}

// LayoutChange is what a WriteGroupLayout did: handed to the caller's check
// before commit, and returned after it.
type LayoutChange struct {
	GroupID int64
	// Moved is every node whose parent or depth the write changed, the
	// unparented included.
	Moved []int64
	// Adopted is the nodes whose parent changed to one in the group (a lane or
	// the group): their station and payload rows are cleared, as a reparent
	// clears them, so they inherit.
	Adopted []int64
	// Unparented is the group's nodes the body does not list: no parent, no
	// depth (as ClearParent).
	Unparented []int64
	// FromGroups is the other groups a listed node was taken out of; their
	// lanes that lost a slot are renumbered 1..n.
	FromGroups []int64
	// LanesMade is the new LANE ids, in the order of Lanes' ID-0 entries.
	LanesMade []int64
	// LanesRemoved is the group's LANE ids the body does not list, deleted.
	LanesRemoved []int64
}

// LayoutCheck is the caller's refusal, run inside the write's transaction
// after every row is written and the store's own refusals have passed, before
// commit. An error rolls the write back and is returned as it is.
type LayoutCheck func(tx *sql.Tx, c *LayoutChange) error

// GroupLayoutVersion is a group's layout version: a token over its children
// (id, depth, type, and a LANE's name), its lanes' children (id, depth) and
// its group_wait_points value. Equal state, equal token.
// PIN: TestGroupLayoutVersion_MovesWithTheLayoutOnly
func (db *DB) GroupLayoutVersion(groupID int64) (string, error) {
	return groupLayoutVersion(db.DB, groupID)
}

// GroupLayoutVersionTx is GroupLayoutVersion inside a caller's transaction.
func GroupLayoutVersionTx(tx *sql.Tx, groupID int64) (string, error) {
	return groupLayoutVersion(tx, groupID)
}

type layoutQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func groupLayoutVersion(q layoutQuerier, groupID int64) (string, error) {
	rows, err := q.Query(`
		SELECT n.id, n.parent_id, COALESCE(n.depth, 0), COALESCE(nt.code, ''),
		       CASE WHEN nt.code = 'LANE' THEN n.name ELSE '' END
		  FROM nodes n LEFT JOIN node_types nt ON nt.id = n.node_type_id
		 WHERE n.parent_id = $1
		    OR n.parent_id IN (SELECT l.id FROM nodes l JOIN node_types lt ON lt.id = l.node_type_id
		                        WHERE l.parent_id = $1 AND lt.code = 'LANE')
		 ORDER BY n.id`, groupID)
	if err != nil {
		return "", fmt.Errorf("layout version of group %d: %w", groupID, err)
	}
	defer rows.Close()
	h := sha256.New()
	fmt.Fprintf(h, "group %d\n", groupID)
	for rows.Next() {
		var (
			id, parent, depth int64
			code, laneName    string
		)
		if err := rows.Scan(&id, &parent, &depth, &code, &laneName); err != nil {
			return "", fmt.Errorf("layout version of group %d: %w", groupID, err)
		}
		fmt.Fprintf(h, "%d %d %d %s %q\n", id, parent, depth, code, laneName)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("layout version of group %d: %w", groupID, err)
	}
	points, err := nodes.GetPropertyOrError(q, groupID, nodes.PropGroupWaitPoints)
	if err != nil {
		return "", fmt.Errorf("layout version of group %d: %w", groupID, err)
	}
	fmt.Fprintf(h, "wait %q\n", strings.Join(nodes.ParseWaitPoints(points), ","))
	return hex.EncodeToString(h.Sum(nil)[:12]), nil
}

// layoutNode is a node the write reads: its row as stored.
type layoutNode struct {
	id        int64
	name      string
	synthetic bool
	typeCode  string
	parent    sql.NullInt64
	depth     sql.NullInt64
}

// layoutPlace is where the write puts a node.
type layoutPlace struct {
	parent *int64
	depth  *int
}

// WriteGroupLayout writes a group's whole layout in one transaction, or
// nothing. Locks: every lane it may change (reservations.LockLanesTx), then the
// group's row (FOR NO KEY UPDATE, as SaveKanban), then each group a listed node
// leaves, in id order. It writes the lanes, each listed node's parent and depth
// (a lane's slots 1..n front to back, a direct node 1), the unlisted nodes
// loose, the left groups' lanes renumbered, the waiting spots and the bin type;
// asks its own refusals (a lane's waiting spot, a spot another group lists,
// OneLaneOneTypeTx, the lane depth rule) and then check; and commits. It checks
// no order: an order bound to a moved slot is the caller's refusal.
// PIN: TestWriteGroupLayout_TheWholeLayoutInOneTransaction
func (db *DB) WriteGroupLayout(w GroupLayoutWrite, check LayoutCheck) (*LayoutChange, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("write group %d layout: begin: %w", w.GroupID, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	c, err := writeGroupLayout(tx, w)
	if err != nil {
		_ = tx.Rollback() // before layoutError reads, on its own connection
		return nil, db.layoutError(w.GroupID, err)
	}
	if check != nil {
		if err := check(tx, c); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, db.layoutError(w.GroupID, err)
	}
	return c, nil
}

// layoutError gives a database refusal its typed error: the lane depth rule
// (nodes.LaneDepthTaken), or a kept row under a removed lane (nodes.KeptBy).
func (db *DB) layoutError(groupID int64, err error) error {
	if taken := nodes.LaneDepthTaken(err); errors.Is(taken, nodes.ErrLaneDepthTaken) {
		return fmt.Errorf("write group %d layout: %w", groupID, taken)
	}
	if kept, ok := errors.AsType[*removedLaneKept](err); ok {
		return fmt.Errorf("write group %d layout: %w", groupID, nodes.KeptBy(db.DB, kept.err, kept.lane))
	}
	return err
}

// removedLaneKept carries a lane delete's foreign-key refusal out of the
// transaction, where its kept rows can be named.
type removedLaneKept struct {
	lane int64
	err  error
}

func (e *removedLaneKept) Error() string { return e.err.Error() }
func (e *removedLaneKept) Unwrap() error { return e.err }

func writeGroupLayout(tx *sql.Tx, w GroupLayoutWrite) (*LayoutChange, error) {
	// THE LANES' ADVISORY LOCKS COME FIRST, before any row lock: the order the
	// hand, mouth admission and the compound writers keep (LockLanesTx).
	locked, err := lockLayoutLanes(tx, w)
	if err != nil {
		return nil, err
	}
	group, err := lockLayoutGroup(tx, w.GroupID)
	if err != nil {
		return nil, err
	}
	was, err := groupLayoutVersion(tx, w.GroupID)
	if err != nil {
		return nil, err
	}
	if was != w.Was {
		return nil, ErrLayoutChanged
	}
	listed, err := checkLayoutBody(tx, group, w)
	if err != nil {
		return nil, err
	}
	stored, lanes, err := readGroupMembers(tx, w.GroupID)
	if err != nil {
		return nil, err
	}
	c := &LayoutChange{GroupID: w.GroupID}
	donorLanes, err := lockDonorGroups(tx, w.GroupID, listed, c)
	if err != nil {
		return nil, err
	}
	// A lane made, moved or given a listed node between the locks and the
	// row reads is a layout that changed.
	for _, id := range append(slices.Collect(maps.Keys(lanes)), donorLanes...) {
		if !locked[id] {
			return nil, ErrLayoutChanged
		}
	}
	if err := makeAndRenameLanes(tx, group, w.Lanes, lanes, c); err != nil {
		return nil, err
	}
	places := layoutPlaces(w, c.LanesMade)
	for id := range stored {
		if _, kept := places[id]; !kept {
			places[id] = layoutPlace{}
			c.Unparented = append(c.Unparented, id)
		}
	}
	if err := writeLayoutPlaces(tx, places, stored, listed, c); err != nil {
		return nil, err
	}
	if err := removeUnlistedLanes(tx, w.Lanes, lanes, c); err != nil {
		return nil, err
	}
	for _, lane := range donorLanes {
		if err := nodes.RenumberLaneTx(tx, lane); err != nil {
			return nil, err
		}
	}
	if err := writeLayoutWaitPoints(tx, w.GroupID, w.WaitPoints, len(w.Lanes) > 0); err != nil {
		return nil, err
	}
	if err := writeLayoutBinType(tx, w); err != nil {
		return nil, err
	}
	if err := OneLaneOneTypeTx(tx, w.GroupID); err != nil {
		return nil, err
	}
	// The lane depth rule now, not at commit: the caller's check reads a
	// layout that holds it.
	if _, err := tx.Exec(`SET CONSTRAINTS nodes_lane_depth_unique IMMEDIATE`); err != nil {
		return nil, err
	}
	sortChange(c)
	return c, nil
}

// lockLayoutLanes takes the advisory lock (reservations.LockLanesTx) of every
// lane the write may change: the group's lanes, the lanes the body names, and
// the lanes a listed node stands in now. It reads with no row lock; the write
// checks the set again under its row locks.
// PIN: TestWriteGroupLayout_TakesTheLanesLocks
func lockLayoutLanes(tx *sql.Tx, w GroupLayoutWrite) (map[int64]bool, error) {
	ids := slices.Clone(w.Direct)
	for _, l := range w.Lanes {
		ids = append(ids, l.Slots...)
		if l.ID != 0 {
			ids = append(ids, l.ID)
		}
	}
	listed, err := readLayoutNodes(tx, ids)
	if err != nil {
		return nil, err
	}
	var parents, lanes []int64
	for _, n := range listed {
		if n.typeCode == protocol.NodeClassLANE {
			lanes = append(lanes, n.id)
		}
		if n.parent.Valid {
			parents = append(parents, n.parent.Int64)
		}
	}
	ps, err := readLayoutNodes(tx, parents)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		if p.typeCode == protocol.NodeClassLANE {
			lanes = append(lanes, p.id)
		}
	}
	rows, err := tx.Query(`SELECT l.id FROM nodes l JOIN node_types lt ON lt.id = l.node_type_id
		WHERE l.parent_id = $1 AND lt.code = 'LANE'`, w.GroupID)
	if err != nil {
		return nil, fmt.Errorf("read group %d lanes: %w", w.GroupID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read group %d lanes: %w", w.GroupID, err)
		}
		lanes = append(lanes, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read group %d lanes: %w", w.GroupID, err)
	}
	if err := reservations.LockLanesTx(tx, lanes...); err != nil {
		return nil, err
	}
	locked := make(map[int64]bool, len(lanes))
	for _, id := range lanes {
		locked[id] = true
	}
	return locked, nil
}

// lockLayoutGroup locks the group's row and reads it; a node that is not a
// group is refused.
func lockLayoutGroup(tx *sql.Tx, groupID int64) (layoutNode, error) {
	var g layoutNode
	var locked int64
	err := tx.QueryRow(`SELECT id FROM nodes WHERE id = $1 FOR NO KEY UPDATE`, groupID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return g, &LayoutInvalidError{Reason: fmt.Sprintf("node %d is not there", groupID)}
	}
	if err != nil {
		return g, fmt.Errorf("lock group %d: %w", groupID, err)
	}
	n, err := nodes.Get(tx, groupID)
	if err != nil {
		return g, fmt.Errorf("read group %d: %w", groupID, err)
	}
	g = layoutNode{id: n.ID, name: n.Name, synthetic: n.IsSynthetic, typeCode: n.NodeTypeCode}
	if n.ParentID != nil {
		g.parent = sql.NullInt64{Int64: *n.ParentID, Valid: true}
	}
	if n.Depth != nil {
		g.depth = sql.NullInt64{Int64: int64(*n.Depth), Valid: true}
	}
	if g.typeCode != protocol.NodeClassNGRP {
		return g, &LayoutInvalidError{Reason: fmt.Sprintf("%s is not a group", g.name)}
	}
	return g, nil
}

// checkLayoutBody refuses a body naming what cannot be, and returns the
// listed physical nodes as stored.
func checkLayoutBody(tx *sql.Tx, group layoutNode, w GroupLayoutWrite) (map[int64]layoutNode, error) {
	var ids []int64
	ids = append(ids, w.Direct...)
	laneIDs := map[int64]bool{}
	for _, l := range w.Lanes {
		if nodes.NameIsBlank(l.Name) {
			return nil, fmt.Errorf("lane: %w", nodes.ErrNameBlank)
		}
		if l.ID != 0 {
			if laneIDs[l.ID] {
				return nil, &LayoutInvalidError{Reason: fmt.Sprintf("lane %d is listed twice", l.ID)}
			}
			laneIDs[l.ID] = true
		}
		ids = append(ids, l.Slots...)
	}
	listed, err := readLayoutNodes(tx, ids)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	for _, id := range ids {
		n, ok := listed[id]
		switch {
		case seen[id]:
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("%s is listed twice", layoutName(n, id))}
		case !ok:
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("node %d is not there", id)}
		case n.synthetic || id == group.id:
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("%s is a group or a lane, not a slot", n.name)}
		}
		seen[id] = true
	}
	above, err := groupAncestors(tx, group.id)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if above[id] {
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("%s holds %s: it cannot stand in it", listed[id].name, group.name)}
		}
	}
	if len(laneIDs) > 0 {
		lanes, err := readLayoutNodes(tx, slices.Collect(maps.Keys(laneIDs)))
		if err != nil {
			return nil, err
		}
		for id := range laneIDs {
			l, ok := lanes[id]
			if !ok || l.typeCode != protocol.NodeClassLANE || !l.parent.Valid || l.parent.Int64 != group.id {
				return nil, &LayoutInvalidError{Reason: fmt.Sprintf("node %d is not a lane of %s", id, group.name)}
			}
		}
	}
	names := map[string]bool{}
	for _, l := range w.Lanes {
		name := strings.TrimSpace(l.Name)
		if names[name] {
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("two lanes are named %s", name)}
		}
		names[name] = true
		var holder int64
		err := tx.QueryRow(`SELECT id FROM nodes WHERE name = $1`, strings.TrimSpace(l.Name)).Scan(&holder)
		if err == nil && holder != l.ID {
			return nil, &LayoutInvalidError{Reason: fmt.Sprintf("a node named %s is there already", strings.TrimSpace(l.Name))}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read lane name %q: %w", l.Name, err)
		}
	}
	if w.BinTypeID != nil && (len(w.Lanes) != 1 || len(w.Direct) > 0) {
		return nil, &LayoutInvalidError{Reason: "a bin type is set here only for a group that is one lane"}
	}
	return listed, nil
}

func layoutName(n layoutNode, id int64) string {
	if n.name != "" {
		return n.name
	}
	return fmt.Sprintf("node %d", id)
}

// readLayoutNodes reads the named nodes' rows.
func readLayoutNodes(q layoutQuerier, ids []int64) (map[int64]layoutNode, error) {
	out := make(map[int64]layoutNode, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	rows, err := q.Query(`SELECT n.id, n.name, n.is_synthetic, COALESCE(nt.code, ''), n.parent_id, n.depth
		FROM nodes n LEFT JOIN node_types nt ON nt.id = n.node_type_id
		WHERE n.id IN (`+strings.Join(ph, ", ")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("read layout nodes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n layoutNode
		if err := rows.Scan(&n.id, &n.name, &n.synthetic, &n.typeCode, &n.parent, &n.depth); err != nil {
			return nil, fmt.Errorf("read layout nodes: %w", err)
		}
		out[n.id] = n
	}
	return out, rows.Err()
}

// groupAncestors is every node above the group.
func groupAncestors(q layoutQuerier, groupID int64) (map[int64]bool, error) {
	rows, err := q.Query(`WITH RECURSIVE up(id, parent_id, hops) AS (
			SELECT id, parent_id, 0 FROM nodes WHERE id = $1
			UNION ALL
			SELECT n.id, n.parent_id, up.hops + 1 FROM nodes n JOIN up ON n.id = up.parent_id WHERE up.hops < $2
		) SELECT id FROM up WHERE id <> $1`, groupID, nodes.MaxNodeDepth)
	if err != nil {
		return nil, fmt.Errorf("read the nodes above group %d: %w", groupID, err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// readGroupMembers reads the group's physical nodes (direct, and its lanes'
// slots) and its LANE ids.
func readGroupMembers(tx *sql.Tx, groupID int64) (map[int64]layoutNode, map[int64]layoutNode, error) {
	rows, err := tx.Query(`SELECT n.id, n.name, n.is_synthetic, COALESCE(nt.code, ''), n.parent_id, n.depth
		FROM nodes n LEFT JOIN node_types nt ON nt.id = n.node_type_id
		WHERE n.parent_id = $1
		   OR n.parent_id IN (SELECT l.id FROM nodes l JOIN node_types lt ON lt.id = l.node_type_id
		                       WHERE l.parent_id = $1 AND lt.code = 'LANE')`, groupID)
	if err != nil {
		return nil, nil, fmt.Errorf("read group %d: %w", groupID, err)
	}
	defer rows.Close()
	physical, lanes := map[int64]layoutNode{}, map[int64]layoutNode{}
	for rows.Next() {
		var n layoutNode
		if err := rows.Scan(&n.id, &n.name, &n.synthetic, &n.typeCode, &n.parent, &n.depth); err != nil {
			return nil, nil, fmt.Errorf("read group %d: %w", groupID, err)
		}
		switch {
		case n.typeCode == protocol.NodeClassLANE && n.parent.Int64 == groupID:
			lanes[n.id] = n
		case !n.synthetic:
			physical[n.id] = n
		}
	}
	return physical, lanes, rows.Err()
}

// lockDonorGroups locks, in id order, every other group a listed node stands
// in (directly, or in one of its lanes), and returns those lanes the write
// takes a slot from.
func lockDonorGroups(tx *sql.Tx, groupID int64, listed map[int64]layoutNode, c *LayoutChange) ([]int64, error) {
	ids, donorLanes, err := donorGroups(tx, groupID, listed)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		var locked int64
		if err := tx.QueryRow(`SELECT id FROM nodes WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&locked); err != nil {
			return nil, fmt.Errorf("lock group %d: %w", id, err)
		}
	}
	c.FromGroups = ids
	return donorLanes, nil
}

// donorGroups is every other group a listed node stands in, directly or in one
// of its lanes, and those lanes, each in id order.
func donorGroups(q layoutQuerier, groupID int64, listed map[int64]layoutNode) (groups, lanes []int64, err error) {
	var parents []int64
	for _, n := range listed {
		if n.parent.Valid {
			parents = append(parents, n.parent.Int64)
		}
	}
	ps, err := readLayoutNodes(q, parents)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range ps {
		switch {
		case p.typeCode == protocol.NodeClassNGRP && p.id != groupID:
			groups = append(groups, p.id)
		case p.typeCode == protocol.NodeClassLANE && p.parent.Valid && p.parent.Int64 != groupID:
			groups = append(groups, p.parent.Int64)
			lanes = append(lanes, p.id)
		}
	}
	slices.Sort(groups)
	slices.Sort(lanes)
	return slices.Compact(groups), slices.Compact(lanes), nil
}

// LayoutDonors is the groups w takes a node out of, as the layout stands
// (LayoutChange.FromGroups, once it is written).
func (db *DB) LayoutDonors(w GroupLayoutWrite) ([]int64, error) {
	ids := slices.Clone(w.Direct)
	for _, l := range w.Lanes {
		ids = append(ids, l.Slots...)
	}
	listed, err := readLayoutNodes(db.DB, ids)
	if err != nil {
		return nil, err
	}
	groups, _, err := donorGroups(db.DB, w.GroupID, listed)
	return groups, err
}

// makeAndRenameLanes makes the ID-0 lanes (recording their ids in
// c.LanesMade, in order) and renames a kept lane whose name changed.
func makeAndRenameLanes(tx *sql.Tx, group layoutNode, want []LayoutLane, stored map[int64]layoutNode, c *LayoutChange) error {
	for _, l := range want {
		name := strings.TrimSpace(l.Name)
		if l.ID == 0 {
			var id int64
			if err := tx.QueryRow(`INSERT INTO nodes (name, is_synthetic, node_type_id, parent_id, zone, enabled)
				VALUES ($1, true, (SELECT id FROM node_types WHERE code = 'LANE'), $2,
				        (SELECT zone FROM nodes WHERE id = $2), true) RETURNING id`, name, group.id).Scan(&id); err != nil {
				return fmt.Errorf("make lane %s: %w", name, err)
			}
			// A new lane's id is known to no other transaction until commit, so
			// its lock, taken after row locks, cannot be waited for out of order.
			if err := reservations.LockLanesTx(tx, id); err != nil {
				return err
			}
			c.LanesMade = append(c.LanesMade, id)
			continue
		}
		if stored[l.ID].name != name {
			if _, err := tx.Exec(`UPDATE nodes SET name = $1, updated_at = NOW() WHERE id = $2`, name, l.ID); err != nil {
				return fmt.Errorf("rename lane %d: %w", l.ID, err)
			}
		}
	}
	return nil
}

// layoutPlaces is where the body puts each listed node.
func layoutPlaces(w GroupLayoutWrite, made []int64) map[int64]layoutPlace {
	places := map[int64]layoutPlace{}
	one := 1
	group := w.GroupID
	for _, id := range w.Direct {
		places[id] = layoutPlace{parent: &group, depth: &one}
	}
	next := 0
	for _, l := range w.Lanes {
		lane := l.ID
		if lane == 0 {
			lane = made[next]
			next++
		}
		for i, id := range l.Slots {
			d := i + 1
			places[id] = layoutPlace{parent: &lane, depth: &d}
		}
	}
	return places
}

// writeLayoutPlaces writes each node's parent and depth in one statement,
// noting what moved, and clears an adopted node's station and payload rows.
func writeLayoutPlaces(tx *sql.Tx, places map[int64]layoutPlace, stored, listed map[int64]layoutNode, c *LayoutChange) error {
	ids := slices.Sorted(maps.Keys(places))
	values := make([]string, 0, len(ids))
	args := make([]any, 0, 3*len(ids))
	for _, id := range ids {
		p := places[id]
		was, ok := listed[id]
		if !ok {
			was = stored[id]
		}
		if sameInt64(was.parent, p.parent) && sameInt(was.depth, p.depth) {
			continue
		}
		c.Moved = append(c.Moved, id)
		if p.parent != nil && !sameInt64(was.parent, p.parent) {
			c.Adopted = append(c.Adopted, id)
		}
		values = append(values, fmt.Sprintf("($%d::bigint, $%d::bigint, $%d::int)", len(args)+1, len(args)+2, len(args)+3))
		args = append(args, id, nullableInt64(p.parent), nullableInt(p.depth))
	}
	if len(values) == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE nodes n SET parent_id = v.parent, depth = v.depth, updated_at = NOW()
		FROM (VALUES `+strings.Join(values, ", ")+`) AS v(id, parent, depth)
		WHERE n.id = v.id`, args...); err != nil {
		return fmt.Errorf("write the layout's places: %w", err)
	}
	if len(c.Adopted) == 0 {
		return nil
	}
	ph := make([]string, len(c.Adopted))
	adopted := make([]any, len(c.Adopted))
	for i, id := range c.Adopted {
		ph[i] = fmt.Sprintf("$%d", i+1)
		adopted[i] = id
	}
	in := strings.Join(ph, ", ")
	if _, err := tx.Exec(`DELETE FROM node_stations WHERE node_id IN (`+in+`)`, adopted...); err != nil {
		return fmt.Errorf("clear adopted nodes' stations: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM node_payloads WHERE node_id IN (`+in+`)`, adopted...); err != nil {
		return fmt.Errorf("clear adopted nodes' payloads: %w", err)
	}
	return nil
}

func sameInt64(stored sql.NullInt64, want *int64) bool {
	if want == nil {
		return !stored.Valid
	}
	return stored.Valid && stored.Int64 == *want
}

func sameInt(stored sql.NullInt64, want *int) bool {
	if want == nil {
		return !stored.Valid
	}
	return stored.Valid && int(stored.Int64) == *want
}

func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// removeUnlistedLanes deletes the group's LANEs the body does not list; their
// slots were placed or unparented above. A row Core keeps that names the lane
// refuses the delete (nodes.NodeKeptError, named after rollback).
func removeUnlistedLanes(tx *sql.Tx, want []LayoutLane, stored map[int64]layoutNode, c *LayoutChange) error {
	kept := map[int64]bool{}
	for _, l := range want {
		kept[l.ID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(stored)) {
		if kept[id] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM nodes WHERE id = $1`, id); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23503" {
				return &removedLaneKept{lane: id, err: err}
			}
			return fmt.Errorf("remove lane %d: %w", id, err)
		}
		c.LanesRemoved = append(c.LanesRemoved, id)
	}
	return nil
}

// writeLayoutWaitPoints writes the group's waiting spots, refusing a spot
// another group lists, and no spot while the group has lanes.
func writeLayoutWaitPoints(tx *sql.Tx, groupID int64, points []string, hasLanes bool) error {
	clean := nodes.ParseWaitPoints(strings.Join(points, ","))
	if hasLanes && len(clean) == 0 {
		return nodes.ErrLaneUnmarked
	}
	conflicts, err := nodes.WaitPointsTaken(tx, groupID, clean)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return &WaitPointTakenError{Conflicts: conflicts}
	}
	if len(clean) == 0 {
		_, err := tx.Exec(`DELETE FROM node_properties WHERE node_id = $1 AND key = $2`, groupID, nodes.PropGroupWaitPoints)
		return err
	}
	_, err = tx.Exec(`INSERT INTO node_properties (node_id, key, value) VALUES ($1, $2, $3)
		ON CONFLICT (node_id, key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()
		WHERE node_properties.value IS DISTINCT FROM EXCLUDED.value`,
		groupID, nodes.PropGroupWaitPoints, strings.Join(clean, ","))
	return err
}

// writeLayoutBinType makes a one-lane group's types its one type.
func writeLayoutBinType(tx *sql.Tx, w GroupLayoutWrite) error {
	if w.BinTypeID == nil {
		return nil
	}
	for _, q := range []struct {
		q    string
		args []any
	}{
		{`DELETE FROM node_bin_types WHERE node_id = $1 AND bin_type_id <> $2`, []any{w.GroupID, *w.BinTypeID}},
		{`INSERT INTO node_bin_types (node_id, bin_type_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, []any{w.GroupID, *w.BinTypeID}},
		{`INSERT INTO node_properties (node_id, key, value) VALUES ($1, 'bin_type_mode', 'specific')
			ON CONFLICT (node_id, key) DO UPDATE SET value = 'specific', updated_at = NOW()
			WHERE node_properties.value <> 'specific'`, []any{w.GroupID}},
	} {
		if _, err := tx.Exec(q.q, q.args...); err != nil {
			return fmt.Errorf("write group %d bin type: %w", w.GroupID, err)
		}
	}
	return nil
}

func sortChange(c *LayoutChange) {
	for _, s := range [][]int64{c.Moved, c.Adopted, c.Unparented} {
		slices.Sort(s)
	}
}
