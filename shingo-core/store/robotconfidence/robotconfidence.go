// Package robotconfidence collects and aggregates SEER localization confidence
// (rbk_report.confidence, 0.0 to 1.0) sampled off Core's 2-second
// /robotsStatus poll. This file holds the pure math and geometry; store.go is
// the SQL and rollup.go the nightly job. Location dominates confidence: a
// robot's raw mean is close to a measure of where it spent its shift, so
// comparing robots on it ranks them by route, not health. Residual removes
// that confound.
// PIN: TestResidual_RanksCorrectlyWhereRawMeanRanksBackwards
package robotconfidence

import (
	"math"
	"sort"
)

// ── Minimum coverage ───────────────────────────────────────────────────────

// Coverage holds the thresholds that decide whether a residual can be computed
// at all. Go constants, not YAML: retention and dead-bands tune a deployment,
// these define the statistic, and two plants with different values would
// publish incomparable figures called "residual".
type Coverage struct {
	// MinCellSamples is how many samples a robot needs on one segment before
	// that segment contributes to its residual. Below this the segment mean
	// is a couple of readings and swamps the average with noise.
	MinCellSamples int
	// MinPeerRobots is how many distinct robots a segment needs before its
	// fleet median means anything. At 1 the "median" is just the single
	// robot's own value, so every residual against it is mechanically 0 —
	// the confound restated, not removed.
	MinPeerRobots int
	// MinCells is how many qualifying segments a robot needs before its
	// residual is reported at all. Below this the robot has been compared to
	// the fleet in too few places for the comparison to survive one unusual
	// corner of the plant.
	MinCells int
}

// DefaultCoverage is the shipped threshold set.
var DefaultCoverage = Coverage{MinCellSamples: 8, MinPeerRobots: 2, MinCells: 6}

// CellStat is one robot's aggregate over one segment: how many samples and
// their mean confidence. RollUp builds them from reloc_status 1 (SUCCESS)
// readings that carry an estimate.
type CellStat struct {
	N    int
	Mean float64
}

// ── The residual ───────────────────────────────────────────────────────────

// FleetMedians reduces a per-robot, per-segment baseline to one median per
// segment: the median over robots of each robot's mean confidence there.
// Median, not mean: with a dozen robots, one badly localized robot parked on
// a segment all day would drag a mean down and make every healthy robot look
// good there. Cells under cov.MinCellSamples are left out, and a segment seen
// by fewer than cov.MinPeerRobots robots has no entry rather than a weak
// median.
// PIN: TestFleetMedians_DropsSegmentsWithoutPeers
func FleetMedians(baseline map[string]map[string]CellStat, cov Coverage) map[string]float64 {
	bySegment := map[string][]float64{}
	for _, segments := range baseline {
		for seg, st := range segments {
			if st.N < cov.MinCellSamples {
				continue
			}
			bySegment[seg] = append(bySegment[seg], st.Mean)
		}
	}
	out := make(map[string]float64, len(bySegment))
	for seg, means := range bySegment {
		if len(means) < cov.MinPeerRobots {
			continue
		}
		out[seg] = Median(means)
	}
	return out
}

// Residual scores one robot against the fleet, holding location fixed:
//
//	residual = Σ_c n[c]·(mean[c] − fleetMedian[c]) / Σ_c n[c]
//
// Each segment the robot worked is compared with other robots on that
// segment, weighted by the robot's time there. Consistently negative is a
// robot problem; near zero with a low raw mean is a route problem. The third
// return is false when the robot cleared too few qualifying segments, and the
// caller stores NULL, not 0.0, which would mean "measured, and like its peers".
// PIN: TestResidual_BelowMinimumCoverageIsNotZero
func Residual(day map[string]CellStat, medians map[string]float64, cov Coverage) (float64, int, bool) {
	var weighted, weight float64
	cells := 0
	for seg, st := range day {
		if st.N < cov.MinCellSamples {
			continue
		}
		median, ok := medians[seg]
		if !ok {
			continue // too few peers on this segment for a comparison
		}
		cells++
		weighted += float64(st.N) * (st.Mean - median)
		weight += float64(st.N)
	}
	if cells < cov.MinCells || weight == 0 {
		return 0, cells, false
	}
	return weighted / weight, cells, true
}

// ── Descriptive statistics ─────────────────────────────────────────────────

// Median returns the median of vals. Returns 0 for an empty input; callers
// gate on length before treating the result as meaningful.
func Median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}

// Percentile returns the p-th percentile of vals (p in [0,1]) by nearest rank
// on the sorted values, so p05 is a value some robot reported rather than an
// interpolation. Percentiles do not re-aggregate: a 14-day p05 is not the mean
// of fourteen daily ones, so a longer window reads raw samples or a histogram
// (Hist).
func Percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	idx := int(math.Ceil(p*float64(len(s)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}

// Mean returns the arithmetic mean of vals, or 0 for an empty input.
func Mean(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

// Min returns the smallest of vals, or 0 for an empty input.
func Min(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

// ── Geometry: snapping a sample to a scene segment ─────────────────────────

// Segment is one drivable path segment from the synced scene, measured as the
// curve the robot drives (LoadSegments selects the handles); a snap against
// the chord sends a sample on a bowed lane to another segment. The four handle
// coordinates are nil together on a straight lane: test for presence, not
// zero, since (0,0) is a real place on a map.
// PIN: TestSegmentIndex_CurvedLaneIsMeasuredAlongItsCurve
type Segment struct {
	Area string
	// Instance is the directed vendor name ("LM10-LM48"). Kept for reference
	// and for joining back to scene_edges; it is NOT the aggregation key.
	Instance string
	FromName string
	ToName   string
	FromX    float64
	FromY    float64
	ToX      float64
	ToY      float64
	Ctrl1X   *float64
	Ctrl1Y   *float64
	Ctrl2X   *float64
	Ctrl2Y   *float64
}

// Curved reports whether the segment carries a complete handle pair.
func (s Segment) Curved() bool {
	return s.Ctrl1X != nil && s.Ctrl1Y != nil && s.Ctrl2X != nil && s.Ctrl2Y != nil
}

// Lane is the segment's undirected identity, its endpoint names sorted, or ""
// when it has none (Keyable). scene_edges holds one row per direction a robot
// may drive a lane, and the two rows of a reciprocal pair share one geometry,
// so a sample snaps to either by float noise; keyed on the directed name, a
// lane's readings would split between its twins and every count, percentile
// and minimum-sample threshold would be up to 2x wrong. A one-way lane has no
// twin and keys the same either way.
// PIN: TestSegmentLane_ReciprocalTwinsShareOneKey
func (s Segment) Lane() string {
	if !s.Keyable() {
		return ""
	}
	a, b := s.FromName, s.ToName
	if b < a {
		a, b = b, a
	}
	return a + "-" + b
}

// Keyable reports whether this segment can be aggregated: both endpoint names
// set (a scene synced by an older Core carries two empty ones). An unkeyable
// edge has no honest lane key: the directed instance name would key some rows
// per direction among rows keyed per lane, and sorting two empty names would
// merge the plant into one row. Its samples are counted
// (RollUpResult.UnkeyableSamples) and held out of the lane statistics, and the
// edge stays in the index, so they do not snap to a neighbour instead. Scene
// sync writing such an edge is the defect upstream.
// PIN: TestRollUp_UnkeyableEdgeIsQuarantinedNotGuessed
func (s Segment) Keyable() bool { return s.FromName != "" && s.ToName != "" }

// Key is the segment's identity in the roll-up maps and lane_confidence_daily:
// area-scoped, since scene_edges is UNIQUE(area_name, instance_name) and an
// instance name is unique only within its area.
func (s Segment) Key() string { return s.Area + "\x00" + s.Lane() }

// SplitKey reverses Key.
func SplitKey(key string) (area, lane string) {
	for i := 0; i < len(key); i++ {
		if key[i] == 0 {
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}

// cubicSamples is the polyline resolution a curved segment is flattened to:
// 24, as shared/scene-geom.js's CUBIC_SAMPLES and the engine's
// sceneCubicSamples, so the lane a sample is attributed to and the lane the
// map draws are one curve at one resolution. The three should agree; no test
// holds them together.
const cubicSamples = 24

// cubicPoint evaluates the cubic Bezier at t.
func (s Segment) cubicPoint(t float64) (float64, float64) {
	mt := 1 - t
	a := mt * mt * mt
	b := 3 * mt * mt * t
	c := 3 * mt * t * t
	d := t * t * t
	return a*s.FromX + b**s.Ctrl1X + c**s.Ctrl2X + d*s.ToX,
		a*s.FromY + b**s.Ctrl1Y + c**s.Ctrl2Y + d*s.ToY
}

// pointToChord is the distance from (x, y) to the straight segment between
// (ax, ay) and (bx, by), measured to the nearest point ON it — not to the
// infinite line through it. A robot near one END of a long lane must not snap
// to it as though it were alongside.
func pointToChord(x, y, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	lenSq := dx*dx + dy*dy
	if lenSq == 0 {
		return math.Hypot(x-ax, y-ay)
	}
	t := ((x-ax)*dx + (y-ay)*dy) / lenSq
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(x-(ax+t*dx), y-(ay+t*dy))
}

// ChordDistanceTo is the distance to the segment's straight chord. It is not
// the answer — it is the cheap bound the index prunes with.
func (s Segment) ChordDistanceTo(x, y float64) float64 {
	return pointToChord(x, y, s.FromX, s.FromY, s.ToX, s.ToY)
}

// SegmentIndex answers "which path segment is this sample on". Each segment
// is flattened once at construction (a straight lane to its endpoints, a curve
// to a cubicSamples-step polyline), and the lookup, a linear scan, is pruned
// by the chord, which changes no answer and keeps a 14-day baseline pass at a
// 40-robot, 5x-map plant near the cost of a chord-only scan.
// PIN: TestSegmentIndex_PruneAgreesWithBruteForce
type SegmentIndex struct {
	segments []Segment
	// poly[i] is segment i flattened: x0,y0,x1,y1,... Always at least the
	// two endpoints.
	poly [][]float64
	// dev[i] bounds how far segment i's true curve departs from its chord.
	// Zero for a straight lane. This is what makes the prune exact: the true
	// distance to a curve can be smaller OR larger than the distance to its
	// chord, but never by more than dev, so chordDist-dev is a genuine lower
	// bound on the true distance and a segment failing it cannot win.
	dev []float64
}

// NewSegmentIndex builds an index over the scene's segments, flattening each
// curved one to a polyline and recording its worst departure from its chord.
func NewSegmentIndex(segments []Segment) *SegmentIndex {
	ix := &SegmentIndex{
		segments: segments,
		poly:     make([][]float64, len(segments)),
		dev:      make([]float64, len(segments)),
	}
	for i, s := range segments {
		if !s.Curved() {
			ix.poly[i] = []float64{s.FromX, s.FromY, s.ToX, s.ToY}
			continue
		}
		pts := make([]float64, 0, 2*(cubicSamples+1))
		worst := 0.0
		for k := 0; k <= cubicSamples; k++ {
			x, y := s.cubicPoint(float64(k) / cubicSamples)
			pts = append(pts, x, y)
			if d := pointToChord(x, y, s.FromX, s.FromY, s.ToX, s.ToY); d > worst {
				worst = d
			}
		}
		ix.poly[i], ix.dev[i] = pts, worst
	}
	return ix
}

// MaxDeviation is the scene's worst curve-to-chord departure, in metres: how
// wrong a chord-based snap would be.
func (ix *SegmentIndex) MaxDeviation() float64 {
	worst := 0.0
	for _, d := range ix.dev {
		if d > worst {
			worst = d
		}
	}
	return worst
}

// distanceTo is the true distance from (x, y) to segment i's flattened path.
func (ix *SegmentIndex) distanceTo(i int, x, y float64) float64 {
	p := ix.poly[i]
	best := math.Inf(1)
	for k := 0; k+3 < len(p); k += 2 {
		if d := pointToChord(x, y, p[k], p[k+1], p[k+2], p[k+3]); d < best {
			best = d
		}
	}
	return best
}

// Nearest returns the closest segment to (x, y) and whether one was within
// tolerance. A sample beyond tolerance of every segment is an orphan: a real
// reading, counted toward the robot's own mean, but in no lane statistic.
// RollUp counts orphans (PlantDaily.OrphanSamples): a rise means the scene has
// drifted from the floor or a robot is driving off the network.
// PIN: TestSegmentIndex_NearestAndOrphans
func (ix *SegmentIndex) Nearest(x, y, tolerance float64) (Segment, bool) {
	if len(ix.segments) == 0 {
		return Segment{}, false
	}
	// Pass 1 — chord distance for every segment, one point-to-segment test
	// each: the cost of a chord-only lookup.
	chord := make([]float64, len(ix.segments))
	lead := 0
	for i := range ix.segments {
		chord[i] = ix.segments[i].ChordDistanceTo(x, y)
		if chord[i] < chord[lead] {
			lead = i
		}
	}
	// Pass 2 — resolve the best chord candidate for real, then test only
	// those segments whose lower bound could still beat it.
	best := ix.distanceTo(lead, x, y)
	bestIdx := lead
	for i := range ix.segments {
		if i == lead || chord[i]-ix.dev[i] > best {
			continue
		}
		if d := ix.distanceTo(i, x, y); d < best {
			best, bestIdx = d, i
		}
	}
	if best > tolerance {
		return Segment{}, false
	}
	return ix.segments[bestIdx], true
}
