package service

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// ChangeoverService owns the cross-aggregate changeover orchestration
// (Create — spans processes + changeovers + style_node_claims +
// process_nodes + process_node_runtime_states) plus the changeover
// query surface used by handlers and engine code.
//
// Phase 6.1 introduced Create; Phase 6.2′ added the read methods that
// previously sat as named *engine.Engine passthroughs. State-mutation
// methods on changeover/station-task/node-task rows are still called
// directly from engine business logic via *store.DB and don't go
// through this service — they're internal orchestration plumbing,
// not handler-facing.
type ChangeoverService struct {
	db *store.DB
}

// NewChangeoverService constructs a ChangeoverService wrapping the
// shared *store.DB.
func NewChangeoverService(db *store.DB) *ChangeoverService {
	return &ChangeoverService{db: db}
}

// Create atomically creates a changeover with its station and node
// tasks. Cross-aggregate: also points the owning process at the target
// style (target_style_id — the state the derived words read) and backfills
// process_nodes / process_node_runtime_states for any core nodes that
// didn't have a row yet. Returns the new changeover id.
//
// Phase 6.1 introduced this method as a thin delegate; Phase 6.4a
// moved the transaction body in from the (now-deleted) outer
// store/process_changeovers.go::CreateChangeover.
func (s *ChangeoverService) Create(processID int64, fromStyleID *int64, toStyleID int64, calledBy, notes string,
	stationIDs []int64, nodeTasks []processes.NodeTaskInput, participants []domain.ParticipantInput,
	existingNodes []processes.Node) (int64, error) {

	// Task id / process-node id by core node name, populated as the task loop
	// runs so the participant loop below can resolve owning_task_id and
	// process_node_id without a second query.
	taskIDByNode := map[string]int64{}
	nodeIDByNode := map[string]int64{}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// Set when the loop below auto-creates a position for a claimed node, and
	// read after the commit: see the note at that site.
	mintedNodes := false

	now := clock.Now().UTC().Format("2006-01-02 15:04:05")
	res, err := tx.Exec(`INSERT INTO process_changeovers (process_id, from_style_id, to_style_id, state, called_by, notes, started_at)
		VALUES (?, ?, ?, 'active', ?, ?, ?)`, processID, fromStyleID, toStyleID, calledBy, notes, now)
	if err != nil {
		return 0, err
	}
	changeoverID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE processes SET target_style_id=? WHERE id=?`, toStyleID, processID); err != nil {
		return 0, err
	}

	for _, sid := range stationIDs {
		if _, err := tx.Exec(`INSERT INTO changeover_station_tasks (
			process_changeover_id, operator_station_id, state
		) VALUES (?, ?, 'waiting')`, changeoverID, sid); err != nil {
			return 0, err
		}
	}

	for _, nt := range nodeTasks {
		// Normalize node name to match the canonical write policy at
		// store/processes/processes.go (CreateNode, UpdateNode). Internal write path —
		// silent trim, no warning log (the upstream is our own
		// changeover code; if it ever feeds whitespace, that's a
		// different bug to fix at the source).
		coreNodeName := strings.TrimSpace(nt.CoreNodeName)

		// Find existing process node by core_node_name.
		var processNodeID *int64
		for i := range existingNodes {
			if existingNodes[i].CoreNodeName == coreNodeName {
				id := existingNodes[i].ID
				processNodeID = &id
				break
			}
		}
		if processNodeID == nil {
			// Auto-create process node for this claimed core node.
			res, err := tx.Exec(`INSERT INTO process_nodes (process_id, core_node_name, code, name) VALUES (?, ?, ?, ?)`,
				nt.ProcessID, coreNodeName, coreNodeName, coreNodeName)
			if err != nil {
				return 0, fmt.Errorf("auto-create process node for %s: %w", coreNodeName, err)
			}
			id, _ := res.LastInsertId()
			processNodeID = &id
			// A STARTED CHANGEOVER CAN MINT POSITIONS, which is why the cell
			// picture's version has to move on this door. Recorded and
			// published after the COMMIT below, not here: this row does not
			// exist for any reader until the transaction lands, and a version
			// bumped over a rollback would send every board to fetch a picture
			// that had not changed.
			mintedNodes = true
		}

		res, err := tx.Exec(`INSERT INTO changeover_node_tasks (
			process_changeover_id, process_node_id, from_claim_id, to_claim_id, situation, state
		) VALUES (?, ?, ?, ?, ?, ?)`, changeoverID, *processNodeID, nt.FromClaimID, nt.ToClaimID, nt.Situation, nt.State)
		if err != nil {
			return 0, err
		}
		taskID, _ := res.LastInsertId()
		taskIDByNode[coreNodeName] = taskID
		nodeIDByNode[coreNodeName] = *processNodeID

		if _, err := tx.Exec(`INSERT OR IGNORE INTO process_node_runtime_states (process_node_id) VALUES (?)`, *processNodeID); err != nil {
			return 0, err
		}
	}

	if err := writeParticipants(tx, changeoverID, participants, existingNodes,
		nodeIDByNode, taskIDByNode); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if mintedNodes {
		processes.BumpNodeGeneration()
	}
	return changeoverID, nil
}

// writeParticipants records the nodes this changeover physically touches,
// frozen at plan time.
//
// IN THE CALLER'S TRANSACTION, after the tasks, so owning_task_id can reference
// real ids and so a changeover can never exist with tasks but no participants
// (or the reverse).
//
// process_node_id is looked up, not required: a press-index extension position
// may have no process_nodes row, and it stays representable by name so the
// plan-time assertion can report it instead of it vanishing here.
//
// ITS OWN FUNCTION because Create outgrew funlen's 60 statements when the cell
// picture's generation counter arrived (a node auto-created here changes what
// every board of this process draws, so the write has to publish). This block
// was the one part of Create that reads nothing Create computes after it and
// writes nothing Create reads — it takes its four maps and goes.
func writeParticipants(tx *sql.Tx, changeoverID int64, participants []domain.ParticipantInput,
	existingNodes []processes.Node, nodeIDByNode, taskIDByNode map[string]int64) error {

	for _, pt := range participants {
		coreNodeName := strings.TrimSpace(pt.CoreNodeName)
		if coreNodeName == "" {
			continue
		}
		var processNodeID *int64
		if id, ok := nodeIDByNode[coreNodeName]; ok {
			processNodeID = &id
		} else {
			for i := range existingNodes {
				if existingNodes[i].CoreNodeName == coreNodeName {
					id := existingNodes[i].ID
					processNodeID = &id
					break
				}
			}
		}
		var owningTaskID *int64
		if owner := strings.TrimSpace(pt.OwningTaskCoreNode); owner != "" {
			if id, ok := taskIDByNode[owner]; ok {
				owningTaskID = &id
			}
		} else if id, ok := taskIDByNode[coreNodeName]; ok {
			owningTaskID = &id
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO changeover_participants (
			process_changeover_id, core_node_name, process_node_id, role, owning_task_id
		) VALUES (?, ?, ?, ?, ?)`, changeoverID, coreNodeName, processNodeID, pt.Role, owningTaskID); err != nil {
			return fmt.Errorf("write participant %s: %w", coreNodeName, err)
		}
	}
	return nil
}

// GetActive returns the active (non-completed, non-cancelled)
// changeover for a process, or sql.ErrNoRows when none is open. The
// CUTOVER door's refusal reads that error
// (TestOperatorStations_CompleteProductionCutover_NothingOpenIsRefused).
func (s *ChangeoverService) GetActive(processID int64) (*processes.Changeover, error) {
	return s.db.GetActiveProcessChangeover(processID)
}

// Get returns one changeover by id, ended or not, or nil when the row is
// gone: the CUTOVER door reads how the changeover it read open ended.
func (s *ChangeoverService) Get(changeoverID int64) (*processes.Changeover, error) {
	return s.db.GetProcessChangeoverByID(changeoverID)
}

// List returns every process_changeover for a process, newest first.
func (s *ChangeoverService) List(processID int64) ([]processes.Changeover, error) {
	return s.db.ListProcessChangeovers(processID)
}

// ListStationTasks returns every changeover_station_task for one
// changeover.
func (s *ChangeoverService) ListStationTasks(changeoverID int64) ([]processes.StationTask, error) {
	return s.db.ListChangeoverStationTasks(changeoverID)
}

// ListNodeTasks returns every changeover_node_task for a changeover.
func (s *ChangeoverService) ListNodeTasks(changeoverID int64) ([]processes.NodeTask, error) {
	return s.db.ListChangeoverNodeTasks(changeoverID)
}
