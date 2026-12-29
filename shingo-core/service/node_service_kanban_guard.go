package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/bins"
)

// The holds-bins guard. Three edits change what a kanban's residents mean,
// safe on an empty group and questionable on a full one:
//
//	reserve (strict) the carriers standing there stop being visible to every
//	                 process that is not on the list — including ones already
//	                 looking for them
//	narrow supports  the same, for exactly the processes just dropped
//	narrow types     a resident whose carrier type was just disallowed is now
//	                 standing somewhere it may not stand
//
// Unlike the save-time rules (node_service_kanban_validate.go), which read
// configuration, this reads the floor, and fires on the transition, not the
// state. It refuses, naming the carriers, and a confirm carries force back:
// the operator may know better, but must not find out afterwards. A carrier
// can arrive between the check and the write; locking the group for a modal
// would be worse.

// KanbanGuard is what a guard says about a pending change: the floor, for the
// holds-bins guard; the kanbans' sources, for CheckLanesRemovedChange.
type KanbanGuard struct {
	// Blocked is the human sentence, empty when nothing is in the way.
	Blocked string `json:"blocked,omitempty"`
	// Drain names live orders that were already sourcing from this group when
	// it was reserved. Reported, never blocking — see checkStrictDrain.
	Drain []string `json:"drain,omitempty"`
	// Kanbans names, for a removal of lanes, the kanbans that name one of
	// them as a source (CheckLanesRemovedChange).
	Kanbans []string `json:"kanbans,omitempty"`
}

// residents returns the carriers standing on a kanban's slots, its own
// positions and its lanes' slots (store.DB.ListKanbanSlots).
// PIN: TestKanbanGuard_ALaneKanbansCarts
func (s *NodeService) residents(groupNodeID int64) ([]*bins.Bin, error) {
	slots, err := s.db.ListKanbanSlots(groupNodeID)
	if err != nil {
		return nil, fmt.Errorf("read slots of group %d: %w", groupNodeID, err)
	}
	if len(slots) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(slots))
	for i, c := range slots {
		ids[i] = c.ID
	}
	return s.db.ListBinsByNodes(ids)
}

func binLabels(bs []*bins.Bin) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		if b.Label != "" {
			out = append(out, b.Label)
		} else {
			out = append(out, fmt.Sprintf("bin %d", b.ID))
		}
	}
	return out
}

// CheckKanbanSettingsChange runs the guard for the settings transition
// that changes what residents mean: turning the reserve on.
//
// It compares against what is stored, so a save that leaves the switch where it
// was asks nothing: only the EDGE trips the guard.
func (s *NodeService) CheckKanbanSettingsChange(groupNodeID int64, set KanbanSettings, force bool) (KanbanGuard, error) {
	var g KanbanGuard
	before, err := s.GetKanban(groupNodeID)
	if err != nil {
		return g, err
	}
	if before.StrictSourcing || !set.StrictSourcing {
		return g, nil
	}

	// The drain report is computed even under force, and even when the carrier
	// check passes: it is the one thing here that is about orders rather than
	// carriers, and an operator reserving a group wants to know who is already
	// on their way to it regardless of what is standing there.
	drain, err := s.checkStrictDrain(groupNodeID)
	if err != nil {
		return g, err
	}
	g.Drain = drain
	if force {
		return g, nil
	}

	held, err := s.residents(groupNodeID)
	if err != nil {
		return g, err
	}
	if len(held) == 0 {
		return g, nil
	}
	group, err := s.db.GetNode(groupNodeID)
	if err != nil {
		return g, err
	}
	g.Blocked = fmt.Sprintf("%s still holds %s — reserving the group hides %s from every process not on the list",
		group.Name, strings.Join(binLabels(held), ", "), plural(len(held), "it", "them"))
	return g, nil
}

// CheckKanbanSupportsChange runs the guard when the supported set
// NARROWS.
//
// Only on narrowing. Adding a process gives more people access to what is
// standing there, which strands nobody; removing one takes it away from a
// process that may be mid-order for exactly those carriers.
func (s *NodeService) CheckKanbanSupportsChange(groupNodeID int64, processNodeIDs []int64, force bool) (KanbanGuard, error) {
	var g KanbanGuard
	if force {
		return g, nil
	}
	before, err := s.GetKanban(groupNodeID)
	if err != nil {
		return g, err
	}
	keeping := make(map[int64]bool, len(processNodeIDs))
	for _, id := range processNodeIDs {
		keeping[id] = true
	}
	var dropped []string
	for _, sup := range before.Supports {
		if !keeping[sup.ProcessNodeID] {
			dropped = append(dropped, sup.ProcessNodeName)
		}
	}
	if len(dropped) == 0 {
		return g, nil
	}
	held, err := s.residents(groupNodeID)
	if err != nil || len(held) == 0 {
		return g, err
	}
	group, err := s.db.GetNode(groupNodeID)
	if err != nil {
		return g, err
	}
	g.Blocked = fmt.Sprintf("%s still holds %s — dropping %s stops %s reaching what is standing there",
		group.Name, strings.Join(binLabels(held), ", "), strings.Join(dropped, ", "),
		plural(len(dropped), "it", "them"))
	return g, nil
}

// CheckKanbanTypesChange runs the guard when a group's allowed carrier types
// narrow, scoped to the carriers affected: dropping one type from a group
// holding four kinds strands that type's carriers and no others, and a
// refusal reciting every resident would be forced past unread. keeping is the
// type-id set the save would leave; an empty set means "no restriction", the
// resolver's own reading, so it strands nothing.
func (s *NodeService) CheckKanbanTypesChange(groupNodeID int64, keeping []int64, force bool) (KanbanGuard, error) {
	var g KanbanGuard
	if force || len(keeping) == 0 {
		return g, nil
	}
	allowed := make(map[int64]bool, len(keeping))
	for _, id := range keeping {
		allowed[id] = true
	}
	held, err := s.residents(groupNodeID)
	if err != nil || len(held) == 0 {
		return g, err
	}
	var stranded []*bins.Bin
	for _, b := range held {
		if !allowed[b.BinTypeID] {
			stranded = append(stranded, b)
		}
	}
	if len(stranded) == 0 {
		return g, nil
	}
	group, err := s.db.GetNode(groupNodeID)
	if err != nil {
		return g, err
	}
	g.Blocked = fmt.Sprintf("%s holds %s, whose carrier type this change disallows — %s would be standing somewhere %s may not stand",
		group.Name, strings.Join(binLabels(stranded), ", "),
		plural(len(stranded), "it", "they"), plural(len(stranded), "it", "they"))
	return g, nil
}

// checkStrictDrain names the orders already sourcing from this group when the
// reserve goes up. It reports and does not block: the fence does not reach
// back to cancel admitted orders, so the operator is told in advance that
// they may still take carriers. Pre-dispatch states only, the set
// ListActiveBySourceRef answers: an order past dispatch has its carrier. An
// order sources from the group or any node below it, a lane or its slot.
// PIN: TestKanbanGuard_StrictOnReportsDrain, TestKanbanGuard_ALaneKanbansCarts
func (s *NodeService) checkStrictDrain(groupNodeID int64) ([]string, error) {
	group, err := s.db.GetNode(groupNodeID)
	if err != nil {
		return nil, err
	}
	names := []string{group.Name}
	below, err := s.db.ListNodesBelow(groupNodeID)
	if err != nil {
		return nil, fmt.Errorf("read the nodes below %s: %w", group.Name, err)
	}
	for _, c := range below {
		names = append(names, c.Name)
	}
	live, err := s.db.ListActiveOrdersBySourceRef(names)
	if err != nil {
		return nil, fmt.Errorf("read orders sourcing from %s: %w", group.Name, err)
	}
	out := make([]string, 0, len(live))
	for _, o := range live {
		out = append(out, fmt.Sprintf("order %d (%s, from %s)", o.ID, o.Status, o.SourceNode))
	}
	return out, nil
}

// ErrLaneSourced is a delete refused because a kanban names a lane it would
// remove as a source, at a door with no confirm to carry force back.
var ErrLaneSourced = errors.New("a kanban names the lane as a source")

// LaneSourcedError is ErrLaneSourced with the guard's words.
type LaneSourcedError struct{ Guard KanbanGuard }

func (e *LaneSourcedError) Error() string { return e.Guard.Blocked }

func (e *LaneSourcedError) Unwrap() error { return ErrLaneSourced }

// CheckLanesRemovedChange runs the guard when a save removes lanes: a lane a
// kanban names as a source leaves the kanban's sources with it (kanban_sources
// cascades on the lane's delete), and the kanban's keeper stops pulling from
// it. Unless force, Blocked names the lanes and the kanbans, and Kanbans lists
// the kanbans by name. It reads the stored sources through the pool, so a
// caller inside the removing transaction still sees the rows its delete
// cascades.
// PIN: TestApiWriteGroupLayout_TheSaveAndItsRefusals
func (s *NodeService) CheckLanesRemovedChange(laneIDs []int64, force bool) (KanbanGuard, error) {
	return lanesSourcedGuard(s.db, laneIDs, force)
}

// CheckNodeDeleteChange is CheckLanesRemovedChange for a node's delete: the
// lanes it removes are the node itself when it is a lane, and the lanes below
// it when it is a group (nodes.DeleteGroup deletes them).
// PIN: TestGroupDeleteDoors_ALaneAKanbanNamesAsASource
func (s *NodeService) CheckNodeDeleteChange(nodeID int64, force bool) (KanbanGuard, error) {
	if force {
		return KanbanGuard{}, nil
	}
	lanes, err := lanesGoingWith(s.db, nodeID)
	if err != nil {
		return KanbanGuard{}, err
	}
	return lanesSourcedGuard(s.db, lanes, false)
}

// lanesGoingWith is the lanes a delete of nodeID removes: itself when a lane,
// the lanes below it when a group, else none.
func lanesGoingWith(db *store.DB, nodeID int64) ([]int64, error) {
	n, err := db.GetNode(nodeID)
	if err != nil || n == nil {
		return nil, err
	}
	switch n.NodeTypeCode {
	case protocol.NodeClassLANE:
		return []int64{n.ID}, nil
	case protocol.NodeClassNGRP:
		below, err := db.ListNodesBelow(nodeID)
		if err != nil {
			return nil, fmt.Errorf("read the nodes below %s: %w", n.Name, err)
		}
		var lanes []int64
		for _, c := range below {
			if c.NodeTypeCode == protocol.NodeClassLANE {
				lanes = append(lanes, c.ID)
			}
		}
		return lanes, nil
	}
	return nil, nil
}

// lanesSourcedGuard is the guard over laneIDs: nothing under force or when no
// kanban names one of them as a source.
func lanesSourcedGuard(db *store.DB, laneIDs []int64, force bool) (KanbanGuard, error) {
	var g KanbanGuard
	if force || len(laneIDs) == 0 {
		return g, nil
	}
	named, err := db.ListKanbansSourcingFrom(laneIDs)
	if err != nil || len(named) == 0 {
		return g, err
	}
	var lanes []string
	for _, n := range named {
		if !slices.Contains(g.Kanbans, n.Kanban) {
			g.Kanbans = append(g.Kanbans, n.Kanban)
		}
		if !slices.Contains(lanes, n.Source) {
			lanes = append(lanes, n.Source)
		}
	}
	slices.Sort(lanes)
	g.Blocked = fmt.Sprintf("%s %s %s of %s %s: removing %s drops %s.",
		plural(len(lanes), "Lane", "Lanes"), strings.Join(lanes, ", "),
		plural(len(lanes), "is a source", "are sources"),
		plural(len(g.Kanbans), "kanban", "kanbans"), strings.Join(g.Kanbans, ", "),
		plural(len(lanes), "it", "them"), plural(len(lanes), "that source", "those sources"))
	return g, nil
}
