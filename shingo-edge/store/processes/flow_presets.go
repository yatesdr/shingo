// flow_presets.go — named flows saved per process. domain/flow_preset.go says
// what a preset is and what it may not carry.

package processes

import (
	"database/sql"
	"fmt"
	"strings"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// FlowPreset and FlowPresetInput are the preset data types; the structs live
// in shingoedge/domain.
type (
	FlowPreset      = domain.FlowPreset
	FlowPresetInput = domain.FlowPresetInput
)

const flowPresetSelect = `id, process_id, name, version, flow_json, created_by, created_at, archived_at`

func scanFlowPreset(scanner interface{ Scan(...any) error }) (FlowPreset, error) {
	var p FlowPreset
	var createdAt string
	var archivedAt sql.NullString
	if err := scanner.Scan(&p.ID, &p.ProcessID, &p.Name, &p.Version, &p.FlowJSON, &p.CreatedBy, &createdAt, &archivedAt); err != nil {
		return p, err
	}
	p.CreatedAt = helpers.ScanTime(createdAt)
	p.ArchivedAt = helpers.ScanTimePtr(archivedAt)
	return p, nil
}

// ListFlowPresets returns a process's presets, newest version of each name
// first. Archived versions are hidden unless includeArchived — they are
// still resolvable by id, because claim provenance points at them.
func ListFlowPresets(db *sql.DB, processID int64, includeArchived bool) ([]FlowPreset, error) {
	where := ` WHERE process_id = ?`
	if !includeArchived {
		where += ` AND archived_at IS NULL`
	}
	rows, err := db.Query(`SELECT `+flowPresetSelect+` FROM flow_presets`+where+` ORDER BY name, version DESC`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FlowPreset
	for rows.Next() {
		p, err := scanFlowPreset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetFlowPreset returns one preset by id, archived or not.
func GetFlowPreset(db *sql.DB, id int64) (*FlowPreset, error) {
	p, err := scanFlowPreset(db.QueryRow(`SELECT `+flowPresetSelect+` FROM flow_presets WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// CreateFlowPreset validates and saves a preset as the next version of its
// name in its process, and returns the new row id: a preset is never edited in
// place, because claims record which version they came from. The flow is
// checked against the process's positions and every member of its routing
// set, enabled or not (RoutingSetNames): enabled filters what operators are
// offered, not what a flow may name, so a preset may name any flow the press
// runs.
// PIN: TestFlowPreset_CreateListGetArchive
func CreateFlowPreset(db *sql.DB, in FlowPresetInput) (int64, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return 0, fmt.Errorf("preset name is required")
	}
	allowed, err := RoutingSetNames(db, in.ProcessID)
	if err != nil {
		return 0, err
	}
	if err := domain.ValidateFlowPreset(in.FlowJSON, allowed, in.Kinds); err != nil {
		return 0, err
	}
	if err := refuseNameOfAnotherShape(db, in); err != nil {
		return 0, err
	}
	// Validated as drawn, stored as the rule says: a one-node role by the role
	// alone, so the recipe follows Settings (domain.CollapseRecipeRouting).
	positions, err := ListNodesByProcess(db, in.ProcessID)
	if err != nil {
		return 0, err
	}
	routing, err := ListRoutingNodes(db, in.ProcessID)
	if err != nil {
		return 0, err
	}
	if in.FlowJSON, err = domain.CollapseRecipeRouting(in.FlowJSON, positions, routing); err != nil {
		return 0, err
	}
	res, err := db.Exec(`INSERT INTO flow_presets (process_id, name, version, flow_json, created_by)
		SELECT ?1, ?2, COALESCE(MAX(version), 0) + 1, ?3, ?4 FROM flow_presets WHERE process_id = ?1 AND name = ?2`,
		in.ProcessID, in.Name, in.FlowJSON, in.CreatedBy)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// refuseNameOfAnotherShape refuses a preset whose name another structure
// holds: a repeated name is a new version of one recipe, never a second recipe
// under one name. A recipe is its structure (domain.RecipeStructureKey): a
// version may move its nodes, routing and groups and keep its name. It
// compares with the name's newest version, archived or not (archiving hides a
// version and leaves its members' provenance on it, so the name stays spoken
// for). A stored shape that does not parse is let through: composerPresets
// already logs and skips that row.
// PIN: TestFlowPresets_ARepeatedNameIsAVersionOnlyOfTheSameShape
func refuseNameOfAnotherShape(db *sql.DB, in FlowPresetInput) error {
	var flowJSON string
	err := db.QueryRow(`SELECT flow_json FROM flow_presets
		WHERE process_id = ? AND name = ? ORDER BY version DESC LIMIT 1`,
		in.ProcessID, in.Name).Scan(&flowJSON)
	if err == sql.ErrNoRows {
		return nil // a name nobody holds
	}
	if err != nil {
		return err
	}
	held, err := domain.ParsePresetShape(flowJSON)
	if err != nil {
		return nil // unreadable: not a shape to be different from
	}
	want, err := domain.ParsePresetShape(in.FlowJSON)
	if err != nil {
		return nil // ValidateFlowPreset above already refused this
	}
	if domain.RecipeStructureKey(held) == domain.RecipeStructureKey(want) {
		return nil // the same recipe, changing: version n+1
	}
	return fmt.Errorf("%q %w", in.Name, domain.ErrFlowPresetNameIsAnotherShape)
}

// RenameFlowPreset renames every version of a preset's name in its process
// and changes nothing else: UNIQUE is per (process, name, version), so
// renaming one version would split one shape's history into two lineages no
// list could tie together. Ids do not move, so a member claim's
// source_preset_id keeps resolving. A name another lineage holds is refused,
// not merged: two lineages under one name would interleave versions.
// PIN: TestFlowPreset_RenameMovesEveryVersionAndNothingElse
func RenameFlowPreset(db *sql.DB, id int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("preset name is required")
	}
	p, err := GetFlowPreset(db, id)
	if err != nil {
		return err
	}
	if p.Name == name {
		return nil
	}
	var clash int
	if err := db.QueryRow(`SELECT COUNT(*) FROM flow_presets WHERE process_id = ? AND name = ?`,
		p.ProcessID, name).Scan(&clash); err != nil {
		return err
	}
	if clash > 0 {
		return fmt.Errorf("this process already has a preset called %q", name)
	}
	_, err = db.Exec(`UPDATE flow_presets SET name = ? WHERE process_id = ? AND name = ?`,
		name, p.ProcessID, p.Name)
	return err
}

// ArchiveFlowPreset hides a preset version from the chooser. The row stays,
// because a claim's provenance may point at it.
func ArchiveFlowPreset(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE flow_presets SET archived_at = datetime('now') WHERE id = ? AND archived_at IS NULL`, id)
	return err
}
