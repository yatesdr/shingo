package store

import (
	"database/sql"
	"fmt"

	"shingoedge/store/counters"
	"shingoedge/store/process_groups"
	"shingoedge/store/processes"
)

// ProcessGroup is the row type for the process_groups table; aliased
// here so callers can reference it as store.ProcessGroup without
// importing the sub-package.
type ProcessGroup = process_groups.Group

// ListProcesses returns every live process sorted by name, tombstones left
// out (processes.List).
func (db *DB) ListProcesses() ([]processes.Process, error) {
	return processes.List(db.DB)
}

// GetProcess returns one process by id, a tombstone included (processes.Get).
func (db *DB) GetProcess(id int64) (*processes.Process, error) {
	return processes.Get(db.DB, id)
}

// GetLiveProcess is GetProcess for a door that acts on the process: a
// tombstone is sql.ErrNoRows (processes.GetLive).
func (db *DB) GetLiveProcess(id int64) (*processes.Process, error) {
	return processes.GetLive(db.DB, id)
}

// CreateProcess inserts a process with its production counter, in one
// transaction, and returns the new row id; a tag another process counts on, at
// its line or at a station, is counters.ErrTaken.
func (db *DB) CreateProcess(name, description string, counterPLC, counterTag string, counterEnabled bool) (int64, error) {
	var id int64
	err := db.Transaction(func(tx *sql.Tx) error {
		if counterTag != "" {
			if lc, err := counters.LineCounterByTag(tx, counterPLC, counterTag); err != nil {
				return err
			} else if lc != nil {
				return fmt.Errorf("%w: %s/%s", counters.ErrTaken, counterPLC, counterTag)
			}
		}
		var err error
		if id, err = processes.Create(tx, name, description, counterEnabled); err != nil {
			return err
		}
		return counters.SetProductionCounter(tx, id, counterPLC, counterTag)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateProcess modifies a live process's name and description; a name
// another process holds is refused (processes.Update).
func (db *DB) UpdateProcess(id int64, name, description string) error {
	return processes.Update(db.DB, id, name, description)
}

// ProcessNameTaken reports whether a process other than exceptID is called
// name (processes.NameTaken).
func (db *DB) ProcessNameTaken(name string, exceptID int64) (bool, error) {
	return processes.NameTaken(db.DB, name, exceptID)
}

// SetProcessCounter writes a process's production counter, its count switch and
// its part-identity configuration, in one transaction; a deleted process takes
// none. Its one caller is the engine's counter edit (EditProcessCounter), which
// holds the changeover door's lock across it.
func (db *DB) SetProcessCounter(id int64, plcName, tagName string, enabled bool, identityTag string, identityNone bool) error {
	return db.Transaction(func(tx *sql.Tx) error {
		if live, err := processes.SetCounting(tx, id, enabled, identityTag, identityNone); err != nil || !live {
			return err
		}
		return counters.SetProductionCounter(tx, id, plcName, tagName)
	})
}

// SetProcessIdentityManaged records whether shingo enabled the identity tag's
// WarLink publishing.
func (db *DB) SetProcessIdentityManaged(id int64, managed bool) error {
	return processes.SetIdentityManaged(db.DB, id, managed)
}

// DeleteProcess tombstones a process and retires the rows that mean nothing
// without it (processes.Delete). A person's delete goes through
// Engine.DeleteProcess, which closes the open demand episodes with Core first.
func (db *DB) DeleteProcess(id int64) error {
	return processes.Delete(db.DB, id)
}

// SetActiveStyle changes the active_style_id on a live process. A flip goes
// through Engine.flipActiveStyle, which strands the piles and publishes
// plant.claims (forbidigo in .golangci.yml holds the bypass).
func (db *DB) SetActiveStyle(processID int64, styleID *int64) error {
	return processes.SetActiveStyle(db.DB, processID, styleID)
}

// SetTargetStyle changes the target_style_id on a process.
func (db *DB) SetTargetStyle(processID int64, styleID *int64) error {
	return processes.SetTargetStyle(db.DB, processID, styleID)
}

// GetActiveStyleID returns just the active_style_id pointer for a
// process.
func (db *DB) GetActiveStyleID(processID int64) (*int64, error) {
	return processes.GetActiveStyleID(db.DB, processID)
}

// SetChangeoverAutoArm writes the changeover_auto_arm mode (auto|prompt|off) on a
// process; unknown/empty ⇒ auto.
func (db *DB) SetChangeoverAutoArm(processID int64, mode string) error {
	return processes.SetChangeoverAutoArm(db.DB, processID, mode)
}

// SetProcessGroupID assigns a process to a group (pass nil to ungroup).
func (db *DB) SetProcessGroupID(processID int64, groupID *int64) error {
	return processes.SetGroupID(db.DB, processID, groupID)
}

// SetFlowComposerEnabled opens or closes the HMI flow composer for a process.
func (db *DB) SetFlowComposerEnabled(processID int64, enabled bool) error {
	return processes.SetFlowComposerEnabled(db.DB, processID, enabled)
}

// ── Process groups ──────────────────────────────────────────────────

// ListProcessGroups returns every process_groups row, ordered by name.
func (db *DB) ListProcessGroups() ([]ProcessGroup, error) {
	return process_groups.ListGroups(db.DB)
}

// GetProcessGroup returns one process_group by id.
func (db *DB) GetProcessGroup(id int64) (*ProcessGroup, error) {
	return process_groups.GetGroup(db.DB, id)
}

// CreateProcessGroup inserts a process_group and returns the new id.
func (db *DB) CreateProcessGroup(name, description string) (int64, error) {
	return process_groups.CreateGroup(db.DB, name, description)
}

// UpdateProcessGroup modifies a process_group's name and description.
func (db *DB) UpdateProcessGroup(id int64, name, description string) error {
	return process_groups.UpdateGroup(db.DB, id, name, description)
}

// DeleteProcessGroup removes a process_group. Member processes revert to
// Ungrouped through the UPDATE inside process_groups.DeleteGroup's
// transaction: foreign keys are off, so the ON DELETE SET NULL does not fire.
func (db *DB) DeleteProcessGroup(id int64) error {
	return process_groups.DeleteGroup(db.DB, id)
}

// CountProcessGroupMembers returns how many processes are in a group.
func (db *DB) CountProcessGroupMembers(id int64) (int, error) {
	return process_groups.CountGroupMembers(db.DB, id)
}
