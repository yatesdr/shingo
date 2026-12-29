package nodes

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// ErrNodeKept refuses deleting a node a row Core keeps still names by its id:
// a foreign key the delete may not break, found by the delete itself
// (Postgres 23503), not guessed beforehand. A *NodeKeptError says which, so a
// delete door answers why rather than a raw failure.
// PIN: TestDeleteNodeGroup_ChildrenAndHistoryAreAnsweredNotA500
var ErrNodeKept = errors.New("rows Core keeps name this node")

// NodeKeptError is ErrNodeKept with the node, the table whose rows name it
// and how many (0 when the table is not one keptRows counts).
type NodeKeptError struct {
	Node  string
	Table string
	Rows  int
}

func (e *NodeKeptError) Error() string {
	var why string
	switch e.Table {
	case "cms_transactions":
		why = fmt.Sprintf("the bin ledger names it in %s (cms_transactions: the history of the bins that passed through it), "+
			"and Core keeps that history", counted(e.Rows, "row"))
	case "bins":
		why = counted(e.Rows, "bin") + " stand at it"
	case "reservations":
		why = counted(e.Rows, "reservation") + " name it"
	case "bin_loader_homes":
		why = "it is a loader's position; take it off the loader first"
	default:
		why = "rows of " + e.Table + " name it"
	}
	return fmt.Sprintf("cannot delete %q: %s. It stays", e.Node, why)
}

func (e *NodeKeptError) Unwrap() error { return ErrNodeKept }

// counted is n things: "1 row", "3 rows".
func counted(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// keptRows is the column each table counted for a NodeKeptError names a node
// by. A table not here is named without a count.
var keptRows = map[string]string{
	"cms_transactions": "node_id",
	"bins":             "node_id",
	"reservations":     "node_id",
	"bin_loader_homes": "position_node_id",
}

// keptBy turns err, a delete of node id refused by a foreign key (23503), into
// a *NodeKeptError naming the node, the table and its rows that name it; any
// other err is returned as it is. It reads after the refused delete has rolled
// back, so a refusal changed nothing.
func keptBy(db *sql.DB, err error, id int64) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		return err
	}
	kept := &NodeKeptError{Table: pgErr.TableName}
	if qerr := db.QueryRow(`SELECT name FROM nodes WHERE id = $1`, id).Scan(&kept.Node); qerr != nil {
		kept.Node = fmt.Sprintf("node %d", id)
	}
	if col, ok := keptRows[kept.Table]; ok {
		_ = db.QueryRow(`SELECT count(*) FROM `+kept.Table+` WHERE `+col+` = $1`, id).Scan(&kept.Rows)
	}
	return fmt.Errorf("%w (%v)", kept, err)
}

// KeptBy is keptBy for a delete refused inside a caller's transaction, asked
// after it rolled back (store.WriteGroupLayout's removed lane).
func KeptBy(db *sql.DB, err error, id int64) error { return keptBy(db, err, id) }

// CreateGroup creates an empty NGRP node with the given name.
// Lanes and direct children are added separately via AddLane and reparenting.
func CreateGroup(db *sql.DB, name string) (int64, error) {
	if NameIsBlank(name) {
		return 0, fmt.Errorf("create node group: %w", ErrNameBlank)
	}
	grpType, err := GetTypeByCode(db, protocol.NodeClassNGRP)
	if err != nil {
		return 0, fmt.Errorf("NGRP node type not found")
	}
	id, err := helpers.InsertID(db, `INSERT INTO nodes (name, is_synthetic, node_type_id, enabled) VALUES ($1, true, $2, true) RETURNING id`,
		name, grpType.ID)
	if err != nil {
		return 0, fmt.Errorf("create node group: %w", err)
	}
	return id, nil
}

// AddLane creates a LANE node as a child of the given node group.
func AddLane(db *sql.DB, groupID int64, name string) (int64, error) {
	if NameIsBlank(name) {
		return 0, fmt.Errorf("create lane: %w", ErrNameBlank)
	}
	grpNode, err := Get(db, groupID)
	if err != nil {
		return 0, fmt.Errorf("node group not found: %w", err)
	}
	lanType, err := GetTypeByCode(db, protocol.NodeClassLANE)
	if err != nil {
		return 0, fmt.Errorf("LANE node type not found")
	}
	if err := requireMarkedGroup(db, &Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &groupID}); err != nil {
		return 0, err
	}
	laneID, err := helpers.InsertID(db, `INSERT INTO nodes (name, is_synthetic, node_type_id, parent_id, zone, enabled) VALUES ($1, true, $2, $3, $4, true) RETURNING id`,
		name, lanType.ID, groupID, grpNode.Zone)
	if err != nil {
		return 0, fmt.Errorf("create lane: %w", err)
	}
	return laneID, nil
}

// DeleteGroup deletes a node group hierarchy, two levels deep. Physical
// (non-synthetic) children and lane slots are unparented, with no depth, and
// returned to the flat grid. Synthetic nodes (the NGRP, LANE
// containers) are deleted. A root a kept row names is refused (keptBy).
func DeleteGroup(db *sql.DB, grpID int64) error {
	type nodeInfo struct {
		id          int64
		isSynthetic bool
	}
	var descendants []nodeInfo
	// A ListChildren error is returned, not read as no children: an empty
	// descendant set unparents and deletes nothing, and the root's delete is
	// then refused by its children's parent key and reported as a kept node
	// rather than as the read that failed.
	// PIN: TestDeleteGroup_ListChildrenError_NoPartialDelete
	children, err := ListChildren(db, grpID)
	if err != nil {
		return fmt.Errorf("list children of group %d: %w", grpID, err)
	}
	for _, child := range children {
		grandchildren, err := ListChildren(db, child.ID)
		if err != nil {
			return fmt.Errorf("list children of node %d: %w", child.ID, err)
		}
		for _, gc := range grandchildren {
			descendants = append(descendants, nodeInfo{gc.ID, gc.IsSynthetic})
		}
		descendants = append(descendants, nodeInfo{child.ID, child.IsSynthetic})
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// exec runs one statement and returns a labelled error on failure so we roll
	// back at the first problem. Postgres already aborts the whole transaction on
	// any statement error (so a partial delete can't commit), but checking each
	// error surfaces *which* statement failed instead of the generic
	// "commit unexpectedly resulted in rollback" the bare Commit would return.
	exec := func(label, query string, args ...any) error {
		if _, err := tx.Exec(query, args...); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	}

	for _, d := range descendants {
		if d.isSynthetic {
			if err := exec("delete synthetic node properties", `DELETE FROM node_properties WHERE node_id=$1`, d.id); err != nil {
				return err
			}
			if err := exec("delete synthetic node stations", `DELETE FROM node_stations WHERE node_id=$1`, d.id); err != nil {
				return err
			}
			if err := exec("delete synthetic node payloads", `DELETE FROM node_payloads WHERE node_id=$1`, d.id); err != nil {
				return err
			}
			if err := exec("delete synthetic node", `DELETE FROM nodes WHERE id=$1`, d.id); err != nil {
				return err
			}
		} else {
			if err := exec("unparent physical node", `UPDATE nodes SET parent_id=NULL, depth=NULL, updated_at=NOW() WHERE id=$1`, d.id); err != nil {
				return err
			}
		}
	}

	if err := exec("delete group properties", `DELETE FROM node_properties WHERE node_id=$1`, grpID); err != nil {
		return err
	}
	if err := exec("delete group stations", `DELETE FROM node_stations WHERE node_id=$1`, grpID); err != nil {
		return err
	}
	if err := exec("delete group payloads", `DELETE FROM node_payloads WHERE node_id=$1`, grpID); err != nil {
		return err
	}
	if err := exec("delete group node", `DELETE FROM nodes WHERE id=$1`, grpID); err != nil {
		_ = tx.Rollback()
		return keptBy(db, err, grpID)
	}

	return tx.Commit()
}
