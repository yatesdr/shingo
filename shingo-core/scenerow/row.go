package scenerow

import (
	"fmt"
	"sort"
	"strings"
)

// Shape is what the map shows a set of slots to be.
type Shape string

// The shapes a reading answers. Only Row has a way in, an order and a path,
// and only a Row of two or more is a suggestion; every other shape says what
// it sees and suggests nothing, so the person builds the layout by hand.
const (
	NoScene       Shape = "no_scene"         // Core holds no scene: nothing checked
	Row           Shape = "row"              // one way in, every slot in one line behind it
	Separate      Shape = "separate"         // every slot reached on its own
	NoBinLocation Shape = "no_bin_location"  // a slot the scene has no bin location for
	TwoAreas      Shape = "two_areas"        // the slots' bin locations are in more than one area
	SharedPoint   Shape = "shared_point"     // a slot's action point carries other bin locations
	OnePoint      Shape = "two_on_one_point" // two of the slots hang off one action point
	NoWayIn       Shape = "no_way_in"        // a slot's action point is no edge's end
	TwoWaysIn     Shape = "two_ways_in"      // the slots are entered from more than one point
	BothSides     Shape = "both_sides"       // one way in, the slots not in one line behind it
	Mixed         Shape = "mixed"            // anything else: some alone, some behind others
)

// Reading is what the map shows a set of slots to be. WayIn, Order and Path
// are set for a Row only: Order is the slots front to back (nearest the way in
// first), Path every vertex of the scene the row's way in passes, front to back,
// the way in itself not included. Slots names the slots the Line is about.
type Reading struct {
	Shape Shape
	Area  string
	WayIn string
	Order []string
	Path  []string
	Slots []string
	Line  string
}

// Definite reports whether the reading says what the slots are, as against
// what the scene could not tell (no scene, no bin location, a shared point, two
// areas, no way in). A lane the map reads definitely as something other than
// its stored row differs; one it cannot read is not checked, never "agrees".
func (r Reading) Definite() bool {
	switch r.Shape {
	case Row, Separate, TwoWaysIn, BothSides, Mixed:
		return true
	}
	return false
}

// slotGeo is one slot as the scene places it.
type slotGeo struct {
	name string
	ap   string
	at   xy
	// sources is the distinct points an edge into the action point starts at.
	sources []string
	// alone: at least one way in starts at a point that is not a bin
	// location's action point and passes no other bin location's point.
	alone bool
	// passed is the slots of the reading each way in passes.
	passed map[string]bool
}

// Read says what the map shows the named slots to be. The rule, per slot: its
// bin location's action point, and every edge that ends there (a way in), each
// sampled and measured against every other bin location's action point in the
// area. The slots are a Row when every one is entered from the same single
// point, which is no bin location's point, and each slot's way in passes every
// slot nearer that point.
// PIN: TestRead_EveryShapeOfTheFixture
func (s *Scene) Read(slots []string) Reading {
	if !s.Synced() {
		return Reading{Shape: NoScene, Line: "Sync the map to check the layout."}
	}
	if len(slots) == 0 {
		return Reading{Shape: Mixed}
	}
	geo, bad := s.place(slots)
	if bad != nil {
		return *bad
	}
	area := geo[0].area
	gs := geo[0].slots
	s.measure(area, gs)
	if r, ok := s.asRow(area, gs); ok {
		return r
	}
	return classify(area, gs)
}

// placed is the slots of a reading with the one area they all stand in.
type placed struct {
	area  string
	slots []*slotGeo
}

// place finds each slot's bin location and action point, or the reading that
// says why the scene cannot.
func (s *Scene) place(slots []string) ([]placed, *Reading) {
	var missing, split []string
	areas := map[string]bool{}
	var gs []*slotGeo
	var area string
	for _, name := range slots {
		var locs []string
		var ap string
		for _, p := range s.named[name] {
			if p.ClassName == classBinLocation && p.PointName != "" {
				locs = append(locs, p.AreaName)
				area, ap = p.AreaName, p.PointName
			}
		}
		switch {
		case len(locs) == 0:
			missing = append(missing, name)
			continue
		case len(locs) > 1:
			split = append(split, name)
			continue
		}
		areas[area] = true
		at, ok := s.at[vkey{area, ap}]
		if !ok {
			missing = append(missing, name)
			continue
		}
		gs = append(gs, &slotGeo{name: name, ap: ap, at: at})
	}
	if len(missing) > 0 {
		return nil, &Reading{Shape: NoBinLocation, Slots: missing,
			Line: "The map has no bin location for " + list(missing) + "."}
	}
	if len(split) > 0 || len(areas) > 1 {
		return nil, &Reading{Shape: TwoAreas, Slots: split,
			Line: "The map places these slots in more than one area."}
	}
	byAP := map[string][]string{}
	for _, g := range gs {
		byAP[g.ap] = append(byAP[g.ap], g.name)
	}
	for _, g := range gs {
		if mine := byAP[g.ap]; len(mine) > 1 {
			return nil, &Reading{Shape: OnePoint, Area: area, Slots: mine,
				Line: list(mine) + " share one point on the map."}
		}
	}
	for _, g := range gs {
		if all := s.binLocsOn[vkey{area, g.ap}]; len(all) > 1 {
			return nil, &Reading{Shape: SharedPoint, Area: area, Slots: []string{g.name},
				Line: fmt.Sprintf("%s carries %d bin locations, so the map cannot place %s.", g.ap, len(all), g.name)}
		}
	}
	return []placed{{area: area, slots: gs}}, nil
}

// measure fills each slot's ways in: where they start, whether one reaches it
// alone, and which of the reading's slots each passes.
func (s *Scene) measure(area string, gs []*slotGeo) {
	slotOnAP := map[string]string{}
	for _, g := range gs {
		slotOnAP[g.ap] = g.name
	}
	for _, g := range gs {
		g.passed = map[string]bool{}
		src := map[string]bool{}
		for _, e := range s.in[vkey{area, g.ap}] {
			src[e.FromName] = true
			poly := curve(e)
			passesAny := false
			for k, locs := range s.binLocsOn {
				if k.area != area || k.name == g.ap || k.name == e.FromName || len(locs) == 0 {
					continue
				}
				at, ok := s.at[k]
				if !ok || polyDist(at, poly) >= PassM {
					continue
				}
				passesAny = true
				if mine, ok := slotOnAP[k.name]; ok {
					g.passed[mine] = true
				}
			}
			fromSlotAP := len(s.binLocsOn[vkey{area, e.FromName}]) > 0
			if !fromSlotAP && !passesAny {
				g.alone = true
			}
		}
		for n := range src {
			g.sources = append(g.sources, n)
		}
		sort.Strings(g.sources)
	}
}

// asRow is the Row reading when the slots are one, with its order and path.
func (s *Scene) asRow(area string, gs []*slotGeo) (Reading, bool) {
	way := ""
	for _, g := range gs {
		if len(g.sources) != 1 || (way != "" && g.sources[0] != way) {
			return Reading{}, false
		}
		way = g.sources[0]
	}
	if len(s.binLocsOn[vkey{area, way}]) > 0 {
		return Reading{}, false
	}
	wayAt, ok := s.at[vkey{area, way}]
	if !ok {
		return Reading{}, false
	}
	order := append([]*slotGeo(nil), gs...)
	sort.SliceStable(order, func(i, j int) bool { return dist(order[i].at, wayAt) < dist(order[j].at, wayAt) })
	for i, g := range order {
		for _, nearer := range order[:i] {
			if !g.passed[nearer.name] {
				return Reading{}, false
			}
		}
	}
	names := make([]string, len(order))
	for i, g := range order {
		names[i] = g.name
	}
	return Reading{
		Shape: Row, Area: area, WayIn: way, Order: names,
		Path: s.pathOf(area, way, order[len(order)-1].ap),
		Line: fmt.Sprintf("One row of %d, entered from %s.", len(names), way),
	}, true
}

// pathOf is every vertex of the area within PassM of the way in to the back
// action point, front to back from the way in, the way in itself left out.
func (s *Scene) pathOf(area, way, backAP string) []string {
	wayAt := s.at[vkey{area, way}]
	var poly []xy
	for _, e := range s.in[vkey{area, backAP}] {
		if e.FromName == way {
			poly = curve(e)
			break
		}
	}
	type hit struct {
		name string
		d    float64
	}
	var hits []hit
	for _, v := range s.vertices[area] {
		at, ok := s.at[vkey{area, v}]
		if v == way || !ok {
			continue
		}
		if v == backAP || polyDist(at, poly) < PassM {
			hits = append(hits, hit{v, dist(at, wayAt)})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].d < hits[j].d })
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.name
	}
	return out
}

// classify is the reading of slots that are not one Row.
func classify(area string, gs []*slotGeo) Reading {
	allAlone := true
	var noWay []string
	sources := map[string]bool{}
	for _, g := range gs {
		if len(g.sources) == 0 {
			noWay = append(noWay, g.name)
		}
		allAlone = allAlone && g.alone
		for _, n := range g.sources {
			sources[n] = true
		}
	}
	names := func() []string {
		out := make([]string, len(gs))
		for i, g := range gs {
			out[i] = g.name
		}
		return out
	}
	switch {
	case len(noWay) > 0:
		return Reading{Shape: NoWayIn, Area: area, Slots: noWay,
			Line: "The map shows no way into " + list(noWay) + "."}
	case allAlone:
		return Reading{Shape: Separate, Area: area, Slots: names(),
			Line: separateLine(len(gs))}
	case len(sources) == 1:
		var way string
		for n := range sources {
			way = n
		}
		return Reading{Shape: BothSides, Area: area, Slots: names(),
			Line: "The map shows these slots on more than one side of " + way + "."}
	}
	// Two ways in: a slot entered from more than one point.
	ways := map[string]bool{}
	var through []string
	for _, g := range gs {
		if len(g.sources) > 1 {
			through = append(through, g.name)
			for _, n := range g.sources {
				ways[n] = true
			}
		}
	}
	if len(through) > 0 {
		var ws []string
		for n := range ways {
			ws = append(ws, n)
		}
		sort.Strings(ws)
		return Reading{Shape: TwoWaysIn, Area: area, Slots: through,
			Line: "The map shows more than one way in: " + list(ws) + "."}
	}
	return Reading{Shape: Mixed, Area: area, Slots: names(),
		Line: "The map does not show these slots as one row."}
}

// list joins names for a sentence: "A", "A and B", "A, B and C".
func list(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// separateLine is the line for n slots the map shows each entered on its own.
func separateLine(n int) string {
	if n == 1 {
		return "One spot, reached on its own."
	}
	return fmt.Sprintf("%d spots, each reached on its own.", n)
}
