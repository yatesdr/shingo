package www

import (
	"encoding/json"
	"log"
	"sort"
	"strconv"
	"strings"

	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/service"
)

// nodesPageDataAdapter composes NodeService + BinService so getNodesPageData
// can stay independent of *engine.Engine while we phase out the engine's
// store passthroughs. robots is the engine's in-memory fleet
// snapshot (GetAllCachedRobots): no query.
type nodesPageDataAdapter struct {
	ns     *service.NodeService
	bs     *service.BinService
	robots func() []fleet.RobotStatus
}

func (a *nodesPageDataAdapter) ListNodes() ([]*domain.Node, error) { return a.ns.ListNodes() }
func (a *nodesPageDataAdapter) CountBinsByAllNodes() (map[int64]int, error) {
	return a.bs.CountBinsByAllNodes()
}
func (a *nodesPageDataAdapter) NodeTileStates() (map[int64]domain.NodeTileState, error) {
	return a.ns.NodeTileStates()
}
func (a *nodesPageDataAdapter) ListScenePoints() ([]*domain.ScenePoint, error) {
	return a.ns.ListScenePoints()
}
func (a *nodesPageDataAdapter) ListBinTypes() ([]*domain.BinType, error) { return a.bs.ListBinTypes() }
func (a *nodesPageDataAdapter) GroupsWithWaitingSpots() (map[int64]bool, error) {
	return a.ns.GroupsWithWaitingSpots()
}
func (a *nodesPageDataAdapter) ListEdges() ([]domain.RegistryEdge, error) { return a.ns.ListEdges() }
func (a *nodesPageDataAdapter) GroupMapMarks(all []*domain.Node, points []*domain.ScenePoint) (map[int64]string, error) {
	return a.ns.GroupMapMarks(all, points)
}
func (a *nodesPageDataAdapter) CachedRobots() []fleet.RobotStatus {
	if a.robots == nil {
		return nil
	}
	return a.robots()
}

// nodesPageDataStore is the narrow read surface getNodesPageData needs.
// nodesPageDataAdapter satisfies this; *engine.Engine no longer does
// (the underlying queries are NodeService /
// BinService and dropped the corresponding passthroughs).
type nodesPageDataStore interface {
	ListNodes() ([]*domain.Node, error)
	CountBinsByAllNodes() (map[int64]int, error)
	NodeTileStates() (map[int64]domain.NodeTileState, error)
	ListScenePoints() ([]*domain.ScenePoint, error)
	ListBinTypes() ([]*domain.BinType, error)
	ListEdges() ([]domain.RegistryEdge, error)
	GroupsWithWaitingSpots() (map[int64]bool, error)
	GroupMapMarks(all []*domain.Node, points []*domain.ScenePoint) (map[int64]string, error)
	CachedRobots() []fleet.RobotStatus
}

// nodeSceneInfo holds parsed scene data for a node location.
type nodeSceneInfo struct {
	PointName string
	Tasks     string
	BoundMap  string
}

// nodeRobots is what a node tile says about the robots standing on it.
type nodeRobots struct {
	// Label is the tile's marker: the robot, or the first one and a count.
	Label string
	// Title names every robot and whether its deck holds a bin.
	Title string
}

// nodesPageData aggregates all data needed to render the nodes page.
type nodesPageData struct {
	Nodes      []*domain.Node
	Counts     map[int64]int
	TileStates map[int64]domain.NodeTileState
	// WaitingSpots is the groups that have a waiting spot: a lane can be added
	// only to one of them.
	WaitingSpots map[int64]bool
	Zones        []string
	NodeLabels   map[string]string
	NodeInfo     map[string]*nodeSceneInfo
	MapGroups    map[string][]*domain.ScenePoint
	BinTypes     []*domain.BinType
	Edges        []domain.RegistryEdge
	ChildCounts  map[int64]int
	Depths       map[int64]int
	RobotsAt     map[int64]nodeRobots
	// MapMarks is each group card's map mark (service.GroupMapMarks): "row",
	// "differs" or "spot-missing"; a group with none is absent.
	MapMarks map[int64]string
}

// getNodesPageData assembles all data for the nodes page.
func getNodesPageData(db nodesPageDataStore) (*nodesPageData, error) {
	all, err := db.ListNodes()
	if err != nil {
		log.Printf("nodes page: list nodes: %v", err)
		return &nodesPageData{}, err
	}
	// _TRANSIT is where a bin is booked while it rides a robot: bookkeeping,
	// not a place on the floor, and nothing on this page can be done with it.
	// The Bins page shows what is in transit.
	nodes := make([]*domain.Node, 0, len(all))
	for _, n := range all {
		if n.Name != domain.TransitNodeName {
			nodes = append(nodes, n)
		}
	}

	counts, err := db.CountBinsByAllNodes()
	if err != nil {
		log.Printf("nodes page: count bins: %v", err)
	}
	if counts == nil {
		counts = make(map[int64]int, len(nodes))
	}
	tileStates := loadTileStates(db, len(nodes))
	waitingSpots := loadWaitingSpots(db)
	zoneSet := map[string]bool{}
	for _, n := range nodes {
		if n.Zone != "" {
			zoneSet[n.Zone] = true
		}
		if _, ok := tileStates[n.ID]; !ok {
			tileStates[n.ID] = domain.NodeTileState{}
		}
	}
	zones := make([]string, 0, len(zoneSet))
	for z := range zoneSet {
		zones = append(zones, z)
	}

	scenePoints, err := db.ListScenePoints()
	if err != nil {
		log.Printf("nodes page: list scene points: %v", err)
	}
	nodeLabels := make(map[string]string)
	nodeInfo := make(map[string]*nodeSceneInfo)
	mapGroups := make(map[string][]*domain.ScenePoint)
	for _, sp := range scenePoints {
		if sp.ClassName == "GeneralLocation" {
			nodeLabels[sp.InstanceName] = sp.Label
			info := &nodeSceneInfo{PointName: sp.PointName}
			var props []sceneProperty
			if err := json.Unmarshal([]byte(sp.PropertiesJSON), &props); err == nil {
				if v, ok := findSceneProperty(props, "bindRobotMap"); ok {
					info.BoundMap = v
				}
			}
			info.Tasks = joinBinTaskNames(sp.BinTasks())
			nodeInfo[sp.InstanceName] = info
		} else {
			mapGroups[sp.ClassName] = append(mapGroups[sp.ClassName], sp)
		}
	}

	// An empty list, never nil: the page marshals both into data- attributes,
	// and nil reads as null where the page means "none" (a fresh Core with no
	// Edge enrolled; TestGetNodesPageData_NoEdgeAndNoBinTypeAreEmptyLists).
	binTypes, err := db.ListBinTypes()
	if err != nil {
		log.Printf("nodes page: list bin types: %v", err)
	}
	if binTypes == nil {
		binTypes = []*domain.BinType{}
	}
	edges, err := db.ListEdges()
	if err != nil {
		log.Printf("nodes page: list edges: %v", err)
	}
	if edges == nil {
		edges = []domain.RegistryEdge{}
	}

	// Depth comes off the node row ListNodes already read. It was one
	// GetSlotDepth query per child node — SELECT depth FROM nodes WHERE id=$1,
	// the same column, and most of the page's queries at a plant.
	// NULL reads as 0, as GetSlotDepth reported it.
	childCounts := make(map[int64]int)
	depths := make(map[int64]int)
	for _, n := range nodes {
		if n.ParentID != nil {
			childCounts[*n.ParentID]++
			d := 0
			if n.Depth != nil {
				d = *n.Depth
			}
			depths[n.ID] = d
		}
	}

	return &nodesPageData{
		Nodes:        nodes,
		Counts:       counts,
		TileStates:   tileStates,
		WaitingSpots: waitingSpots,
		Zones:        zones,
		NodeLabels:   nodeLabels,
		NodeInfo:     nodeInfo,
		MapGroups:    mapGroups,
		BinTypes:     binTypes,
		Edges:        edges,
		ChildCounts:  childCounts,
		Depths:       depths,
		RobotsAt:     robotsAtNodes(db.CachedRobots(), nodes, scenePoints),
		MapMarks:     loadMapMarks(db, all, scenePoints),
	}, nil
}

// robotsAtNodes places each connected robot on the node its CurrentStation
// names, from the node list and scene points the page already read: no query.
// It resolves as service.resolvePoint does: the node's own name first (the
// simulator reports node names), then the scene alias (a GeneralLocation whose
// point_name is what the robot reports and whose instance_name is the node);
// an alias naming more than one node is skipped, and so are synthetic nodes. A
// DISABLED node still shows its robot: this says where the robot is, not where
// a bin may be put. CurrentStation is empty while a robot is between points, so
// a robot that moved on is not left on the node it last passed; a disconnected
// robot's position is stale and is not drawn.
func robotsAtNodes(robots []fleet.RobotStatus, nodes []*domain.Node, points []*domain.ScenePoint) map[int64]nodeRobots {
	out := map[int64]nodeRobots{}
	if len(robots) == 0 {
		return out
	}
	byName := make(map[string]*domain.Node, len(nodes))
	for _, n := range nodes {
		byName[n.Name] = n
	}
	alias := map[string][]string{}
	for _, sp := range points {
		if sp.ClassName != "GeneralLocation" || sp.PointName == "" || sp.InstanceName == "" {
			continue
		}
		dup := false
		for _, s := range alias[sp.PointName] {
			dup = dup || s == sp.InstanceName
		}
		if !dup {
			alias[sp.PointName] = append(alias[sp.PointName], sp.InstanceName)
		}
	}
	place := func(point string) *domain.Node {
		if n := byName[point]; n != nil && !n.IsSynthetic {
			return n
		}
		if s := alias[point]; len(s) == 1 {
			if n := byName[s[0]]; n != nil && !n.IsSynthetic {
				return n
			}
		}
		return nil
	}

	type here struct {
		id       string
		carrying bool
	}
	at := map[int64][]here{}
	for _, r := range robots {
		point := strings.TrimSpace(r.CurrentStation)
		if !r.Connected || point == "" {
			continue
		}
		n := place(point)
		if n == nil {
			continue
		}
		carrying, ok := service.RobotCarryingBin(r)
		at[n.ID] = append(at[n.ID], here{id: r.VehicleID, carrying: carrying && ok})
	}
	for id, hs := range at {
		sort.Slice(hs, func(i, j int) bool { return hs[i].id < hs[j].id })
		names := make([]string, len(hs))
		for i, h := range hs {
			names[i] = h.id
			if h.carrying {
				names[i] += " (carrying a bin)"
			}
		}
		label := hs[0].id
		if len(hs) > 1 {
			label += " +" + strconv.Itoa(len(hs)-1)
		}
		out[id] = nodeRobots{Label: label, Title: "At this node: " + strings.Join(names, ", ")}
	}
	return out
}

// sceneProperty is a minimal representation for parsing scene point properties.
type sceneProperty struct {
	Key         string `json:"key"`
	StringValue string `json:"stringValue,omitempty"`
}

func findSceneProperty(props []sceneProperty, key string) (string, bool) {
	for _, p := range props {
		if p.Key == key {
			return p.StringValue, true
		}
	}
	return "", false
}

// joinBinTaskNames is a location's binTask keys as the Nodes page shows them:
// [JackLoad, JackUnload, Wait] → "JackLoad, JackUnload, Wait".
func joinBinTaskNames(tasks []domain.SceneBinTask) string {
	names := make([]string, len(tasks))
	for i, t := range tasks {
		names[i] = t.Name
	}
	return strings.Join(names, ", ")
}

// loadTileStates is the tiles' state, empty (never nil) when the read fails: a
// page with plain tiles is better than no page.
func loadTileStates(db nodesPageDataStore, n int) map[int64]domain.NodeTileState {
	tileStates, err := db.NodeTileStates()
	if err != nil {
		log.Printf("nodes page: tile states: %v", err)
	}
	if tileStates == nil {
		tileStates = make(map[int64]domain.NodeTileState, n)
	}
	return tileStates
}

// loadWaitingSpots is the groups a lane can be added to. A failed read leaves it
// empty, so every group offers its waiting spots instead of "+ Add lane": the
// store would refuse a lane the page cannot vouch for anyway.
func loadWaitingSpots(db nodesPageDataStore) map[int64]bool {
	spots, err := db.GroupsWithWaitingSpots()
	if err != nil {
		log.Printf("nodes page: groups with waiting spots: %v", err)
	}
	return spots
}

// loadMapMarks is each group card's map mark, read on every page load (a scene
// sync redirects here, so a sync's marks show at once). A failed read leaves
// every card unmarked: the pop-up still reads the map when opened.
func loadMapMarks(db nodesPageDataStore, all []*domain.Node, points []*domain.ScenePoint) map[int64]string {
	marks, err := db.GroupMapMarks(all, points)
	if err != nil {
		log.Printf("nodes page: group map marks: %v", err)
	}
	if marks == nil {
		marks = map[int64]string{}
	}
	return marks
}
