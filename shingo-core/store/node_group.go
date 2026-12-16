package store

// Delegate file: node_group CRUD (CreateGroup / AddLane /
// DeleteGroup) lives in store/nodes/.

import (
	"shingocore/store/nodes"
)

// CreateNodeGroup creates an empty NGRP node with the given name. Lanes and
// direct children are added separately via AddLane and reparenting.
func (db *DB) CreateNodeGroup(name string) (int64, error) {
	return nodes.CreateGroup(db.DB, name)
}

// AddLane creates a LANE node as a child of the given node group.
func (db *DB) AddLane(groupID int64, name string) (int64, error) {
	return nodes.AddLane(db.DB, groupID, name)
}

// DeleteNodeGroup deletes a node group hierarchy. Physical (non-synthetic)
// child nodes are unparented and returned to the flat grid. Synthetic nodes
// (the NGRP, LANE containers) are deleted.
func (db *DB) DeleteNodeGroup(grpID int64) error {
	return nodes.DeleteGroup(db.DB, grpID)
}
