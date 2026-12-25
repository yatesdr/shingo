package store

import (
	"database/sql"
	"fmt"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// Creating a changeover is service ChangeoverService.Create's: one transaction
// that also sets the process's target style and writes its station and node
// tasks.

// ListProcessChangeovers returns every process_changeover for a
// process, newest first.
func (db *DB) ListProcessChangeovers(processID int64) ([]processes.Changeover, error) {
	return processes.ListChangeovers(db.DB, processID)
}

// ListRecentProcessChangeovers returns the newest `limit` changeovers for a
// process. See processes.ListRecentChangeovers for why the bound exists.
func (db *DB) ListRecentProcessChangeovers(processID int64, limit int) ([]processes.Changeover, error) {
	return processes.ListRecentChangeovers(db.DB, processID, limit)
}

// GetActiveProcessChangeover returns a process's newest changeover that is
// neither completed nor cancelled, or sql.ErrNoRows when none is open
// (processes.GetActiveChangeover).
func (db *DB) GetActiveProcessChangeover(processID int64) (*processes.Changeover, error) {
	return processes.GetActiveChangeover(db.DB, processID)
}

// LatestProcessChangeover returns a process's open changeover, else the last
// one made, or nil when it has none (processes.LatestChangeover).
func (db *DB) LatestProcessChangeover(processID int64) (*processes.Changeover, error) {
	return processes.LatestChangeover(db.DB, processID)
}

// GetProcessChangeoverByID returns one changeover, or nil when the row is gone
// (processes.GetChangeoverByID).
func (db *DB) GetProcessChangeoverByID(id int64) (*processes.Changeover, error) {
	return processes.GetChangeoverByID(db.DB, id)
}

// UpdateProcessChangeoverState changes a changeover's state, leaving
// triggered_by as stored; a row that has ended is not written
// (processes.UpdateChangeoverStateWithTrigger).
// PIN: TestUpdateChangeoverState_AnEndedRowStaysEnded
func (db *DB) UpdateProcessChangeoverState(id int64, state domain.ChangeoverState) error {
	return processes.UpdateChangeoverState(db.DB, id, state)
}

// SetChangeoverVerifyMismatch records (or clears, when liveCATID is empty) the
// post-cutover CATID verification flag on a changeover.
func (db *DB) SetChangeoverVerifyMismatch(changeoverID int64, liveCATID string) error {
	return processes.SetChangeoverVerifyMismatch(db.DB, changeoverID, liveCATID)
}

// SetChangeoverStartCATID records the PLC's confirmed CATID at the start.
func (db *DB) SetChangeoverStartCATID(changeoverID int64, catid string) error {
	return processes.SetChangeoverStartCATID(db.DB, changeoverID, catid)
}

// SetChangeoverEndCATID records the PLC's confirmed CATID at the watch's close.
func (db *DB) SetChangeoverEndCATID(changeoverID int64, catid string) error {
	return processes.SetChangeoverEndCATID(db.DB, changeoverID, catid)
}

// LatestFlaggedChangeover returns the most recent post-cutover-flagged
// changeover for a process, or (nil, nil) when none is flagged.
func (db *DB) LatestFlaggedChangeover(processID int64) (*processes.Changeover, error) {
	return processes.LatestFlaggedChangeover(db.DB, processID)
}

// UpdateProcessChangeoverStateWithTrigger changes the state and records
// the trigger source (domain.Changeover.TriggeredBy) on a
// process_changeover, appending notes when non-empty. Empty triggeredBy
// preserves the existing audit value. A terminal write to an ended row is
// processes.ErrChangeoverEnded.
func (db *DB) UpdateProcessChangeoverStateWithTrigger(id int64, state domain.ChangeoverState, triggeredBy, notes string) error {
	return processes.UpdateChangeoverStateWithTrigger(db.DB, id, state, triggeredBy, notes)
}

// InsertCompletedChangeover records a style switch that ran no changeover
// (processes.InsertCompletedChangeover).
func (db *DB) InsertCompletedChangeover(processID int64, fromStyleID *int64, toStyleID int64, calledBy, triggeredBy, notes string) (int64, error) {
	return processes.InsertCompletedChangeover(db.DB, processID, fromStyleID, toStyleID, calledBy, triggeredBy, notes)
}

// ListChangeoverNodeTasks returns every changeover_node_task for a
// changeover.
func (db *DB) ListChangeoverNodeTasks(changeoverID int64) ([]processes.NodeTask, error) {
	return processes.ListChangeoverNodeTasks(db.DB, changeoverID)
}

// ListChangeoverNodeTasksByStation filters node tasks to those whose
// process node belongs to the given operator_station.
func (db *DB) ListChangeoverNodeTasksByStation(changeoverID, stationID int64) ([]processes.NodeTask, error) {
	return processes.ListChangeoverNodeTasksByStation(db.DB, changeoverID, stationID)
}

// GetChangeoverNodeTaskByNode returns the node task for one
// (changeover, node) pair.
func (db *DB) GetChangeoverNodeTaskByNode(changeoverID, processNodeID int64) (*processes.NodeTask, error) {
	return processes.GetChangeoverNodeTaskByNode(db.DB, changeoverID, processNodeID)
}

// FindChangeoverNodeTaskByOrderID returns the node task that references
// orderID and its parent changeover's state. Direct order-ID match
// without changeover-state filtering — see processes.FindChangeoverNodeTaskByOrderID.
func (db *DB) FindChangeoverNodeTaskByOrderID(orderID int64) (*processes.NodeTask, domain.ChangeoverState, error) {
	return processes.FindChangeoverNodeTaskByOrderID(db.DB, orderID)
}

// GetChangeoverNodeTaskByEvacOrderID returns the node task that
// references orderID via OldMaterialReleaseOrderID (the evac leg).
// See processes.GetChangeoverNodeTaskByEvacOrderID.
func (db *DB) GetChangeoverNodeTaskByEvacOrderID(orderID int64) (*processes.NodeTask, error) {
	return processes.GetChangeoverNodeTaskByEvacOrderID(db.DB, orderID)
}

// UpdateChangeoverNodeTaskState writes the state on a node task, guarded by
// the transition table (processes.UpdateChangeoverNodeTaskState).
func (db *DB) UpdateChangeoverNodeTaskState(id int64, state domain.NodeTaskState) error {
	return processes.UpdateChangeoverNodeTaskState(db.DB, id, state)
}

// MarkChangeoverCancellingIn marks the active changeover id cancelling inside
// tx (processes.MarkChangeoverCancellingIn).
func MarkChangeoverCancellingIn(tx *sql.Tx, id int64) (bool, error) {
	return processes.MarkChangeoverCancellingIn(tx, id)
}

// ReopenCancellingChangeover puts a cancelling changeover back to active
// (processes.ReopenCancellingChangeover).
func (db *DB) ReopenCancellingChangeover(id int64) (bool, error) {
	return processes.ReopenCancellingChangeover(db.DB, id)
}

// MarkStartRefused begins the taking back of a START Core refused
// (processes.MarkStartRefused).
func (db *DB) MarkStartRefused(id int64, why string) (bool, error) {
	return processes.MarkStartRefused(db.DB, id, why)
}

// ClaimWaitingNodeTask moves a waiting node task to to, swap_required or
// unchanged, for the one caller that plans it, while its changeover is active
// (processes.ClaimWaitingNodeTask).
func (db *DB) ClaimWaitingNodeTask(id int64, to domain.NodeTaskState) (bool, error) {
	return processes.ClaimWaitingNodeTask(db.DB, id, to)
}

// PutBackReleasedNodeTask writes was on a node task still at released by
// orderID's release. See processes.PutBackReleasedNodeTask.
func (db *DB) PutBackReleasedNodeTask(id, orderID int64, was domain.NodeTaskState) error {
	return processes.PutBackReleasedNodeTask(db.DB, id, orderID, was)
}

// SetChangeoverNodeTaskSkipNote writes the operator-facing skip message
// on a node task. Pass "" to clear.
func (db *DB) SetChangeoverNodeTaskSkipNote(id int64, note string) error {
	return processes.SetChangeoverNodeTaskSkipNote(db.DB, id, note)
}

// LinkChangeoverNodeOrders associates the next/old material order ids
// with a node task.
func (db *DB) LinkChangeoverNodeOrders(id int64, nextOrderID, oldOrderID *int64) error {
	return processes.LinkChangeoverNodeOrders(db.DB, id, nextOrderID, oldOrderID)
}

// ListChangeoverParticipants returns the participant set for a changeover,
// derived from its tasks when it predates the participant table
// (processes.ListChangeoverParticipants).
func (db *DB) ListChangeoverParticipants(changeoverID int64) ([]domain.Participant, error) {
	return processes.ListChangeoverParticipants(db.DB, changeoverID)
}

// IsChangeoverParticipant reports whether a core node takes part in the
// process's open changeover, and its role (processes.IsChangeoverParticipant).
func (db *DB) IsChangeoverParticipant(processID int64, coreNodeName string) (bool, string, error) {
	return processes.IsChangeoverParticipant(db.DB, processID, coreNodeName)
}

// ListParticipantsWithStation resolves each participant's release station.
func (db *DB) ListParticipantsWithStation(changeoverID int64) ([]processes.ParticipantWithStation, error) {
	return processes.ListParticipantsWithStation(db.DB, changeoverID)
}

// SetChangeoverOriginID stamps the demand episode a changeover opened.
func (db *DB) SetChangeoverOriginID(changeoverID int64, originID string) error {
	_, err := db.Exec(`UPDATE process_changeovers SET origin_id=? WHERE id=?`, originID, changeoverID)
	if err != nil {
		return fmt.Errorf("set changeover origin co=%d: %w", changeoverID, err)
	}
	return nil
}

// GetChangeoverOriginID reads a changeover's episode id, empty when unset.
func (db *DB) GetChangeoverOriginID(changeoverID int64) (string, error) {
	var originID string
	if err := db.QueryRow(`SELECT origin_id FROM process_changeovers WHERE id=?`, changeoverID).
		Scan(&originID); err != nil {
		return "", err
	}
	return originID, nil
}
