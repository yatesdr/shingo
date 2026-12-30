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

// ChangeoverService owns the changeover's creation (Create, across processes,
// changeovers, style_node_claims, process_nodes and their runtime rows) and
// the changeover reads handlers and the engine use. The engine writes the
// changeover, station-task and node-task rows' state through *store.DB
// directly.
type ChangeoverService struct {
	db *store.DB

	// seatsMade is told the seats Create made, after its commit, as
	// StationService's is (StationService.SetSeatsMade). Nil tells nothing.
	seatsMade func(processNodeIDs []int64)
}

// NewChangeoverService constructs a ChangeoverService wrapping the
// shared *store.DB.
func NewChangeoverService(db *store.DB) *ChangeoverService {
	return &ChangeoverService{db: db}
}

// SetSeatsMade installs what a committed Create that made seats calls with
// them. Installed once, at engine construction, before any write.
func (s *ChangeoverService) SetSeatsMade(fn func(processNodeIDs []int64)) { s.seatsMade = fn }

// Create atomically creates a changeover with its station and node
// tasks. Cross-aggregate: also points the owning process at the target
// style (target_style_id — the state the derived words read) and backfills
// process_nodes / process_node_runtime_states for any core nodes that
// didn't have a row yet; each seat so made is told to the engine after the
// commit (seatsMade). Returns the new changeover id.
// PIN: TestSeatRepair_EveryDoorThatMakesASeatAsksForIt
func (s *ChangeoverService) Create(processID int64, fromStyleID *int64, toStyleID int64, calledBy, notes string,
	nodeTasks []processes.NodeTaskInput, participants []domain.ParticipantInput,
	existingNodes []processes.Node) (int64, error) {
	return s.CreateAnd(processID, fromStyleID, toStyleID, calledBy, notes, nodeTasks, participants,
		existingNodes, nil)
}

// CreateAnd is Create with also run in the same transaction after the rows,
// given the new changeover's id (nil for nothing): a START writes the act it
// asks Core for into the outbox there, so the row and the ask stand or fall
// together.
func (s *ChangeoverService) CreateAnd(processID int64, fromStyleID *int64, toStyleID int64, calledBy, notes string,
	nodeTasks []processes.NodeTaskInput, participants []domain.ParticipantInput,
	existingNodes []processes.Node, also func(tx *sql.Tx, changeoverID int64) error) (int64, error) {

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
	// The seats the loop below makes, told after the commit.
	var made []int64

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
			// Auto-create process node for this claimed core node, through the
			// seat door as every row no person put on a screen is made: a
			// position on no screen, its runtime row on the line's switch.
			// PIN: TestChangeover_CreateMintsOnASwitchedOffLine
			id, err := processes.InsertSeat(tx, nt.ProcessID, coreNodeName, false, false)
			if err != nil {
				return 0, fmt.Errorf("auto-create process node for %s: %w", coreNodeName, err)
			}
			processNodeID = &id
			made = append(made, id)
			// A minted position moves the cell picture's version, published
			// after the commit: a bump over a rollback would send every board
			// to fetch an unchanged picture.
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

		seat, err := processes.EnsureRuntimeRow(tx, *processNodeID, true)
		if err != nil {
			return 0, err
		}
		if seat {
			made = append(made, *processNodeID)
		}
	}

	if err := writeParticipants(tx, changeoverID, participants, existingNodes,
		nodeIDByNode, taskIDByNode); err != nil {
		return 0, err
	}
	if also != nil {
		if err := also(tx, changeoverID); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if mintedNodes {
		processes.BumpNodeGeneration()
	}
	if s.seatsMade != nil && len(made) > 0 {
		s.seatsMade(made)
	}
	return changeoverID, nil
}

// writeParticipants records the nodes this changeover physically touches,
// frozen at plan time, in the caller's transaction after the tasks, so
// owning_task_id references real ids and a changeover never has tasks without
// participants or the reverse. process_node_id is looked up, not required: a
// press-index extension position with no process_nodes row stays named, so the
// plan-time assertion can report it.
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

// ListNodeTasks returns every changeover_node_task for a changeover.
func (s *ChangeoverService) ListNodeTasks(changeoverID int64) ([]processes.NodeTask, error) {
	return s.db.ListChangeoverNodeTasks(changeoverID)
}
