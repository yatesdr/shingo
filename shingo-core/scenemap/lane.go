package scenemap

import (
	"fmt"
	"math"
	"sort"
)

// Lane fingerprinting: the version a per-lane confidence series is keyed to.
// The input is scene_edges (RDS's /scene), not the .smap, but it lives here to
// share one hashing discipline: one digest, one cosmetic allow-list, one rule
// about negative zero.
//
// A lane is one scene_edges row per direction a robot may drive it, so one or
// two rows, and RoboShop draws each direction separately: a two-row lane is
// fingerprinted over both twins, order-independently, or the version row
// would be a coin flip on iteration order. The twins have mirrored exactly
// where measured; TwinsAgree makes the day they stop a visible event.

// LaneEdge is one DIRECTED row of scene_edges.
type LaneEdge struct {
	Instance string
	Class    string
	FromName string
	ToName   string
	From     Point
	To       Point
	// Ctrl1/Ctrl2 are the cubic handles in the From→To direction, nil
	// together on a lane the fleet drives straight.
	Ctrl1 *Point
	Ctrl2 *Point
}

// Curved reports whether the edge carries a complete handle pair.
func (e LaneEdge) Curved() bool { return e.Ctrl1 != nil && e.Ctrl2 != nil }

// LaneKey is the undirected identity: the sorted endpoint pair. Empty when
// either endpoint is unnamed — such an edge has no lane and can have no
// version row. See store/robotconfidence.Segment.Keyable for the other half
// of that rule.
func LaneKey(fromName, toName string) string {
	if fromName == "" || toName == "" {
		return ""
	}
	if toName < fromName {
		fromName, toName = toName, fromName
	}
	return fromName + "-" + toName
}

// LaneVersion is one physical lane's fingerprint at a point in time.
type LaneVersion struct {
	Fingerprint
	// TwinsAgree is false when the two directed rows of a two-way lane do not
	// mirror each other: a different class, one curved and one not, or
	// geometry that does not reflect. A lane-grain version then describes
	// part of the truth; the row is still written, since refusing to version
	// the lane would lose it, and the flag lets a query find it.
	TwinsAgree bool
	// Disagreement says how they differ, for the log line. Empty when they
	// agree or when the lane is one-way.
	Disagreement string
	// Directed is how many rows scene_edges holds for this lane: 2 for a
	// reciprocal pair, 1 for a genuinely one-way lane. A plant has both.
	Directed int
}

// FingerprintLane hashes one physical lane from its directed rows, sorted by
// instance name first, so the version does not depend on which direction the
// query returned first.
//
// Its DefHash covers shape and class only: /scene carries one property per
// curve (bindRobotMap) and strips the .smap's (maxspeed, obstacle distances),
// so a maxspeed change is invisible to it. Taking the properties alone from
// the .smap's advancedCurveList would cross the two-transport boundary the
// package doc keeps: a decision to make, not a gap to fill.
func FingerprintLane(edges []LaneEdge) (LaneVersion, error) {
	if len(edges) == 0 {
		return LaneVersion{}, fmt.Errorf("scenemap: a lane needs at least one directed edge")
	}
	key := LaneKey(edges[0].FromName, edges[0].ToName)
	if key == "" {
		return LaneVersion{}, fmt.Errorf("scenemap: edge %q has an unnamed endpoint and no lane key",
			edges[0].Instance)
	}
	for _, e := range edges {
		if LaneKey(e.FromName, e.ToName) != key {
			return LaneVersion{}, fmt.Errorf(
				"scenemap: edge %q does not belong to lane %q", e.Instance, key)
		}
	}
	if len(edges) > 2 {
		return LaneVersion{}, fmt.Errorf(
			"scenemap: lane %q has %d directed rows; a lane has at most two", key, len(edges))
	}

	ordered := append([]LaneEdge(nil), edges...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Instance < ordered[j].Instance })

	v := LaneVersion{TwinsAgree: true, Directed: len(ordered)}
	if len(ordered) == 2 {
		v.TwinsAgree, v.Disagreement = twinsMirror(ordered[0], ordered[1])
	}

	shape := newDigest()
	shape.str("lane")
	shape.str(key)
	for _, e := range ordered {
		shape.str(e.Instance)
		// The class is shape: re-declaring a lane's kind changes what its
		// geometry means even with nothing moved.
		shape.str(e.Class)
		shape.float(e.From.X)
		shape.float(e.From.Y)
		shape.float(e.To.X)
		shape.float(e.To.Y)
		if e.Curved() {
			shape.float(e.Ctrl1.X)
			shape.float(e.Ctrl1.Y)
			shape.float(e.Ctrl2.X)
			shape.float(e.Ctrl2.Y)
		} else {
			// Distinct from a handle pair that happens to sit at the origin.
			// The all-zero pair is SEER's "no handles" sentinel and the
			// origin is a real coordinate on this map, so the two must not
			// hash alike.
			shape.str("handles:absent")
		}
	}
	h := shape.sum()
	// DefHash equals ShapeHash for a lane: RDS publishes no behavioural
	// property to put in it. It stays its own field, so a property source
	// would be a value change and not a type change.
	v.Fingerprint = Fingerprint{ShapeHash: h, DefHash: h}
	return v, nil
}

// twinsMirror reports whether two directed rows describe one piece of floor.
func twinsMirror(a, b LaneEdge) (bool, string) {
	if a.Class != b.Class {
		return false, fmt.Sprintf("%s is %s and %s is %s", a.Instance, a.Class, b.Instance, b.Class)
	}
	if a.Curved() != b.Curved() {
		return false, fmt.Sprintf("%s is %s and %s is %s",
			a.Instance, curvedWord(a.Curved()), b.Instance, curvedWord(b.Curved()))
	}
	const tol = 1e-9
	if !near(a.From, b.To, tol) || !near(a.To, b.From, tol) {
		return false, fmt.Sprintf("%s and %s do not share endpoints", a.Instance, b.Instance)
	}
	if a.Curved() {
		// The reverse direction swaps the handle pair: a's first handle is
		// b's second. A pair that does not swap is a lane drawn twice rather
		// than a lane drawn once and read both ways.
		if !near(*a.Ctrl1, *b.Ctrl2, tol) || !near(*a.Ctrl2, *b.Ctrl1, tol) {
			return false, fmt.Sprintf("%s and %s bow differently", a.Instance, b.Instance)
		}
	}
	return true, ""
}

func curvedWord(c bool) string {
	if c {
		return "curved"
	}
	return "straight"
}

func near(a, b Point, tol float64) bool {
	return math.Abs(a.X-b.X) <= tol && math.Abs(a.Y-b.Y) <= tol
}

// LaneShape returns the lane's vertices in canonical order, for measuring how
// far it moved between two versions.
//
// Canonical means the direction whose FromName sorts first, so two versions
// of a lane compare vertex to vertex whatever order scene_edges returned the
// twins in; otherwise a re-sync that reordered rows would report the lane as
// moved by its own length.
func LaneShape(edges []LaneEdge) []Point {
	if len(edges) == 0 {
		return nil
	}
	pick := edges[0]
	for _, e := range edges {
		if e.FromName < pick.FromName {
			pick = e
		}
	}
	pts := []Point{pick.From}
	if pick.Curved() {
		pts = append(pts, *pick.Ctrl1, *pick.Ctrl2)
	}
	return append(pts, pick.To)
}
