// The Presets tab's read and the writes behind it. A preset is a named,
// versioned, payload-free shape of a flow, owned by one process and named only
// on the desktop. Computed, never stored: its members (styles whose claims
// point at it), its drifted members (shape computed from the claims, never
// from the stored version a claim names) and the candidates (one per distinct
// shape matching no active preset, grouped by shape key, which ignores the
// part). Apply is not here: the desktop applies a preset one style at a time
// through flow/preview then flow/save, and this file writes no claim but the
// provenance stamp.

package service

import (
	"encoding/json"
	"fmt"
	"sort"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// The preset methods hang off ProcessService: a preset is per-process
// configuration in the processes aggregate (store/processes/flow_presets.go),
// beside the routing set ProcessService owns, and www's ServiceAccess
// interface is held to its width.

// PresetsView is the whole GET: the active presets with their members and
// drift, and the shapes nobody has named.
type PresetsView struct {
	Presets    []PresetRow       `json:"presets"`
	Candidates []PresetCandidate `json:"candidates"`
}

// PresetRow is one row of the PRESETS section.
type PresetRow struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Version   int               `json:"version"`
	CreatedBy string            `json:"created_by"`
	CreatedAt string            `json:"created_at"`
	Shape     []domain.FlowCell `json:"shape"`
	// Where is the shape's positions, IN PRESS ORDER, as every surface prints
	// them — the strip card's second line, D6's Shape column and the apply
	// modal's title. Computed here because the order is the process's, and
	// the page has no business re-deriving it: it did, and the Shape column
	// and the modal that applied it sorted differently.
	Where string `json:"where"`
	// Mode is the one swap mode the shape carries, blank when its cells
	// disagree — the same rule the strip card's glyph follows.
	Mode string `json:"mode,omitempty"`
	// Members is every style whose live claims point at this preset, any
	// version. Drifted is the subset whose shape no longer matches, with the
	// differing fields.
	Members []PresetMember `json:"members"`
	Drifted []PresetMember `json:"drifted"`
}

// PresetMember is one style under a preset, and what it looks like now.
type PresetMember struct {
	StyleID int64    `json:"style_id"`
	Name    string   `json:"name"`
	Version int      `json:"version"`
	Fields  []string `json:"fields,omitempty"`
}

// PresetCandidate is one unnamed shape the process already runs.
type PresetCandidate struct {
	ShapeKey      string            `json:"shape_key"`
	SuggestedName string            `json:"suggested_name"`
	Mode          string            `json:"mode,omitempty"`
	Shape         []domain.FlowCell `json:"shape"`
	// Where is the shape's positions in press order, like PresetRow.Where.
	Where       string   `json:"where"`
	Members     []int64  `json:"members"`
	MemberNames []string `json:"member_names"`
}

// styleFlow is one style's collapsed flow, read once and reused by all three
// computations.
type styleFlow struct {
	id    int64
	name  string
	cells []domain.FlowCell
	key   string
	// presetID / presetVersion are the provenance the claims carry, when they
	// agree. They disagree only if a flow was half-applied, which is a state
	// the desktop's one-style-at-a-time apply does not produce.
	presetID      int64
	presetVersion int
}

// PresetsFor is the Presets tab's read: five queries, flat in the style count
// (styleFlows reads the styles and the live claims once each and buckets them
// in memory; then the presets, the positions and the routing set). No cache: a
// cached drift figure would be a stored drift oracle, and drift is computed
// from the claims every time.
// PIN: TestPresetsFor_QueryCount, TestPresets_DriftIsComputedFromTruth
func (s *ProcessService) PresetsFor(processID int64) (*PresetsView, error) {
	flows, err := s.styleFlows(processID)
	if err != nil {
		return nil, err
	}
	presets, err := s.db.ListFlowPresets(processID, false)
	if err != nil {
		return nil, err
	}
	// The order every shape's positions are printed in. One read, handed to
	// each row: see domain.PresetShapeNodes.
	nodes, err := s.db.ListProcessPositionsByProcess(processID)
	if err != nil {
		return nil, err
	}
	pressOrder := make([]string, 0, len(nodes))
	for _, n := range nodes {
		pressOrder = append(pressOrder, n.CoreNodeName)
	}
	// What a shape's routing fields resolve against: drift is the claim against
	// the recipe as the process's Settings have it now (domain.ReadRecipe).
	routing, err := s.db.ListRoutingNodes(processID)
	if err != nil {
		return nil, err
	}

	out := &PresetsView{Presets: []PresetRow{}, Candidates: []PresetCandidate{}}

	// ── the named shapes ─────────────────────────────────────────────────
	activeKeys := map[string]bool{}
	byID := map[int64]processes.FlowPreset{}
	for _, p := range presets {
		byID[p.ID] = p
	}
	for _, p := range presets {
		stored, err := domain.ParsePresetShape(p.FlowJSON)
		if err != nil {
			// A stored preset that does not parse is a row to report, not a
			// row to crash on. It cannot have come from this service.
			continue
		}
		cells := domain.ReadRecipe(p.Name, stored, nil, nodes, routing).Cells
		row := PresetRow{
			ID: p.ID, Name: p.Name, Version: p.Version, CreatedBy: p.CreatedBy,
			CreatedAt: p.CreatedAt.Format("01-02"),
			Shape:     cells, Mode: oneMode(cells),
			Where:   domain.PresetShapeNodeWord(cells, pressOrder),
			Members: []PresetMember{}, Drifted: []PresetMember{},
		}
		activeKeys[domain.FlowShapeKey(cells)] = true
		for _, f := range flows {
			if f.presetID != p.ID {
				continue
			}
			m := PresetMember{StyleID: f.id, Name: f.name, Version: f.presetVersion}
			same, fields := domain.CompareFlowShape(cells, f.cells)
			row.Members = append(row.Members, m)
			if !same {
				m.Fields = fields
				row.Drifted = append(row.Drifted, m)
			}
		}
		out.Presets = append(out.Presets, row)
	}

	// The shapes nobody has named. A style under an active preset is not on
	// offer, even drifted (its drift is the preset row's): offered, its
	// suggested name could be the preset's own, and naming it would write a
	// second version of that name holding a different shape.
	seen := map[string]int{} // shape key -> index into out.Candidates
	for _, f := range flows {
		if len(f.cells) == 0 || activeKeys[f.key] {
			continue
		}
		if _, member := byID[f.presetID]; member {
			continue
		}
		i, ok := seen[f.key]
		if !ok {
			shape := domain.StripFlowPayload(f.cells)
			sort.Slice(shape, func(a, b int) bool { return shape[a].CoreNodeName < shape[b].CoreNodeName })
			out.Candidates = append(out.Candidates, PresetCandidate{
				ShapeKey:      f.key,
				SuggestedName: domain.SuggestPresetName(shape, domain.SwapModeWord),
				Mode:          oneMode(shape),
				Shape:         shape,
				Where:         domain.PresetShapeNodeWord(shape, pressOrder),
			})
			i = len(out.Candidates) - 1
			seen[f.key] = i
		}
		out.Candidates[i].Members = append(out.Candidates[i].Members, f.id)
		out.Candidates[i].MemberNames = append(out.Candidates[i].MemberNames, f.name)
	}
	// Biggest offer first: the shape most of the press already runs is the one
	// worth naming.
	sort.SliceStable(out.Candidates, func(a, b int) bool {
		if len(out.Candidates[a].Members) != len(out.Candidates[b].Members) {
			return len(out.Candidates[a].Members) > len(out.Candidates[b].Members)
		}
		return out.Candidates[a].SuggestedName < out.Candidates[b].SuggestedName
	})
	return out, nil
}

// CreateFromCells names a shape the engineer drew — a recipe draft built in the
// positions table. Nothing is stamped: no style runs it yet.
// The store validates the shape against the process's positions and routing
// set (domain.ValidateFlowPreset), and the part is stripped here.
//
// groups is the recipe draft's Set up groups, written beside the cells as the
// desktop sent it (domain.RecipeShapeJSON) and checked by the same store
// validation (domain.ValidateRecipeGroups). Nil for a recipe with none.
func (s *ProcessService) CreateFromCells(processID int64, name, createdBy string, cells []domain.FlowCell, groups json.RawMessage) (int64, error) {
	if len(cells) == 0 {
		return 0, fmt.Errorf("a shape needs at least one position")
	}
	return s.create(processID, name, createdBy, cells, groups, nil)
}

// CreateFromStyle names the shape of one style's flow. The part is stripped
// here, so the store's refusal of a payload is a pin on this function rather
// than a path a user can reach.
func (s *ProcessService) CreateFromStyle(processID, styleID int64, name, createdBy string) (int64, error) {
	claims, err := s.db.ListStyleNodeClaims(styleID)
	if err != nil {
		return 0, err
	}
	if len(claims) == 0 {
		return 0, fmt.Errorf("style %d has no flow to name", styleID)
	}
	cells := make([]domain.FlowCell, 0, len(claims))
	for _, c := range claims {
		cells = append(cells, domain.Collapse(c))
	}
	return s.create(processID, name, createdBy, cells, nil, nil)
}

// CreateFromCandidate names one of the migration offer's shapes, and stamps
// the provenance of every style that runs EXACTLY that shape.
func (s *ProcessService) CreateFromCandidate(processID int64, name, shapeKey, createdBy string) (int64, error) {
	flows, err := s.styleFlows(processID)
	if err != nil {
		return 0, err
	}
	var shape []domain.FlowCell
	var members []int64
	for _, f := range flows {
		if f.key != shapeKey || len(f.cells) == 0 {
			continue
		}
		if shape == nil {
			shape = domain.StripFlowPayload(f.cells)
			sort.Slice(shape, func(a, b int) bool { return shape[a].CoreNodeName < shape[b].CoreNodeName })
		}
		members = append(members, f.id)
	}
	if shape == nil {
		return 0, fmt.Errorf("no style of process %d still has that shape — re-read the offer", processID)
	}
	return s.create(processID, name, createdBy, shape, nil, members)
}

// create writes the preset and, when members are given, stamps them.
//
// THE STAMP IS NOT PART OF THE PRESET'S CORRECTNESS. If it fails, the preset
// still exists and the members simply carry no provenance — which the tab
// shows as a preset with no members and the shape still on offer. That is a
// worse screen, not a wrong one, so the error is returned and the preset is
// not rolled back: deleting a named shape because a bookkeeping column did not
// write would lose the engineer's act, which is the only irreplaceable thing
// in this transaction.
func (s *ProcessService) create(processID int64, name, createdBy string, cells []domain.FlowCell,
	groups json.RawMessage, members []int64) (int64, error) {
	flowJSON, err := domain.RecipeShapeJSON(cells, groups)
	if err != nil {
		return 0, err
	}
	id, err := s.db.CreateFlowPreset(domain.FlowPresetInput{
		ProcessID: processID, Name: name, FlowJSON: flowJSON, CreatedBy: createdBy, Kinds: s.kinds(),
	})
	if err != nil {
		return 0, err
	}
	p, err := s.db.GetFlowPreset(id)
	if err != nil {
		return id, err
	}
	for _, sid := range members {
		if _, err := s.db.StampClaimPresetProvenance(sid, id, p.Version); err != nil {
			return id, fmt.Errorf("preset %q saved, but style %d kept no provenance: %w", name, sid, err)
		}
	}
	return id, nil
}

// Rename renames every version of a preset's name and nothing else.
// Provenance is by id and does not move, so a member keeps
// pointing at the same version of the same shape.
func (s *ProcessService) Rename(id int64, name string) error {
	return s.db.RenameFlowPreset(id, name)
}

// Archive hides a preset version from both surfaces. Members keep their
// provenance — the row stays because a claim points at it.
func (s *ProcessService) Archive(id int64) error { return s.db.ArchiveFlowPreset(id) }

// Get resolves one preset, archived or not, for the apply flow.
func (s *ProcessService) Get(id int64) (*processes.FlowPreset, error) { return s.db.GetFlowPreset(id) }

// styleFlows collapses every live style of the process once.
//
// TWO QUERIES, NOT N+1. It listed the styles and then read each one's claims
// on its own — the same per-style loop the composer block had, on a store
// pinned to a single connection, for a page that is a list of shapes. One
// process-wide read answers it; the grouping is by style id, in the order
// ListClaims would have given each style.
func (s *ProcessService) styleFlows(processID int64) ([]styleFlow, error) {
	styles, err := s.db.ListStylesByProcess(processID)
	if err != nil {
		return nil, err
	}
	rows, err := processes.ListLiveClaimsByProcess(s.db.DB, processID)
	if err != nil {
		return nil, err
	}
	byStyle := make(map[int64][]processes.NodeClaim, len(styles))
	for _, c := range rows {
		byStyle[c.StyleID] = append(byStyle[c.StyleID], c)
	}
	out := make([]styleFlow, 0, len(styles))
	for _, st := range styles {
		claims := byStyle[st.ID]
		f := styleFlow{id: st.ID, name: st.Name}
		for _, c := range claims {
			f.cells = append(f.cells, domain.Collapse(c))
			// The provenance the claims agree on; a disagreement reads as none.
			id, ver := int64(0), 0
			if c.SourcePresetID != nil {
				id = *c.SourcePresetID
			}
			if c.SourcePresetVersion != nil {
				ver = *c.SourcePresetVersion
			}
			switch {
			case f.presetID == 0 && len(f.cells) == 1:
				f.presetID, f.presetVersion = id, ver
			case f.presetID != id:
				f.presetID, f.presetVersion = 0, 0
			}
		}
		if len(f.cells) > 0 {
			f.key = domain.FlowShapeKey(f.cells)
		}
		out = append(out, f)
	}
	return out, nil
}

// oneMode is the single swap mode a shape carries, or "" when its cells
// disagree — the strip card's rule, reused so the list and the card agree.
func oneMode(cells []domain.FlowCell) string {
	mode := ""
	for _, c := range cells {
		m := string(c.SwapMode)
		switch {
		case mode == "":
			mode = m
		case m != mode:
			return ""
		}
	}
	return mode
}
