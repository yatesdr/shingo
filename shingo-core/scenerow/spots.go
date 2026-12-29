package scenerow

import (
	"container/heap"
	"fmt"
	"math"
	"sort"

	"shingocore/domain"
)

// LaneMouth is one lane as the waiting-spot rules need it: the way in and the
// path a Row reading gave it, in the area it was read in. A lane the map could
// not read has no WayIn, and only the unknown-name rule applies to it.
type LaneMouth struct {
	Lane  string
	Area  string
	WayIn string
	Path  []string
}

// MouthOf is the LaneMouth of a lane whose slots read as r; an empty one when
// r is not a Row.
func MouthOf(lane string, r Reading) LaneMouth {
	if r.Shape != Row {
		return LaneMouth{Lane: lane}
	}
	return LaneMouth{Lane: lane, Area: r.Area, WayIn: r.WayIn, Path: r.Path}
}

// Candidate is one map point a waiting spot may be picked from. A Reason greys
// it and says why; "" means it may be picked. Kind is the reason as a word the
// screen sorts and filters on (KindWayIn, KindOnPath, KindClosesExits); with
// no reason it is KindNoRoute when no route reaches a lane's way in from the
// point (marked, not greyed), else KindPickable.
// PIN: TestCandidates_GreyTheWayInThePathAndTheLastWayOut,
// TestCandidates_KindAPointWithNoRouteToTheWayIn
type Candidate struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
	Kind   string `json:"kind"`
}

// The kinds of Candidate.Kind. A way in and a point on a lane's path are
// ruled out whatever else is picked; a point that closes the ways out is
// ruled out by the spots already picked. A point with no route to a lane's way
// in may be picked, and says so.
const (
	KindWayIn       = "way-in"
	KindOnPath      = "on-path"
	KindClosesExits = "closes-exits"
	KindPickable    = "pickable"
	KindNoRoute     = "no-route"
)

// Candidates is every vertex of the scene's drivable network, in name order,
// each with the first reason it may not be a waiting spot of these lanes given
// the spots already picked: a lane's way in, a point on a lane's path, or a
// point that with the picked spots closes every way out of a lane. One with no
// reason, picked or not, is KindNoRoute when no route reaches a lane's way in
// from it (cutOff, the read that marks a stored spot). Bin locations are not
// vertices and are not listed. When a lane was read, only the areas the lanes
// were read in are listed.
// PIN: TestCandidates_GreyTheWayInThePathAndTheLastWayOut
func (s *Scene) Candidates(lanes []LaneMouth, picked []string) []Candidate {
	areas := map[string]bool{}
	for _, l := range lanes {
		if l.Area != "" {
			areas[l.Area] = true
		}
	}
	seen := map[string]bool{}
	var names []string
	for area, vs := range s.vertices {
		if len(areas) > 0 && !areas[area] {
			continue
		}
		for _, v := range vs {
			if !seen[v] {
				seen[v] = true
				names = append(names, v)
			}
		}
	}
	sort.Strings(names)
	pickedSet := setOf(picked)
	open := make([]bool, len(lanes))
	for i, l := range lanes {
		_, ok := s.waysOut(l)
		open[i] = ok && !s.closes(l, picked)
	}
	cut := s.cutOff(lanes)
	out := make([]Candidate, 0, len(names))
	for _, n := range names {
		c := Candidate{Name: n, Kind: KindPickable}
		if !pickedSet[n] {
			c.Reason, c.Kind = s.reason(lanes, open, picked, n)
		}
		if c.Kind == KindPickable && cut(n) {
			c.Kind = KindNoRoute
		}
		out = append(out, c)
	}
	return out
}

// reason is why n may not join picked as a waiting spot of lanes, and its
// kind; "" and KindPickable when it may. open says, per lane, that it has ways
// out and picked leaves one of them.
func (s *Scene) reason(lanes []LaneMouth, open []bool, picked []string, n string) (string, string) {
	for _, l := range lanes {
		if l.WayIn == "" {
			continue
		}
		if n == l.WayIn {
			return whose(lanes, l) + " way in", KindWayIn
		}
		for _, p := range l.Path {
			if p == n {
				return "On " + lower(whose(lanes, l)) + " path", KindOnPath
			}
		}
	}
	for i, l := range lanes {
		if !open[i] || !s.closes(l, append(append([]string(nil), picked...), n)) {
			continue
		}
		ways, _ := s.waysOut(l)
		return closesWords(picked, ways), KindClosesExits
	}
	return "", KindPickable
}

// SpotRefusal is one refused waiting spot and why, as a person reads it.
type SpotRefusal struct {
	Spot   string `json:"spot"`
	Reason string `json:"reason"`
}

// Check is the server's refusal of a set of waiting spots for these lanes: a
// name the synced scene does not hold, a lane's way in, a point on a lane's
// path, and a set that closes every way out of a lane. With no scene synced it
// refuses nothing: typed names are not checked, and the screen says so.
// PIN: TestCheck_RefusesWhatTheCandidatesGrey
func (s *Scene) Check(lanes []LaneMouth, picked []string) []SpotRefusal {
	if !s.Synced() {
		return nil
	}
	var out []SpotRefusal
	for _, p := range picked {
		if !s.Known(p) {
			out = append(out, SpotRefusal{p, p + " is not a point on the map."})
			continue
		}
		for _, l := range lanes {
			if l.WayIn == "" {
				continue
			}
			if p == l.WayIn {
				out = append(out, SpotRefusal{p, p + " is " + lower(whose(lanes, l)) + " way in."})
			}
			for _, q := range l.Path {
				if q == p {
					out = append(out, SpotRefusal{p, p + " is on " + lower(whose(lanes, l)) + " path."})
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, l := range lanes {
		if _, ok := s.waysOut(l); !ok || !s.closes(l, picked) || s.closes(l, nil) {
			continue
		}
		on := s.onTheWayOut(l, picked)
		out = append(out, SpotRefusal{list(on),
			fmt.Sprintf("%s %s every way out of %s.", list(on), closeVerb(on), l.Lane)})
	}
	return out
}

// waysOut is how many points the way in leads to besides the lane's own path,
// and false when the lane has no way in or the way in leads nowhere.
func (s *Scene) waysOut(l LaneMouth) (int, bool) {
	if l.WayIn == "" {
		return 0, false
	}
	path := setOf(l.Path)
	ways := map[string]bool{}
	for _, e := range s.out[vkey{l.Area, l.WayIn}] {
		if !path[e.ToName] {
			ways[e.ToName] = true
		}
	}
	return len(ways), len(ways) > 0
}

// closes reports whether, with the lane's path and the spots taken out of the
// area's network, no point of its largest strongly connected set other than
// the way in can be reached from the way in: a robot leaving the lane with a
// robot at every spot has nowhere to go.
func (s *Scene) closes(l LaneMouth, spots []string) bool {
	blocked := setOf(l.Path)
	for _, p := range spots {
		blocked[p] = true
	}
	core := s.core[l.Area]
	seen := map[string]bool{l.WayIn: true}
	queue := []string{l.WayIn}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, e := range s.out[vkey{l.Area, v}] {
			w := e.ToName
			if seen[w] || blocked[w] {
				continue
			}
			if core[w] {
				return false
			}
			seen[w] = true
			queue = append(queue, w)
		}
	}
	return true
}

// onTheWayOut is the picked spots a robot leaving the lane could reach with
// only the path taken out: the spots that stand on its ways out.
func (s *Scene) onTheWayOut(l LaneMouth, picked []string) []string {
	path := setOf(l.Path)
	want := setOf(picked)
	seen := map[string]bool{l.WayIn: true}
	queue := []string{l.WayIn}
	var on []string
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, e := range s.out[vkey{l.Area, v}] {
			w := e.ToName
			if seen[w] || path[w] {
				continue
			}
			seen[w] = true
			if want[w] {
				on = append(on, w)
				continue
			}
			queue = append(queue, w)
		}
	}
	sort.Strings(on)
	return on
}

// noRoute is the waiting spots of picked, held by the scene, from which no
// route reaches the way in of one of lanes (cutOff). A spot the scene does not
// hold is GroupMap.SpotsMissing's.
func (s *Scene) noRoute(lanes []LaneMouth, picked []string) []string {
	cut := s.cutOff(lanes)
	out := []string{}
	for _, p := range picked {
		if s.Known(p) && cut(p) {
			out = append(out, p)
		}
	}
	return out
}

// cutOff answers whether no route reaches the way in of one of lanes from a
// point: over the area's rows in their direction (the network Candidates and
// Check read), the lane's path taken out (toWayIn). A lane the map could not
// read has no way in, and cuts nothing off; nor is a way in cut off from itself.
func (s *Scene) cutOff(lanes []LaneMouth) func(string) bool {
	var ways []string
	var from []map[string]bool
	for _, l := range lanes {
		if l.WayIn != "" {
			ways = append(ways, l.WayIn)
			from = append(from, s.toWayIn(l))
		}
	}
	return func(p string) bool {
		for i, way := range ways {
			if p != way && !from[i][p] {
				return true
			}
		}
		return false
	}
}

// toWayIn is every point from which a robot can drive to l's way in without
// crossing the lane's own path: one walk back from the way in over the rows
// that end at each point. A point on the path is reached, but no walk goes on
// through it.
func (s *Scene) toWayIn(l LaneMouth) map[string]bool {
	path := setOf(l.Path)
	seen := map[string]bool{}
	queue := []string{l.WayIn}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, e := range s.in[vkey{l.Area, v}] {
			w := e.FromName
			if seen[w] || w == l.WayIn {
				continue
			}
			seen[w] = true
			if !path[w] {
				queue = append(queue, w)
			}
		}
	}
	return seen
}

// DriveToWayIn is how far, in metres, a robot drives from each of spots to l's
// way in: along the area's rows in their direction, each row measured as its
// curve, never through the lane's own path (toWayIn's walk). +Inf for a spot
// no route joins to the way in, one the scene does not hold, and every spot of
// a lane the map could not read. Derived on each call and never stored:
// dispatch sends the first robot to the spot nearest the way in.
// PIN: TestDriveToWayIn_MeasuresTheDriveNotTheLine
func (s *Scene) DriveToWayIn(l LaneMouth, spots []string) []float64 {
	dist := map[string]float64{}
	if l.WayIn != "" {
		dist = s.driveTo(l)
	}
	out := make([]float64, len(spots))
	for i, p := range spots {
		d, ok := dist[p]
		if !ok {
			d = math.Inf(1)
		}
		out[i] = d
	}
	return out
}

// driveTo is the shortest drive to l's way in from every point that has one:
// Dijkstra walked back from the way in over the rows that end at each point,
// a point on the lane's path reached but never walked on through.
func (s *Scene) driveTo(l LaneMouth) map[string]float64 {
	path := setOf(l.Path)
	dist := map[string]float64{l.WayIn: 0}
	done := map[string]bool{}
	q := &drives{{l.WayIn, 0}}
	for q.Len() > 0 {
		at := heap.Pop(q).(drive)
		if done[at.name] {
			continue
		}
		done[at.name] = true
		if path[at.name] {
			continue
		}
		for _, e := range s.in[vkey{l.Area, at.name}] {
			w, d := e.FromName, at.m+rowLength(e)
			if old, ok := dist[w]; done[w] || (ok && old <= d) {
				continue
			}
			dist[w] = d
			heap.Push(q, drive{w, d})
		}
	}
	return dist
}

// drive is a point and a drive to the way in from it; drives is driveTo's
// queue, the shortest first (container/heap).
type drive struct {
	name string
	m    float64
}

type drives []drive

func (q drives) Len() int           { return len(q) }
func (q drives) Less(i, j int) bool { return q[i].m < q[j].m }
func (q drives) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *drives) Push(x any)        { *q = append(*q, x.(drive)) }
func (q *drives) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// rowLength is how far a robot drives along e: its curve's length (curve).
func rowLength(e *domain.SceneEdge) float64 {
	pts := curve(e)
	total := 0.0
	for i := 1; i < len(pts); i++ {
		total += dist(pts[i-1], pts[i])
	}
	return total
}

// whose is how a reason names the lane: "The lane's" when there is one.
func whose(lanes []LaneMouth, l LaneMouth) string {
	if len(lanes) == 1 {
		return "The lane's"
	}
	return l.Lane + "'s"
}

func lower(s string) string {
	if len(s) > 4 && s[:4] == "The " {
		return "the " + s[4:]
	}
	return s
}

// closesWords is the reason a candidate greys for closing the last way out.
func closesWords(picked []string, ways int) string {
	what := "every way out"
	switch ways {
	case 1:
		what = "the only way out"
	case 2:
		what = "both ways out"
	}
	if len(picked) == 0 {
		return "Closes " + what
	}
	return "With " + list(picked) + ", closes " + what
}

func closeVerb(on []string) string {
	if len(on) == 1 {
		return "closes"
	}
	return "close"
}

func setOf(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}
