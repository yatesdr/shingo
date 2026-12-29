package service

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/lineside"
	"shingoedge/store/process_groups"
	"shingoedge/store/processes"
)

// ProcessService owns the process aggregate's CRUD: processes
// themselves, process_nodes, and process_node_runtime_states. These
// three tables together describe the production line's structure (a
// process has many nodes; each node has runtime state).
//
// Style transitions are the engine's flip verb (SetProcessActiveStyle on
// Engine — lineside_strand.go): a flip strands the piles and publishes
// plant.claims, so it is not a bare CRUD concern.
type ProcessService struct {
	db *store.DB
	// coreNodeKinds is Core's node list as a leg's refusal reads it, for a
	// recipe's save (SetCoreNodeKindsResolver). Nil reads as no list heard:
	// nothing is refused.
	coreNodeKinds func() domain.CoreNodeKinds
}

// SetCoreNodeKindsResolver gives the service Core's node list as a leg's
// refusal reads it (Engine.CoreNodeKinds), for a recipe's save.
func (s *ProcessService) SetCoreNodeKindsResolver(r func() domain.CoreNodeKinds) { s.coreNodeKinds = r }

// kinds is the resolver's answer, or no list heard.
func (s *ProcessService) kinds() domain.CoreNodeKinds {
	if s.coreNodeKinds == nil {
		return domain.CoreNodeKinds{}
	}
	return s.coreNodeKinds()
}

// NewProcessService constructs a ProcessService wrapping the shared
// *store.DB.
func NewProcessService(db *store.DB) *ProcessService {
	return &ProcessService{db: db}
}

// ── Processes ──────────────────────────────────────────────────────

// List returns all processes ordered by name.
func (s *ProcessService) List() ([]processes.Process, error) {
	return s.db.ListProcesses()
}

// ── Quality containment (process settings) ─────────────────────────

// ContainmentState derives one process's Quality Hold toggle state from its
// claims: enabled when a live style's produce claim declares a containment
// destination, with that destination (the first seen, when claims disagree —
// the save overwrites all of them, which is how a disagreement gets fixed).
//
// DERIVED, NOT STORED, and that is the whole design: the claim is the one
// source of truth — Core's divert reads the claim through the mirror — and
// a process-level copy of the same fact is exactly the second source that
// drifts. The settings toggle reads this and writes through SetContainment.
func (s *ProcessService) ContainmentState(processID int64) (bool, string, error) {
	dests, err := s.db.ListProduceContainmentDestinations()
	if err != nil {
		return false, "", err
	}
	dest, ok := dests[processID]
	return ok, dest, nil
}

// ContainmentStates is the list read: every process's derived containment
// state in one query, keyed by process id — what the process list stamps
// into its rows for the settings draft.
func (s *ProcessService) ContainmentStates() (map[int64]string, error) {
	return s.db.ListProduceContainmentDestinations()
}

// SetContainment stamps or clears the containment destination on every live
// style's PRODUCE claims of one process — the settings toggle's write, a
// batch editor over the claims, which remain the storage. Produce claims
// only: the divert scopes to FG-bound legs, which ride produce claims.
//
// Each claim is echoed through InputFromClaim, so the stamp touches only the
// containment route, and called_by records the actor. One transaction for the
// whole stamp: the store's claim write refuses a lane on any leg (kinds, Core's
// lane set), and a refusal on any claim leaves the process as it was.
func (s *ProcessService) SetContainment(kinds domain.CoreNodeKinds, processID int64, enabled bool, destination, by string) error {
	dest := strings.TrimSpace(destination)
	if enabled && dest == "" {
		return fmt.Errorf("a containment destination is required when the hold is enabled")
	}
	styles, err := s.db.ListStylesByProcess(processID)
	if err != nil {
		return err
	}
	type stamp struct {
		in    domain.NodeClaimInput
		node  string
		style string
	}
	var stamps []stamp
	for _, st := range styles {
		claims, err := s.db.ListStyleNodeClaims(st.ID)
		if err != nil {
			return err
		}
		for _, c := range claims {
			if c.Role != protocol.ClaimRoleProduce {
				continue
			}
			if c.ContainmentDestination == dest {
				continue // already there — idempotent on replays
			}
			in := domain.InputFromClaim(c)
			in.ContainmentDestination = dest
			in.CalledBy = by
			stamps = append(stamps, stamp{in: in, node: c.CoreNodeName, style: st.Name})
		}
	}
	return s.db.Transaction(func(tx *sql.Tx) error {
		for _, st := range stamps {
			if _, _, err := processes.UpsertClaimChecked(tx, kinds, st.in); err != nil {
				return fmt.Errorf("stamp containment on %s (style %s): %w", st.node, st.style, err)
			}
		}
		return nil
	})
}

// Create inserts a new process and returns the new row id. (The
// productionState parameter is gone with the column: migration v16, the
// state words derive from the style pointers.)
func (s *ProcessService) Create(name, description, counterPLC, counterTag string, counterEnabled bool) (int64, error) {
	return s.db.CreateProcess(name, description, counterPLC, counterTag, counterEnabled)
}

// Update modifies an existing process.
// Update writes a process's name and description. Its counter and
// part-identity configuration go through the engine's EditProcessCounter,
// which refuses while a changeover is open and re-points the reporting point.
func (s *ProcessService) Update(id int64, name, description string) error {
	return s.db.UpdateProcess(id, name, description)
}

// ErrDuplicateGroupName re-exports the store's UNIQUE-constraint refusal on
// process_groups.name, for the same www classification pattern.
var ErrDuplicateGroupName = process_groups.ErrDuplicateGroupName

// ErrProcessNameTaken re-exports the store's refusal of a name another process
// holds, from Create and Update.
var ErrProcessNameTaken = processes.ErrNameTaken

// NameTaken reports whether a process other than exceptID is called name.
// A rename asks it before its first write (apiUpdateProcess).
func (s *ProcessService) NameTaken(name string, exceptID int64) (bool, error) {
	return s.db.ProcessNameTaken(name, exceptID)
}

// Delete removes a process row by id, retiring the rows that are meaningless
// without it, its lineside piles included.
//
// ITS ONE CALLER IS Engine.DeleteProcess, and a second one would be a bug. This
// is the delete's LAST step: the engine closes the process's open demand
// episodes before reaching here, and calling this directly removes those rows
// without telling Core the episodes ended. The composition cannot live on this
// service — the close writer is on the engine, and engine imports service, not
// the other way round.
func (s *ProcessService) Delete(id int64) error {
	return s.db.DeleteProcess(id)
}

// SetChangeoverAutoArm writes the per-process CATID auto-arm mode
// (auto|prompt|off); unknown/empty ⇒ auto.
func (s *ProcessService) SetChangeoverAutoArm(processID int64, mode string) error {
	return s.db.SetChangeoverAutoArm(processID, mode)
}

// SetGroupID assigns a process to a group, or unassigns it (pass nil)
// back to "Ungrouped". Pure UI taxonomy.
func (s *ProcessService) SetGroupID(processID int64, groupID *int64) error {
	return s.db.SetProcessGroupID(processID, groupID)
}

// SetFlowComposerEnabled opens or closes the HMI flow composer for a
// process. Off until the engineer has reviewed the routing set.
func (s *ProcessService) SetFlowComposerEnabled(processID int64, enabled bool) error {
	return s.db.SetFlowComposerEnabled(processID, enabled)
}

// ── Routing set ─────────────────────────────────────────────────────
//
// The nodes a process may route material through that are not its own
// positions (domain/routing_set.go). The store's refusals are re-exported
// here, like ErrDuplicateGroupName, so www can classify them without importing
// the store package.

var (
	ErrRoutingNodeIsPosition = processes.ErrRoutingNodeIsPosition
	ErrInvalidRoutingRole    = processes.ErrInvalidRoutingRole
	ErrRoutingNodeNotFound   = processes.ErrRoutingNodeNotFound
)

// ListRoutingNodes returns a process's routing set in source / staging /
// destination order, with the per-role style counts the Routing panel shows
// as evidence under a backfilled name.
//
// IT HAS NO CALLER: the panel's GET goes through RoutingSet below, which
// makes the same two reads. Everything else on this path — the composer
// block, the preview, the save — goes to the store's plain read.
func (s *ProcessService) ListRoutingNodes(processID int64) ([]domain.RoutingNode, error) {
	return s.db.ListRoutingNodesWithCounts(processID)
}

// UpsertRoutingNode inserts or updates one (process, node, role) row. kinds is
// Core's lane set; a lane is refused in every role.
func (s *ProcessService) UpsertRoutingNode(kinds domain.CoreNodeKinds, in domain.RoutingNodeInput) (int64, error) {
	return s.db.UpsertRoutingNode(kinds, in)
}

// SetRoutingNodeEnabled flips one row's enabled flag; adopting a backfilled
// name is enabled=true, and switching a lane on is refused.
func (s *ProcessService) SetRoutingNodeEnabled(kinds domain.CoreNodeKinds, processID, id int64, enabled bool, calledBy string) error {
	return s.db.SetRoutingNodeEnabled(kinds, processID, id, enabled, calledBy)
}

// DeleteRoutingNode removes one row and returns what that orphans: the recipes
// it leaves with a finding, the live styles still routing through the node, and
// the sentence the desktop shows: a warning, never a refusal. Four reads and
// the delete, on an engineer's one write.
func (s *ProcessService) DeleteRoutingNode(processID, id int64) (domain.RoutingRemoval, error) {
	presets, err := s.db.ListFlowPresets(processID, false)
	if err != nil {
		return domain.RoutingRemoval{}, err
	}
	positions, err := s.db.ListProcessPositionsByProcess(processID)
	if err != nil {
		return domain.RoutingRemoval{}, err
	}
	before, err := s.db.ListRoutingNodes(processID)
	if err != nil {
		return domain.RoutingRemoval{}, err
	}
	name, role, styles, err := s.db.DeleteRoutingNode(processID, id)
	if err != nil {
		return domain.RoutingRemoval{}, err
	}
	after := make([]domain.RoutingNode, 0, len(before))
	for _, r := range before {
		if r.ID != id {
			after = append(after, r)
		}
	}
	recipes := domain.RecipeOrphans(presets, positions, positions, before, after)
	if recipes == nil {
		recipes = []string{}
	}
	if styles == nil {
		styles = []string{}
	}
	return domain.RoutingRemoval{Recipes: recipes, Styles: styles,
		Warning: domain.RoutingRemovalWarning(name, role, recipes, styles)}, nil
}

// RoutingSet is the Routing tab's rows, each with its live-style count.
func (s *ProcessService) RoutingSet(processID int64) ([]domain.RoutingNode, error) {
	return s.db.RoutingSet(processID)
}

// PutRoutingNodes is the routing set's one write: rows added or adopted and
// remove taken out (by name and role), all of it or none of it
// (store.DB.PutRoutingNodes). It returns what each removal orphans, as the
// single-row DeleteRoutingNode does: a warning, never a refusal.
//
// The warnings read as if the removals ran one by one, in the order given:
// each removal's recipes are the ones it orphans on the set the removals
// before it left.
func (s *ProcessService) PutRoutingNodes(kinds domain.CoreNodeKinds, processID int64, rows, remove []domain.RoutingNodeInput, calledBy string) ([]domain.RoutingRemoval, error) {
	if len(remove) == 0 {
		_, err := s.db.PutRoutingNodes(kinds, processID, rows, nil, calledBy)
		return nil, err
	}
	presets, err := s.db.ListFlowPresets(processID, false)
	if err != nil {
		return nil, err
	}
	positions, err := s.db.ListProcessPositionsByProcess(processID)
	if err != nil {
		return nil, err
	}
	before, err := s.db.ListRoutingNodes(processID)
	if err != nil {
		return nil, err
	}
	gone, err := s.db.PutRoutingNodes(kinds, processID, rows, remove, calledBy)
	if err != nil {
		return nil, err
	}
	out := make([]domain.RoutingRemoval, 0, len(gone))
	cur := before
	for _, g := range gone {
		next := make([]domain.RoutingNode, 0, len(cur))
		for _, r := range cur {
			if r.CoreNodeName != g.Name || r.Role != g.Role {
				next = append(next, r)
			}
		}
		recipes := domain.RecipeOrphans(presets, positions, positions, cur, next)
		if recipes == nil {
			recipes = []string{}
		}
		styles := g.Styles
		if styles == nil {
			styles = []string{}
		}
		out = append(out, domain.RoutingRemoval{Recipes: recipes, Styles: styles,
			Warning: domain.RoutingRemovalWarning(g.Name, g.Role, recipes, styles)})
		cur = next
	}
	return out, nil
}

// ── The process part set ────────────────────────────────────────────

// ListProcessPayloads is the stored half of the part set — what the sheet that
// edits the list shows, and the only half a write may touch.
func (s *ProcessService) ListProcessPayloads(processID int64) ([]string, error) {
	return s.db.ListProcessPayloads(processID)
}

// ReplaceProcessPayloads sets the stored half to exactly this list.
func (s *ProcessService) ReplaceProcessPayloads(processID int64, codes []string) error {
	return s.db.ReplaceProcessPayloads(processID, codes)
}

// ── Process groups ──────────────────────────────────────────────────

// ListGroups returns all process_groups ordered by name.
func (s *ProcessService) ListGroups() ([]store.ProcessGroup, error) {
	return s.db.ListProcessGroups()
}

// GetGroup returns one process_group by id.
func (s *ProcessService) GetGroup(id int64) (*store.ProcessGroup, error) {
	return s.db.GetProcessGroup(id)
}

// CreateGroup inserts a new process_group and returns the new id.
func (s *ProcessService) CreateGroup(name, description string) (int64, error) {
	return s.db.CreateProcessGroup(name, description)
}

// UpdateGroup modifies a process_group's name and description.
func (s *ProcessService) UpdateGroup(id int64, name, description string) error {
	return s.db.UpdateProcessGroup(id, name, description)
}

// DeleteGroup removes a process_group. Member processes revert to
// Ungrouped via the explicit transactional UPDATE in the store's DeleteGroup
// — foreign_keys is OFF, so the ON DELETE SET NULL FK never fires.
func (s *ProcessService) DeleteGroup(id int64) error {
	return s.db.DeleteProcessGroup(id)
}

// CountGroupMembers returns how many processes are in a group.
func (s *ProcessService) CountGroupMembers(id int64) (int, error) {
	return s.db.CountProcessGroupMembers(id)
}

// ── Process nodes ──────────────────────────────────────────────────

// ListNodes returns every live position, the derived seats left out
// (processes.ListPositions): its readers are pages and pickers.
// PIN: TestBoard_AClaimOnlyBackPosition
func (s *ProcessService) ListNodes() ([]processes.Node, error) {
	return s.db.ListProcessPositions()
}

// ListNodesByProcess returns one process's live positions, the derived seats
// left out, as ListNodes.
func (s *ProcessService) ListNodesByProcess(processID int64) ([]processes.Node, error) {
	return s.db.ListProcessPositionsByProcess(processID)
}

// ListNodesByStation returns nodes assigned to an operator station.
func (s *ProcessService) ListNodesByStation(stationID int64) ([]processes.Node, error) {
	return s.db.ListProcessNodesByStation(stationID)
}

// GetNode returns one process_node by id.
func (s *ProcessService) GetNode(id int64) (*processes.Node, error) {
	return s.db.GetProcessNode(id)
}

// CreateNode inserts a new process_node and returns the new row id: the API's
// create (POST /api/process-nodes). A derived seat of the process at the node
// is adopted, its mark cleared, rather than refused by the one live row per
// process and node (processes.AdoptDerivedNode).
// PIN: TestCreateNode_AdoptsADerivedSeat
func (s *ProcessService) CreateNode(in processes.NodeInput) (int64, error) {
	if id, adopted, err := processes.AdoptDerivedNode(s.db.DB, in); err != nil || adopted {
		return id, err
	}
	return s.db.CreateProcessNode(in)
}

// UpdateNode modifies a process_node.
func (s *ProcessService) UpdateNode(id int64, in processes.NodeInput) error {
	return s.db.UpdateProcessNode(id, in)
}

// SetNodeCurtain writes one node's FG light-curtain interlock settings: the
// toggle, the PLC/tag pointers, and the tag value that allows a release. The
// pointers are trimmed here; the refusals (an enabled interlock needs both
// pointers and an explicit polarity) are the store setter's, the one
// statement that writes these columns. Switching the interlock off keeps the
// pointers and the polarity, so switching it back on is one toggle.
func (s *ProcessService) SetNodeCurtain(nodeID int64, enabled bool, plcName, tagName string, safeValue *bool) error {
	return s.db.SetProcessNodeCurtain(nodeID, enabled,
		strings.TrimSpace(plcName), strings.TrimSpace(tagName), safeValue)
}

// CurtainedNodeNames is, per process id, the names of the nodes whose curtain
// interlock is on, in nodes' order - the process list's at-a-glance column.
// nodes is every live position (ProcessService.ListNodes), the read the list
// shares with StationService.CoreBoardProcesses.
func CurtainedNodeNames(nodes []processes.Node) map[int64][]string {
	out := map[int64][]string{}
	for _, n := range nodes {
		if n.CurtainEnabled {
			out[n.ProcessID] = append(out[n.ProcessID], n.Name)
		}
	}
	return out
}

// DeleteNode removes a process_node row by id.
func (s *ProcessService) DeleteNode(id int64) error {
	return s.db.DeleteProcessNode(id)
}

// ── Process node runtime ──────────────────────────────────────────

// EnsureNodeRuntime returns the runtime row for a process_node,
// inserting a fresh row when none exists yet.
func (s *ProcessService) EnsureNodeRuntime(processNodeID int64) (*processes.RuntimeState, error) {
	return s.db.EnsureProcessNodeRuntime(processNodeID)
}

// ListLinesideBucketsForNode returns every lineside bucket on a node
// (active and stranded), active rows first. Powers the admin "Lineside
// Buckets" page where engineers clear stuck chips.
func (s *ProcessService) ListLinesideBucketsForNode(processNodeID int64) ([]lineside.Bucket, error) {
	return s.db.ListLinesideBuckets(processNodeID)
}

// UpdateNodeRuntimeOrders writes the active and staged order ids on
// the runtime row.
func (s *ProcessService) UpdateNodeRuntimeOrders(processNodeID int64, activeOrderID, stagedOrderID *int64) error {
	return s.db.UpdateProcessNodeRuntimeOrders(processNodeID, activeOrderID, stagedOrderID)
}

// ClearNodeRuntimeOrders drops both order pointers on one node. Named so the
// operator clear reads as the deliberate wipe it is, rather than as a two-column
// write that happens to pass nil twice.
func (s *ProcessService) ClearNodeRuntimeOrders(processNodeID int64) error {
	return s.db.ClearProcessNodeRuntimeOrders(processNodeID)
}

// SetAutoReorderSwitchHMI shows or hides a line's auto-reorder switch on the
// station board.
func (s *ProcessService) SetAutoReorderSwitchHMI(processID int64, allowed bool) error {
	return processes.SetAutoReorderSwitchHMI(s.db.DB, processID, allowed)
}

// AutoReorderSwitch is a line's switch as Processes shows it: the setting, the
// positions a person has switched off, and the last flips.
func (s *ProcessService) AutoReorderSwitch(processID int64) (*domain.AutoReorderSwitch, error) {
	p, err := s.db.GetProcess(processID)
	if err != nil || p == nil {
		return nil, fmt.Errorf("process %d: not found", processID)
	}
	off, positions, err := processes.SwitchedOffPositions(s.db.DB, processID)
	if err != nil {
		return nil, err
	}
	flips, err := processes.ListAutoReorderFlips(s.db.DB, processID, 1)
	if err != nil {
		return nil, err
	}
	sw := &domain.AutoReorderSwitch{Positions: positions, SwitchedOff: off}
	if len(flips) > 0 {
		sw.LastFlip = &flips[0]
	}
	return sw, nil
}
