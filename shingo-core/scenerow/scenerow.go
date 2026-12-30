// Package scenerow reads what the synced fleet scene says about a node group's
// slots: whether they stand in one row, the row's way in, their order front to
// back and the row's path, and which map points may be a lane's waiting spot.
// Everything is derived from scene_points and scene_edges on each read and
// nothing is stored: the map suggests, a person confirms (docs/lanes.md).
//
// The reading is measured geometry, never an edge's class label: a segment is
// sampled as the cubic its handles describe, or as a straight line.
package scenerow

import (
	"fmt"
	"math"
	"sort"

	"shingocore/domain"
)

// PassM is how near, in metres, a way in must come to a slot's action point to
// pass it. No way in at either plant came between 0 and 0.63 m of another bin
// location's point, so 0.5 decides nothing it should not.
const PassM = 0.5

// curveSamples is how many segments a curved edge is cut into for distances.
const curveSamples = 60

// classBinLocation is the scene class of a bin location: the row that names a
// Core slot (instance_name) and the action point it hangs off (point_name).
const classBinLocation = "GeneralLocation"

// classMark is the scene class of a location mark: a point on the road that
// carries no bin location.
const classMark = "LocationMark"

type xy struct{ x, y float64 }

type vkey struct{ area, name string }

// Scene is one synced scene, indexed for the reads below. Build it once per
// request with Load or New; it is not safe to change the slices handed in afterwards.
type Scene struct {
	points []*domain.ScenePoint
	// named is every point by instance name, one row per area that has it.
	named map[string][]*domain.ScenePoint
	// at is a point's place, keyed by area and name.
	at map[vkey]xy
	// binLocsOn is the bin locations hanging off each action point.
	binLocsOn map[vkey][]string
	// in and out are the directed edges ending and starting at a vertex.
	in, out map[vkey][]*domain.SceneEdge
	// vertices is every name an edge names, per area, in name order.
	vertices map[string][]string
	// core is each area's largest strongly connected set of vertices.
	core map[string]map[string]bool
}

// Load is the scene Core has stored, points and edges, read on each call.
// PIN: TestLoad_BothHalvesOrNone
func Load(db interface {
	ListScenePoints() ([]*domain.ScenePoint, error)
	ListSceneEdges() ([]*domain.SceneEdge, error)
}) (*Scene, error) {
	points, err := db.ListScenePoints()
	if err != nil {
		return nil, fmt.Errorf("scene points: %w", err)
	}
	edges, err := db.ListSceneEdges()
	if err != nil {
		return nil, fmt.Errorf("scene edges: %w", err)
	}
	return New(points, edges), nil
}

// New indexes points and edges. A nil or empty point list is a Core that has
// never synced a scene (Synced reports false).
func New(points []*domain.ScenePoint, edges []*domain.SceneEdge) *Scene {
	s := &Scene{
		points:    points,
		named:     map[string][]*domain.ScenePoint{},
		at:        map[vkey]xy{},
		binLocsOn: map[vkey][]string{},
		in:        map[vkey][]*domain.SceneEdge{},
		out:       map[vkey][]*domain.SceneEdge{},
		vertices:  map[string][]string{},
		core:      map[string]map[string]bool{},
	}
	for _, p := range points {
		if p == nil || p.InstanceName == "" {
			continue
		}
		s.named[p.InstanceName] = append(s.named[p.InstanceName], p)
		s.at[vkey{p.AreaName, p.InstanceName}] = xy{p.PosX, p.PosY}
		if p.ClassName == classBinLocation && p.PointName != "" {
			k := vkey{p.AreaName, p.PointName}
			s.binLocsOn[k] = append(s.binLocsOn[k], p.InstanceName)
		}
	}
	seen := map[vkey]bool{}
	for _, e := range edges {
		if e == nil || e.FromName == "" || e.ToName == "" || e.FromName == e.ToName {
			continue
		}
		from, to := vkey{e.AreaName, e.FromName}, vkey{e.AreaName, e.ToName}
		s.out[from] = append(s.out[from], e)
		s.in[to] = append(s.in[to], e)
		for _, v := range []vkey{from, to} {
			if !seen[v] {
				seen[v] = true
				s.vertices[v.area] = append(s.vertices[v.area], v.name)
			}
		}
	}
	for area, vs := range s.vertices {
		sort.Strings(vs)
		s.core[area] = s.largestComponent(area, vs)
	}
	return s
}

// Synced reports whether Core holds any scene at all. With none, nothing here
// can be checked, and the screens say so rather than reading it as a pass.
func (s *Scene) Synced() bool { return len(s.named) > 0 }

// Known reports whether name is a point of the synced scene, in any area and
// of any class.
func (s *Scene) Known(name string) bool { return len(s.named[name]) > 0 }

// curve is an edge as a polyline: its cubic sampled when it carries both
// handles, else its two ends.
func curve(e *domain.SceneEdge) []xy {
	p0, p3 := xy{e.FromX, e.FromY}, xy{e.ToX, e.ToY}
	if !e.Curved() {
		return []xy{p0, p3}
	}
	c1, c2 := xy{*e.Ctrl1X, *e.Ctrl1Y}, xy{*e.Ctrl2X, *e.Ctrl2Y}
	pts := make([]xy, 0, curveSamples+1)
	for i := 0; i <= curveSamples; i++ {
		t := float64(i) / curveSamples
		a, b := (1-t)*(1-t)*(1-t), 3*(1-t)*(1-t)*t
		c, d := 3*(1-t)*t*t, t*t*t
		pts = append(pts, xy{
			a*p0.x + b*c1.x + c*c2.x + d*p3.x,
			a*p0.y + b*c1.y + c*c2.y + d*p3.y,
		})
	}
	return pts
}

// segDist is the distance from p to the segment ab.
func segDist(p, a, b xy) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	l := dx*dx + dy*dy
	t := 0.0
	if l > 0 {
		t = math.Max(0, math.Min(1, ((p.x-a.x)*dx+(p.y-a.y)*dy)/l))
	}
	return math.Hypot(p.x-(a.x+t*dx), p.y-(a.y+t*dy))
}

// polyDist is the distance from p to the polyline, or +Inf when p lies more
// than PassM outside the polyline's box (every caller compares it with PassM).
func polyDist(p xy, poly []xy) float64 {
	best := math.Inf(1)
	if !nearBox(p, poly, PassM) {
		return best
	}
	for i := 0; i+1 < len(poly); i++ {
		best = math.Min(best, segDist(p, poly[i], poly[i+1]))
	}
	return best
}

func dist(a, b xy) float64 { return math.Hypot(a.x-b.x, a.y-b.y) }

// largestComponent is the area's largest strongly connected set of vertices,
// the first of equal size in name order (Kosaraju over the directed edges).
func (s *Scene) largestComponent(area string, vs []string) map[string]bool {
	done := map[string]bool{}
	var order []string
	var visit func(v string)
	visit = func(v string) {
		done[v] = true
		for _, e := range s.out[vkey{area, v}] {
			if !done[e.ToName] {
				visit(e.ToName)
			}
		}
		order = append(order, v)
	}
	for _, v := range vs {
		if !done[v] {
			visit(v)
		}
	}
	inComp := map[string]bool{}
	var collect func(v string, into map[string]bool)
	collect = func(v string, into map[string]bool) {
		inComp[v] = true
		into[v] = true
		for _, e := range s.in[vkey{area, v}] {
			if !inComp[e.FromName] {
				collect(e.FromName, into)
			}
		}
	}
	var best map[string]bool
	bestMin := ""
	for i := len(order) - 1; i >= 0; i-- {
		v := order[i]
		if inComp[v] {
			continue
		}
		c := map[string]bool{}
		collect(v, c)
		lo := ""
		for n := range c {
			if lo == "" || n < lo {
				lo = n
			}
		}
		if len(c) > len(best) || (len(c) == len(best) && lo < bestMin) {
			best, bestMin = c, lo
		}
	}
	return best
}

// nearBox says p lies within m of the box around poly: a point outside it is
// further than m from every segment, so polyDist need not measure them.
func nearBox(p xy, poly []xy, m float64) bool {
	lo, hi := poly[0], poly[0]
	for _, q := range poly[1:] {
		lo.x, lo.y = math.Min(lo.x, q.x), math.Min(lo.y, q.y)
		hi.x, hi.y = math.Max(hi.x, q.x), math.Max(hi.y, q.y)
	}
	return p.x >= lo.x-m && p.x <= hi.x+m && p.y >= lo.y-m && p.y <= hi.y+m
}

// EnteredFrom is a location mark an edge leads from into a slot's action point,
// the first by name when there are more: "" when only other slots' points lead
// there, or the scene cannot place the slot.
// PIN: TestEnteredFrom_TheMarkInFrontOfASlot
func (s *Scene) EnteredFrom(slot string) string {
	at, bad := s.place([]string{slot})
	if bad != nil {
		return ""
	}
	area, mark := at[0].area, ""
	for _, e := range s.in[vkey{area, at[0].slots[0].ap}] {
		for _, from := range s.named[e.FromName] {
			if from.AreaName == area && from.ClassName == classMark && (mark == "" || e.FromName < mark) {
				mark = e.FromName
			}
		}
	}
	return mark
}
