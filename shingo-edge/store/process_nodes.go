package store

// Phase 5b delegate file: process_node CRUD now lives in
// store/processes/. This file preserves the *store.DB method surface
// so external callers do not need to change.

import "shingoedge/store/processes"

// ListProcessNodes returns every process_nodes row.
func (db *DB) ListProcessNodes() ([]processes.Node, error) {
	return processes.ListNodes(db.DB)
}

// ListProcessNodesByProcess returns process_nodes rows for one process.
func (db *DB) ListProcessNodesByProcess(processID int64) ([]processes.Node, error) {
	return processes.ListNodesByProcess(db.DB, processID)
}

// ListProcessNodesByStation returns process_nodes rows for one
// operator_station.
func (db *DB) ListProcessNodesByStation(stationID int64) ([]processes.Node, error) {
	return processes.ListNodesByStation(db.DB, stationID)
}

// GetProcessNode returns one process_node row by id.
func (db *DB) GetProcessNode(id int64) (*processes.Node, error) {
	return processes.GetNode(db.DB, id)
}

// GetProcessNodeByCoreNodeName returns one process_node row by its
// core_node_name. See processes.GetNodeByCoreNodeName.
func (db *DB) GetProcessNodeByCoreNodeName(coreNodeName string) (*processes.Node, error) {
	return processes.GetNodeByCoreNodeName(db.DB, coreNodeName)
}

// GetProcessNodeByCoreNodeNameForOrder is GetProcessNodeByCoreNodeName for a
// caller that names the order that brought it. See
// processes.GetNodeByCoreNodeNameForOrder.
func (db *DB) GetProcessNodeByCoreNodeNameForOrder(coreNodeName, orderUUID string) (*processes.Node, error) {
	return processes.GetNodeByCoreNodeNameForOrder(db.DB, coreNodeName, orderUUID)
}

// ProcessNodesHoldingBin returns the process_node rows whose seat holds binID
// as its active bin. See processes.NodesHoldingBin.
func (db *DB) ProcessNodesHoldingBin(binID int64) ([]processes.Node, error) {
	return processes.NodesHoldingBin(db.DB, binID)
}

// CreateProcessNode inserts a process_node row, generating the code
// and sequence number when not supplied.
func (db *DB) CreateProcessNode(in processes.NodeInput) (int64, error) {
	return processes.CreateNode(db.DB, in)
}

// UpdateProcessNode modifies an existing process_node row.
func (db *DB) UpdateProcessNode(id int64, in processes.NodeInput) error {
	return processes.UpdateNode(db.DB, id, in)
}

// MarkProcessNodesLoaderWindow marks the given rows as positions a Core
// loader holds. See processes.MarkLoaderWindows.
func (db *DB) MarkProcessNodesLoaderWindow(ids []int64) error {
	return processes.MarkLoaderWindows(db.DB, ids)
}

// ListCurtainedProcessNodes returns every live node whose curtain interlock
// is on. See processes.ListCurtainedNodes.
func (db *DB) ListCurtainedProcessNodes() ([]processes.Node, error) {
	return processes.ListCurtainedNodes(db.DB)
}

// SetProcessNodeCurtain writes one node's FG light-curtain interlock
// settings. See processes.SetNodeCurtain for the refusals.
func (db *DB) SetProcessNodeCurtain(id int64, enabled bool, plcName, tagName string, safeValue *bool) error {
	return processes.SetNodeCurtain(db.DB, id, enabled, plcName, tagName, safeValue)
}

// DeleteProcessNode RETIRES a process_node row (soft delete). See
// processes.DeleteNode.
func (db *DB) DeleteProcessNode(id int64) error {
	return processes.DeleteNode(db.DB, id)
}
