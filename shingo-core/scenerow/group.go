package scenerow

import (
	"sort"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
)

// Slot is a group's slot as a reading names it.
type Slot struct {
	ID   int64
	Name string
}

// Lane is one of a group's lanes, its slots front to back as stored.
type Lane struct {
	ID    int64
	Name  string
	Slots []Slot
}

// Group is a node group as the map reads it: its direct slots, its lanes and
// its stored waiting spots.
type Group struct {
	Direct     []Slot
	Lanes      []Lane
	WaitPoints []string
}

// Suggest is the lane the map would make of a group's direct slots: its way in
// and the slots front to back.
type Suggest struct {
	WayIn string  `json:"way_in"`
	Slots []int64 `json:"slots"`
}

// LaneMap is what the map says about one stored lane. WayIn and Path are empty
// when the map cannot read the lane's slots as a row; Differs is set only when
// the map reads them definitely as something other than the stored row.
type LaneMap struct {
	LaneID  int64    `json:"lane_id"`
	WayIn   string   `json:"way_in"`
	Path    []string `json:"path"`
	Differs bool     `json:"differs"`
}

// GroupMap is the map's reading of a whole group, as GET /api/nodegroup/layout
// answers it: one sentence (Line), the lane it suggests for the direct slots,
// each stored lane's reading, the stored waiting spots the synced scene does
// not hold, and those it holds that no route joins to a lane's way in
// (Scene.noRoute; marked, never refused).
// PIN: TestReadGroup_MarksAWaitingSpotWithNoRouteToTheWayIn
type GroupMap struct {
	Synced       bool      `json:"synced"`
	Line         string    `json:"line"`
	Suggest      *Suggest  `json:"suggest"`
	Lanes        []LaneMap `json:"lanes"`
	SpotsMissing []string  `json:"spots_missing"`
	SpotsNoRoute []string  `json:"spots_no_route"`
	// Mark is the group card's one word (mark), "" when none applies: the GET
	// answers it and the Nodes page reads it (Scene.Marks), one rule for both.
	Mark string `json:"mark"`
	// mouths is each stored lane for the waiting-spot rules.
	mouths []LaneMouth
}

// The group card's map marks (GroupMap.Mark), worst first: a stored waiting
// spot the synced scene does not hold, one with no route to a lane's way in,
// a lane the map reads differently, a group with no lane whose direct slots
// the map reads as a row. Each has a badge on the card (MAP_MARKS).
// PIN: TestMark_EveryKindHasACardBadge
const (
	MarkSpotMissing = "spot-missing"
	MarkSpotNoRoute = "spot-no-route"
	MarkDiffers     = "differs"
	MarkRow         = "row"
)

// mark is the one word the group card shows, the worst that applies, or "".
// PIN: TestMark_TheWorstWins
func (m GroupMap) mark() string {
	if len(m.SpotsMissing) > 0 {
		return MarkSpotMissing
	}
	if len(m.SpotsNoRoute) > 0 {
		return MarkSpotNoRoute
	}
	for _, l := range m.Lanes {
		if l.Differs {
			return MarkDiffers
		}
	}
	if m.Suggest != nil && len(m.Lanes) == 0 {
		return MarkRow
	}
	return ""
}

// Mouths is each stored lane's way in and path, for Candidates and Check.
func (m GroupMap) Mouths() []LaneMouth { return m.mouths }

// ReadGroup reads every stored lane and the direct slots of g. The map never
// moves a lane: it suggests one, and marks a stored lane it disagrees with.
// PIN: TestReadGroup_SuggestsARowAndMarksALaneTheMapDisagreesWith
func (s *Scene) ReadGroup(g Group) GroupMap {
	m := GroupMap{Synced: s.Synced(), Lanes: []LaneMap{}, SpotsMissing: []string{}, SpotsNoRoute: []string{}}
	if !m.Synced {
		m.Line = "Sync the map to check the layout."
		for _, l := range g.Lanes {
			m.Lanes = append(m.Lanes, LaneMap{LaneID: l.ID, Path: []string{}})
			m.mouths = append(m.mouths, LaneMouth{Lane: l.Name})
		}
		m.Mark = m.mark()
		return m
	}
	for _, p := range g.WaitPoints {
		if !s.Known(p) {
			m.SpotsMissing = append(m.SpotsMissing, p)
		}
	}
	var differs, unread string
	for _, l := range g.Lanes {
		lm := LaneMap{LaneID: l.ID, Path: []string{}}
		mouth := LaneMouth{Lane: l.Name}
		if len(l.Slots) > 0 {
			r := s.Read(names(l.Slots))
			mouth = MouthOf(l.Name, r)
			if r.Shape == Row {
				lm.WayIn, lm.Path = r.WayIn, r.Path
			}
			lm.Differs = r.Definite() && !(r.Shape == Row && same(r.Order, names(l.Slots)))
			switch {
			case lm.Differs && differs == "":
				differs = differsLine(l.Name, r)
			case !r.Definite() && unread == "":
				unread = r.Line
			}
		}
		m.Lanes = append(m.Lanes, lm)
		m.mouths = append(m.mouths, mouth)
	}
	direct := ""
	if len(g.Direct) > 0 {
		r := s.Read(names(g.Direct))
		direct = r.Line
		switch {
		case r.Shape == Row && len(r.Order) > 1:
			m.Suggest = &Suggest{WayIn: r.WayIn, Slots: idsInOrder(g.Direct, r.Order)}
		case r.Shape == Row:
			direct = separateLine(1)
		}
	}
	m.SpotsNoRoute = s.noRoute(m.mouths, g.WaitPoints)
	m.Line = firstOf(differs, unread, direct, agreeLine(m.Lanes))
	m.Mark = m.mark()
	return m
}

func differsLine(lane string, r Reading) string {
	if r.Shape == Row {
		return "The map shows " + lane + "'s slots in another order, front " + r.Order[0] + "."
	}
	return "The map differs from " + lane + ": " + strings.ToLower(r.Line[:1]) + r.Line[1:]
}

func agreeLine(lanes []LaneMap) string {
	if len(lanes) == 1 && lanes[0].WayIn != "" {
		return "Entered from " + lanes[0].WayIn + "."
	}
	for _, l := range lanes {
		if l.WayIn == "" {
			return ""
		}
	}
	if len(lanes) > 1 {
		return "The map agrees with every lane."
	}
	return ""
}

func firstOf(lines ...string) string {
	for _, l := range lines {
		if l != "" {
			return l
		}
	}
	return ""
}

func names(slots []Slot) []string {
	out := make([]string, len(slots))
	for i, s := range slots {
		out[i] = s.Name
	}
	return out
}

func idsInOrder(slots []Slot, order []string) []int64 {
	byName := make(map[string]int64, len(slots))
	for _, s := range slots {
		byName[s.Name] = s.ID
	}
	out := make([]int64, len(order))
	for i, n := range order {
		out[i] = byName[n]
	}
	return out
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Groups gathers every node group in all as ReadGroup takes it: its physical
// direct children, its lanes with their slots front to back (a slot with no
// depth behind the rest, then by id, as ListLaneSlots should order them), and
// its waiting spots from waits, keyed by group id.
func Groups(all []*domain.Node, waits map[int64][]string) map[int64]Group {
	byParent := map[int64][]*domain.Node{}
	for _, n := range all {
		if n.ParentID != nil {
			byParent[*n.ParentID] = append(byParent[*n.ParentID], n)
		}
	}
	out := map[int64]Group{}
	for _, n := range all {
		if n.NodeTypeCode != protocol.NodeClassNGRP {
			continue
		}
		g := shapeOf(byParent[n.ID], byParent)
		g.WaitPoints = waits[n.ID]
		out[n.ID] = g
	}
	return out
}

// shapeOf sorts a group's children into its lanes, each with its slots from
// byParent front to back, and its direct slots, the physical children. A
// synthetic child that is not a lane, a group inside the group, is neither. A
// disabled child counts as any other.
func shapeOf(children []*domain.Node, byParent map[int64][]*domain.Node) Group {
	var g Group
	for _, c := range sortedByID(children) {
		switch {
		case c.NodeTypeCode == protocol.NodeClassLANE:
			g.Lanes = append(g.Lanes, Lane{ID: c.ID, Name: c.Name, Slots: frontToBack(byParent[c.ID])})
		case !c.IsSynthetic:
			g.Direct = append(g.Direct, Slot{ID: c.ID, Name: c.Name})
		}
	}
	return g
}

// OneLane reports whether a group with these children (all of them, as
// store.DB.ListChildNodes lists them) is one lane and nothing else: one lane
// and no direct slot, in Groups' reading. The group pop-up asks the same of the
// read it draws, GroupSetup's lanes and direct (nodes-group.js oneLane), and the
// resolver asks it for the group's retrieve rule (binresolver.GroupResolver).
// PIN: TestOneLane_IsThePopUpsOneLane
func OneLane(children []*domain.Node) bool {
	g := shapeOf(children, nil)
	return len(g.Lanes) == 1 && len(g.Direct) == 0
}

// Marks is each group's card mark (GroupMap.Mark), only the groups that have one.
func (s *Scene) Marks(groups map[int64]Group) map[int64]string {
	out := map[int64]string{}
	if !s.Synced() {
		return out
	}
	for id, g := range groups {
		if m := s.ReadGroup(g).Mark; m != "" {
			out[id] = m
		}
	}
	return out
}

func sortedByID(ns []*domain.Node) []*domain.Node {
	out := append([]*domain.Node(nil), ns...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func frontToBack(ns []*domain.Node) []Slot {
	out := append([]*domain.Node(nil), ns...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Depth == nil) != (b.Depth == nil) {
			return b.Depth == nil
		}
		if a.Depth != nil && *a.Depth != *b.Depth {
			return *a.Depth < *b.Depth
		}
		return a.ID < b.ID
	})
	slots := make([]Slot, len(out))
	for i, n := range out {
		slots[i] = Slot{ID: n.ID, Name: n.Name}
	}
	return slots
}
