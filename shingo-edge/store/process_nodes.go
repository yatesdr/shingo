package store

import "shingoedge/store/processes"

// ListProcessNodes returns every live process_nodes row, retired ones
// skipped and derived seats included (processes.ListNodes).
func (db *DB) ListProcessNodes() ([]processes.Node, error) {
	return processes.ListNodes(db.DB)
}

// ListProcessNodesByProcess returns one process's live process_nodes rows,
// derived seats included.
func (db *DB) ListProcessNodesByProcess(processID int64) ([]processes.Node, error) {
	return processes.ListNodesByProcess(db.DB, processID)
}

// ListProcessPositions returns every live position, the derived seats left
// out (processes.ListPositions).
func (db *DB) ListProcessPositions() ([]processes.Node, error) {
	return processes.ListPositions(db.DB)
}

// ListProcessPositionsByProcess returns one process's live positions, the
// derived seats left out (processes.ListPositionsByProcess).
func (db *DB) ListProcessPositionsByProcess(processID int64) ([]processes.Node, error) {
	return processes.ListPositionsByProcess(db.DB, processID)
}

// ListProcessNodesByStation returns one operator_station's live
// process_nodes rows.
func (db *DB) ListProcessNodesByStation(stationID int64) ([]processes.Node, error) {
	return processes.ListNodesByStation(db.DB, stationID)
}

// GetProcessNode returns one process_node row by id, retired or not.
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

// ProcessNodesHoldingBin returns the process_node rows whose seat holds binID,
// open or closed. See processes.NodesHoldingBin.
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

// DeleteProcessNode retires a process_node row and deletes its runtime row and
// lineside piles (processes.DeleteNode). The seam that also closes its demand
// episodes is Engine.RetireNode.
func (db *DB) DeleteProcessNode(id int64) error {
	return processes.DeleteNode(db.DB, id)
}
