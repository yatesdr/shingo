package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/scenerow"
	"shingocore/store"
	"shingocore/store/nodes"
)

// GroupSetup is what the group pop-up draws besides the kanban editor and the
// contents, as GET /api/nodegroup/layout answers it. Version is the layout's
// (store.DB.GroupLayoutVersion), which the layout save sends back as was.
type GroupSetup struct {
	Version    string            `json:"version"`
	Group      GroupSettings     `json:"group"`
	Direct     []GroupSetupNode  `json:"direct"`
	Lanes      []GroupSetupLane  `json:"lanes"`
	WaitPoints []string          `json:"wait_points"`
	Map        scenerow.GroupMap `json:"map"`
	Kanban     GroupSetupKanban  `json:"kanban"`
}

// GroupSettings is the group's own settings as stored. An algorithm or
// resolve_around that is "" is unset, and the resolver's default applies.
// Overflow is a plain group's overflow group, by name. GroupSetup leaves the
// three algorithm fields to the www door, which reads them under the
// resolver's keys (binresolver's tests import this package).
type GroupSettings struct {
	ID                int64    `json:"id"`
	Name              string   `json:"name"`
	DisplayName       string   `json:"display_name"`
	Enabled           bool     `json:"enabled"`
	BinTypeMode       string   `json:"bin_type_mode"`
	BinTypeIDs        []int64  `json:"bin_type_ids"`
	StationMode       string   `json:"station_mode"`
	Stations          []string `json:"stations"`
	RetrieveAlgorithm string   `json:"retrieve_algorithm"`
	StoreAlgorithm    string   `json:"store_algorithm"`
	ResolveAround     string   `json:"resolve_around"`
	Overflow          string   `json:"overflow"`
}

// GroupSetupNode is one physical node of the group; Depth is set on a lane's
// slot (0 when it has none).
type GroupSetupNode struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Depth       *int   `json:"depth,omitempty"`
}

// GroupSetupLane is one lane with its slots front to back.
type GroupSetupLane struct {
	ID    int64            `json:"id"`
	Name  string           `json:"name"`
	Slots []GroupSetupNode `json:"slots"`
}

// GroupSetupKanban is the kanban section's title word: "off" for a plain
// group, "no level set" for a kanban with no level, else its level count.
type GroupSetupKanban struct {
	State string `json:"state"`
}

// GroupSetup reads one node group for its pop-up: settings, layout, waiting
// spots, the map's reading of it and the kanban's state.
func (s *NodeService) GroupSetup(groupID int64) (*GroupSetup, error) {
	g, err := s.db.GetNode(groupID)
	if err != nil || g == nil {
		return nil, fmt.Errorf("group %d not found", groupID)
	}
	if g.NodeTypeCode != protocol.NodeClassNGRP {
		return nil, fmt.Errorf("node %s is not a node group", g.Name)
	}
	// The version before the layout it stands for: a save landing between the
	// two reads then leaves a version older than the layout drawn, and the
	// next save is refused rather than written over it.
	version, err := s.db.GroupLayoutVersion(groupID)
	if err != nil {
		return nil, fmt.Errorf("group %s: layout version: %w", g.Name, err)
	}
	tree, err := s.groupTree(g)
	if err != nil {
		return nil, err
	}
	waits := nodes.ParseWaitPoints(s.db.GetNodeProperty(groupID, nodes.PropGroupWaitPoints))
	shape := scenerow.Groups(tree, map[int64][]string{groupID: waits})[groupID]
	scene, err := s.Scene()
	if err != nil {
		return nil, err
	}
	settings, err := s.groupSettings(g)
	if err != nil {
		return nil, err
	}
	kanban, err := s.GetKanban(groupID)
	if err != nil {
		return nil, err
	}
	settings.Overflow = kanban.OverflowDestination
	out := &GroupSetup{
		Version:    version,
		Group:      settings,
		Direct:     []GroupSetupNode{},
		Lanes:      []GroupSetupLane{},
		WaitPoints: append([]string{}, waits...),
		Map:        scene.ReadGroup(shape),
		Kanban:     GroupSetupKanban{State: kanbanState(kanban)},
	}
	byID := make(map[int64]*domain.Node, len(tree))
	for _, n := range tree {
		byID[n.ID] = n
	}
	for _, d := range shape.Direct {
		out.Direct = append(out.Direct, setupNode(byID[d.ID], false))
	}
	for _, l := range shape.Lanes {
		lane := GroupSetupLane{ID: l.ID, Name: l.Name, Slots: []GroupSetupNode{}}
		for _, sl := range l.Slots {
			lane.Slots = append(lane.Slots, setupNode(byID[sl.ID], true))
		}
		out.Lanes = append(out.Lanes, lane)
	}
	return out, nil
}

// groupTree is the group, its children and its lanes' children.
func (s *NodeService) groupTree(g *domain.Node) ([]*domain.Node, error) {
	children, err := s.db.ListChildNodes(g.ID)
	if err != nil {
		return nil, fmt.Errorf("group %s: list children: %w", g.Name, err)
	}
	tree := append([]*domain.Node{g}, children...)
	for _, c := range children {
		if c.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		slots, err := s.db.ListChildNodes(c.ID)
		if err != nil {
			return nil, fmt.Errorf("lane %s: list slots: %w", c.Name, err)
		}
		tree = append(tree, slots...)
	}
	return tree, nil
}

func (s *NodeService) groupSettings(g *domain.Node) (GroupSettings, error) {
	out := GroupSettings{
		ID: g.ID, Name: g.Name, DisplayName: g.DisplayName, Enabled: g.Enabled,
		BinTypeMode: s.db.GetNodeProperty(g.ID, "bin_type_mode"),
		StationMode: s.db.GetNodeProperty(g.ID, "station_mode"),
		BinTypeIDs:  []int64{},
		Stations:    []string{},
	}
	types, err := s.db.ListBinTypesForNode(g.ID)
	if err != nil {
		return out, fmt.Errorf("group %s: bin types: %w", g.Name, err)
	}
	for _, t := range types {
		out.BinTypeIDs = append(out.BinTypeIDs, t.ID)
	}
	stations, err := s.db.ListStationsForNode(g.ID)
	if err != nil {
		return out, fmt.Errorf("group %s: stations: %w", g.Name, err)
	}
	out.Stations = append(out.Stations, stations...)
	return out, nil
}

func setupNode(n *domain.Node, slot bool) GroupSetupNode {
	out := GroupSetupNode{ID: n.ID, Name: n.Name, DisplayName: n.DisplayName}
	if slot {
		d := 0
		if n.Depth != nil {
			d = *n.Depth
		}
		out.Depth = &d
	}
	return out
}

func kanbanState(k *KanbanConfig) string {
	switch {
	case !k.isKanban():
		return "off"
	case len(k.Levels) == 0:
		return "no level set"
	case len(k.Levels) == 1:
		return "1 level"
	default:
		return strconv.Itoa(len(k.Levels)) + " levels"
	}
}

// CheckPlainOverflow is why a group may not overflow into the group named, or
// "" when it may; "" clears the overflow and is never refused. A kanban has
// none (nodes.PropOverflowDestination), the overflow is another node group,
// and then the kanban rules are asked as the save asks them. The write is
// SaveKanban's (KanbanSave.Overflow), with its audit row.
// PIN: TestApiNodeGroupSettings_OverflowIsAPlainGroupsOnly
func (s *NodeService) CheckPlainOverflow(groupID int64, name string) (string, error) {
	k, err := s.GetKanban(groupID)
	if err != nil {
		return "", err
	}
	if k.isKanban() {
		return "A kanban has no overflow.", nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	target, err := s.db.GetNodeByName(name)
	if err != nil || target == nil || target.NodeTypeCode != protocol.NodeClassNGRP {
		return name + " is not a node group.", nil
	}
	if target.ID == groupID {
		return "A group cannot overflow into itself.", nil
	}
	chk, err := s.CheckKanbanSettings(groupID, KanbanSettings{OverflowDestination: name})
	if err != nil {
		return "", err
	}
	if err := chk.Err(); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

// Scene is the synced scene, indexed for the map's readings.
func (s *NodeService) Scene() (*scenerow.Scene, error) {
	points, err := s.db.ListScenePoints()
	if err != nil {
		return nil, fmt.Errorf("scene points: %w", err)
	}
	edges, err := s.db.ListSceneEdges()
	if err != nil {
		return nil, fmt.Errorf("scene edges: %w", err)
	}
	return scenerow.New(points, edges), nil
}

// GroupMapMarks is each group's card mark for the Nodes page (scenerow
// GroupMap.Mark), from the node list and scene points the page already read.
func (s *NodeService) GroupMapMarks(all []*domain.Node, points []*domain.ScenePoint) (map[int64]string, error) {
	edges, err := s.db.ListSceneEdges()
	if err != nil {
		return nil, fmt.Errorf("scene edges: %w", err)
	}
	props, err := s.db.ListNodePropertiesByKeys(nodes.PropGroupWaitPoints)
	if err != nil {
		return nil, fmt.Errorf("waiting spots: %w", err)
	}
	waits := make(map[int64][]string, len(props))
	for _, p := range props {
		waits[p.NodeID] = nodes.ParseWaitPoints(p.Value)
	}
	return scenerow.New(points, edges).Marks(scenerow.Groups(all, waits)), nil
}

// WaitSpotLane is a lane as a waiting-spot ask proposes it: its name and its
// slots front to back.
type WaitSpotLane struct {
	ID    int64   `json:"id"`
	Name  string  `json:"name"`
	Slots []int64 `json:"slots"`
}

// WaitSpots is the waiting-spot picker's answer: whether a scene is synced,
// the first lane's way in (the point the picker ranks from), and every
// candidate point with the reason it is greyed, if any.
type WaitSpots struct {
	Synced bool                 `json:"synced"`
	WayIn  string               `json:"way_in"`
	Rows   []scenerow.Candidate `json:"rows"`
}

// WaitSpotCandidates answers the picker for group groupID with picked already
// chosen, for the lanes proposed, or the group's stored lanes when proposed
// is nil.
func (s *NodeService) WaitSpotCandidates(groupID int64, picked []string, proposed []WaitSpotLane) (*WaitSpots, error) {
	scene, mouths, err := s.groupMouths(groupID, proposed)
	if err != nil {
		return nil, err
	}
	out := &WaitSpots{Synced: scene.Synced(), Rows: scene.Candidates(mouths, picked)}
	for _, m := range mouths {
		if m.WayIn != "" {
			out.WayIn = m.WayIn
			break
		}
	}
	return out, nil
}

// CheckWaitPoints is the waiting-spot rules' refusal of picked for group
// groupID's lanes as proposed, or its stored lanes when proposed is nil
// (scenerow Scene.Check); none with no scene synced.
func (s *NodeService) CheckWaitPoints(groupID int64, picked []string, proposed []WaitSpotLane) ([]scenerow.SpotRefusal, error) {
	scene, mouths, err := s.groupMouths(groupID, proposed)
	if err != nil {
		return nil, err
	}
	return scene.Check(mouths, picked), nil
}

// groupMouths is the scene and each lane's way in and path, for the lanes
// proposed or, when proposed is nil, the group's stored lanes.
func (s *NodeService) groupMouths(groupID int64, proposed []WaitSpotLane) (*scenerow.Scene, []scenerow.LaneMouth, error) {
	scene, err := s.Scene()
	if err != nil {
		return nil, nil, err
	}
	var lanes []scenerow.Lane
	if proposed == nil {
		g, err := s.db.GetNode(groupID)
		if err != nil || g == nil {
			return nil, nil, fmt.Errorf("group %d not found", groupID)
		}
		tree, err := s.groupTree(g)
		if err != nil {
			return nil, nil, err
		}
		lanes = scenerow.Groups(tree, nil)[groupID].Lanes
	} else {
		for _, p := range proposed {
			l := scenerow.Lane{ID: p.ID, Name: p.Name}
			for _, id := range p.Slots {
				n, err := s.db.GetNode(id)
				if err != nil || n == nil {
					return nil, nil, fmt.Errorf("node %d not found", id)
				}
				l.Slots = append(l.Slots, scenerow.Slot{ID: n.ID, Name: n.Name})
			}
			lanes = append(lanes, l)
		}
	}
	return scene, scene.ReadGroup(scenerow.Group{Lanes: lanes}).Mouths(), nil
}

// CheckOneLaneOneTypeWith asks a group's bin-type save, before it writes,
// whether it keeps the one-lane rule (store.ErrOneLaneOneType: a group that
// is one lane holds one bin type). mode and ids are what the save would
// leave; any mode but "specific" leaves the group no rows of its own.
// PIN: TestApiNodeGroupSettings_AOneLaneGroupKeepsOneBinType
func (s *NodeService) CheckOneLaneOneTypeWith(groupID int64, mode string, ids []int64) error {
	if mode != "specific" {
		ids = nil
	}
	return s.db.CheckOneLaneOneTypeWith(groupID, ids)
}

// IsOneLaneOneType reports whether err is the one-lane rule's refusal, so an
// HTTP layer can answer 409 in its words: they name the lane and what it takes
// or holds.
func IsOneLaneOneType(err error) bool { return errors.Is(err, store.ErrOneLaneOneType) }
