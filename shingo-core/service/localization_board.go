package service

import (
	"fmt"
	"sort"
	"time"

	"shingocore/scenemap"
	"shingocore/store/robotconfidence"
)

// The localization board's payload, assembled here because www may not reach
// into a store sub-package: every type below is this package's, and the
// handler never names robotconfidence or sceneversion. Geometry is not in it:
// the page draws lanes from /api/map/edges, and shipping coordinates again
// would give two copies of one network with nothing saying which wins. The
// payload is state keyed by lane, joined to geometry with the renderer's own
// laneKey().

// BoardBand grades a lane's windowed p50 estimate. Its outer cuts depart from
// the vendor's, which band one robot's live reading at >0.8 green and >0.3
// yellow: on a windowed median those collapse into a wall of amber that hides
// the weak point. Fair starts at 0.50, a WATCH band holds the vendor's
// 0.30-0.50 ("degrading, not yet poor"), and poor is what was red under the
// vendor's cuts. The per-robot chip in helpers.go still bands the live reading
// at 0.8/0.3, the statistic those cuts were set for.
type BoardBand string

const (
	BandGood  BoardBand = "good"  // >= 0.80
	BandFair  BoardBand = "fair"  // 0.50 - 0.80
	BandWatch BoardBand = "watch" // 0.30 - 0.50 — slipping, not yet poor
	BandPoor  BoardBand = "poor"  // > 0
	BandBlind BoardBand = "blind" // exactly 0 — every reading was a no-estimate
	// BandNoData is not a band but the absence of one: a lane nobody drove and a
	// lane that answered zero are opposite findings and must not render alike.
	BandNoData BoardBand = "nodata"
)

// BoardLane is one physical lane's state over the window.
type BoardLane struct {
	Area string `json:"area"`
	Lane string `json:"lane"`
	// P50 is an ESTIMATE from the summed daily histograms, accurate to one bin
	// width — not a reading any robot produced. The daily percentiles are
	// exact; this one cannot be, and the field name on the wire says
	// "estimate" so a reader cannot mistake the two.
	P50Estimate *float64  `json:"p50_estimate"`
	Band        BoardBand `json:"band"`
	Samples     int       `json:"samples"`
	SamplesGood int       `json:"samples_good"`
	// SentinelSamples is the no-estimate count. The annotation LEADS with this
	// rate, because routing into a reflector-declared zone makes the
	// conditioned average go UP.
	SentinelSamples int `json:"sentinel_samples"`
	Robots          int `json:"robots"`
	// Days is how many days of data the window found, on every lane rather than
	// once on the payload: "30 d" over two days of data is the label without its
	// window (docs/ui-style-guide/06-data-visualization.md).
	Days int `json:"days"`
	// Versions > 1 means the lane was EDITED inside the window, so a single
	// number over it is averaging across a change.
	Versions int `json:"versions"`
	// Changed is the only mark that answers "what did I touch".
	Changed bool `json:"changed"`
	// BelowMinN is true when the window holds too few readings to say
	// anything. The page greys these rather than hiding them — absence reads
	// as fine.
	BelowMinN bool `json:"below_min_n"`
	// Hist is the window's distribution, for the selected-lane panel: the one
	// mark that separates "consistently mediocre at 0.5" from "excellent half the
	// time, blind the rest", two lanes with one p50 and opposite remedies.
	Hist []int32 `json:"hist,omitempty"`
	// HistIncomplete says the distribution covers less than the window claims,
	// because some day carried no histogram.
	HistIncomplete bool `json:"hist_incomplete,omitempty"`
}

// BoardArea is one declared zone: its shape if we have it, its numbers if we
// have them, and nothing where we have neither. The numbers roll up from
// readings by the id the robot reports and the outline is parsed from the
// .smap on its own gate, so a zone can have numbers and no polygon (before
// the first map fetch) or a polygon and no numbers (nobody drove through).
// Both appear: keyed to geometry, the numbers would be written and unread.
type BoardArea struct {
	Name string `json:"name"`
	// Class is what predicts a miss: a ReflectorArea carrying traffic loses
	// readings, a LocConfigArea does not. Empty when the map sync has not run.
	Class string `json:"class"`
	// Polygon is nil when the zone has readings but no geometry yet. The page
	// must render such a zone in the panel and simply not draw it.
	Polygon []scenemap.Point `json:"polygon,omitempty"`
	// ReflectorCount travels as provenance and must not drive a mark, a badge
	// or a band: it does not predict the no-estimate rate. It is here because
	// "this declared reflector zone contains zero reflectors" is an actionable
	// sentence.
	ReflectorCount int `json:"reflector_count"`

	// HasStats separates "no readings in this window" from "we did not roll
	// this zone up", which absence alone cannot.
	HasStats bool `json:"has_stats"`
	// P50Estimate is over every tick with a no-estimate counted as the zero it
	// is — an ESTIMATE from summed histograms, not a reading any robot
	// produced.
	P50Estimate     *float64 `json:"p50_estimate,omitempty"`
	Samples         int      `json:"samples"`
	SamplesGood     int      `json:"samples_good"`
	SentinelSamples int      `json:"sentinel_samples"`
	Robots          int      `json:"robots"`
	Days            int      `json:"days"`
}

// BoardReflector is a reference mark: present, and not predictive.
type BoardReflector struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// BoardPlant is the baseline every change annotation carries, not a health
// score: a plant figure standing alone would hide the local problem the page
// exists to find. The annotation shows "plant +0.06 same period" because a
// lane that rose 0.09 while the plant rose 0.08 has not improved.
type BoardPlant struct {
	P50Estimate *float64 `json:"p50_estimate"`
	Samples     int      `json:"samples"`
	// Hist is the plant distribution. Its SHAPE is the finding: a spike at zero
	// beside a spike at 0.9 is a plant with dead zones, and a broad hump at 0.5
	// is a plant that is uniformly marginal. They share a p50 and need opposite
	// work.
	Hist []int32 `json:"hist"`
	// Bands counts LANES per band, which is a different question from the
	// distribution of readings above and the one triage actually asks: how much
	// of the map is red today.
	Bands map[BoardBand]int `json:"bands"`
}

// BoardWindow says what was asked for and what could actually be answered.
type BoardWindow struct {
	Label string    `json:"label"`
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	// RequestedDays and DataDays are both here on purpose: a control whose label
	// promises a window the record cannot cover misleads, so the gap is reported
	// rather than left to be inferred from thin numbers.
	RequestedDays int `json:"requested_days"`
	DataDays      int `json:"data_days"`
}

// LocalizationBoard is the whole payload.
type LocalizationBoard struct {
	Window     BoardWindow      `json:"window"`
	Lanes      []BoardLane      `json:"lanes"`
	Areas      []BoardArea      `json:"areas"`
	Reflectors []BoardReflector `json:"reflectors"`
	Diffs      []SceneDiff      `json:"diffs"`
	Plant      BoardPlant       `json:"plant"`
	MinSamples int              `json:"min_samples"`
}

// BoardMinSamples is the threshold below which a lane is greyed rather than
// banded.
//
// 20, from the measured time-to-threshold: p25 3.6 h, median 6.7 h, p75 20.0 h.
// 79% of lanes reach it in a day. The number is carried on the payload so the
// page renders the same threshold the server applied, rather than a second
// copy that can drift.
const BoardMinSamples = 20

// LocalizationBoardAt assembles the board for a window ending at `to`. The
// window is day-grained and `to` exclusive, the roll-up's own day boundaries,
// so no partial day reads as a short one. A non-empty vehicleID reads every
// lane from lane_robot_confidence_daily, that AMR's ticks only, and the plant
// baseline (the merge of the lanes) becomes the robot's; the two grains share
// columns, so the filter is a WHERE clause. An empty vehicleID is the fleet
// view, from lane_confidence_daily.
func (s *NodeService) LocalizationBoardAt(label string, days int, to time.Time, vehicleID string) (LocalizationBoard, error) {
	var out LocalizationBoard
	if days <= 0 {
		return out, fmt.Errorf("localization board: window must be at least one day, got %d", days)
	}
	toDay := to.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	fromDay := toDay.AddDate(0, 0, -days)
	out.Window = BoardWindow{Label: label, From: fromDay, To: toDay, RequestedDays: days}
	out.MinSamples = BoardMinSamples

	var windows map[string]*robotconfidence.LaneWindow
	var err error
	if vehicleID != "" {
		windows, err = s.db.LaneRobotWindows(fromDay, toDay, vehicleID)
	} else {
		windows, err = s.db.LaneWindows(fromDay, toDay)
	}
	if err != nil {
		return out, err
	}
	changed, err := s.db.LanesChangedIn(fromDay, toDay)
	if err != nil {
		return out, err
	}

	// The zone and reflector geometry is read at the end of the window, not at
	// now, so a board of last month draws the walls that were there.
	areas, err := s.db.SceneAreasAt(toDay)
	if err != nil {
		return out, err
	}
	refl, err := s.db.SceneReflectorsAt(toDay)
	if err != nil {
		return out, err
	}
	diffs, err := s.RecentSceneDiffsWithLanes(50)
	if err != nil {
		return out, err
	}

	var plantHist robotconfidence.Hist
	bands := map[BoardBand]int{}
	maxDays := 0

	out.Lanes = make([]BoardLane, 0, len(windows))
	for key, w := range windows {
		lane := BoardLane{
			Area:            w.Area,
			Lane:            w.Lane,
			Samples:         w.Samples,
			SamplesGood:     w.SamplesGood,
			SentinelSamples: w.SentinelSamples,
			Robots:          w.Robots,
			Days:            w.Days,
			Versions:        w.Versions,
			Changed:         changed[key],
			HistIncomplete:  w.HistIncomplete,
			Hist:            w.Hist.Slice(),
		}
		if w.Days > maxDays {
			maxDays = w.Days
		}
		plantHist.Merge(w.Hist)

		if v, ok := w.PercentileEstimate(0.50); ok {
			lane.P50Estimate = &v
		}
		lane.BelowMinN = w.Samples < BoardMinSamples
		lane.Band = bandFor(lane.P50Estimate, w.Samples)
		bands[lane.Band]++
		out.Lanes = append(out.Lanes, lane)
	}
	out.Window.DataDays = maxDays

	out.Plant = BoardPlant{
		Samples: plantHist.Total(),
		Hist:    plantHist.Slice(),
		Bands:   bands,
	}
	if v, ok := plantHist.PercentileEstimate(0.50); ok {
		out.Plant.P50Estimate = &v
	}

	// Zones are the UNION of what has a shape and what has numbers, so neither
	// half can hide the other. Ordered by id for a stable panel.
	zones, err := s.db.AreaWindows(fromDay, toDay)
	if err != nil {
		return out, err
	}
	byName := map[string]*BoardArea{}
	order := []string{}
	for _, a := range areas {
		n := scenemap.NormalizeAreaID(a.Name)
		byName[n] = &BoardArea{
			Name: n, Class: a.Class, Polygon: a.Polygon,
			ReflectorCount: a.ReflectorCount,
		}
		order = append(order, n)
	}
	for n, w := range zones {
		z := byName[n]
		if z == nil {
			// Numbers with no geometry: the zone is real, we just cannot draw
			// it yet. It belongs in the panel, not in the bin.
			z = &BoardArea{Name: n}
			byName[n] = z
			order = append(order, n)
		}
		z.HasStats = true
		z.Samples, z.SamplesGood = w.Samples, w.SamplesGood
		z.SentinelSamples, z.Robots, z.Days = w.SentinelSamples, w.Robots, w.Days
		if z.Class == "" {
			z.Class = w.Class
		}
		if v, ok := w.PercentileEstimate(0.50); ok {
			z.P50Estimate = &v
		}
	}
	sort.Strings(order)
	out.Areas = make([]BoardArea, 0, len(order))
	for _, n := range order {
		out.Areas = append(out.Areas, *byName[n])
	}
	out.Reflectors = make([]BoardReflector, 0, len(refl))
	for _, r := range refl {
		out.Reflectors = append(out.Reflectors, BoardReflector{X: r.X, Y: r.Y})
	}
	out.Diffs = diffs
	return out, nil
}

// bandFor maps an estimate onto the board's bands. No data is not a band: a
// lane nobody drove and a lane that answered zero are opposite findings, and
// a lane below the minimum n is banded nodata rather than dropped, since
// absence reads as fine.
func bandFor(p50 *float64, samples int) BoardBand {
	if p50 == nil || samples < BoardMinSamples {
		return BandNoData
	}
	switch v := *p50; {
	case v >= 0.80:
		return BandGood
	case v >= 0.50:
		return BandFair
	case v >= 0.30:
		return BandWatch
	case v > 0:
		return BandPoor
	default:
		// Exactly zero. Every reading was a no-estimate — the lane is blind,
		// and the sentinel bin is never interpolated precisely so this stays
		// distinguishable from "very poor".
		return BandBlind
	}
}

// ── The change annotation ──────────────────────────────────────────────────
//
// The board answers "how is this lane"; the annotation answers "I changed
// this: did it help?". Its windows are bounded by the edit, not a calendar
// day: a lane edited mid-Tuesday splits Tuesday, so a day-grained before and
// after would compare a mixture to a mixture.

// LaneChange is the before/after of one edit, with the guards on the face of it.
type LaneChange struct {
	ChangedAt time.Time `json:"changed_at"`
	// MovedM is how far the geometry moved. Null when the change was a redraw
	// (a lane that gained or lost a vertex has no distance) rather than a move.
	MovedM *float64 `json:"moved_m"`

	// NoEstimateBefore/After lead, the miss-rate guard: inside a
	// reflector-declared zone a robot returns a clean reading or none, so routing
	// into a bad zone makes the conditioned average rise while things get worse.
	NoEstimateBefore float64 `json:"no_estimate_before"`
	NoEstimateAfter  float64 `json:"no_estimate_after"`
	// SuppressP50 is the miss-rate guard's teeth: when the miss rate moved
	// materially the p50 delta is not comparable across the edit and is not
	// shown as if it were. The reason travels with it so the panel can say why.
	SuppressP50 bool   `json:"suppress_p50"`
	Suppressed  string `json:"suppressed,omitempty"`

	P50Before *float64 `json:"p50_before"`
	P50After  *float64 `json:"p50_after"`
	// PlantDelta is the plant-baseline guard, and it is not optional: a lane
	// that rose 0.09 while the plant rose 0.08 has improved by 0.01, not 0.09.
	PlantDelta *float64 `json:"plant_delta"`

	// Both counts and both window lengths travel, so no count is quoted without
	// its window (docs/ui-style-guide/06-data-visualization.md).
	NBefore    int `json:"n_before"`
	NAfter     int `json:"n_after"`
	DaysBefore int `json:"days_before"`
	DaysAfter  int `json:"days_after"`

	// BelowMinN greys the annotation rather than hiding it: absence reads as
	// fine.
	BelowMinN bool `json:"below_min_n"`
}

// P50Delta is the raw movement, or nil when either side is unknown.
func (c LaneChange) P50Delta() *float64 {
	if c.P50Before == nil || c.P50After == nil {
		return nil
	}
	d := *c.P50After - *c.P50Before
	return &d
}

// noEstimateMovedMaterially is the miss-rate guard's threshold: ten points.
// Below it the two conditioned figures are comparable; above it they measure
// different populations, and the delta is an artifact of what survived.
const noEstimateMovedMaterially = 0.10

// LaneChangeAt builds the annotation for a lane's most recent edit. It
// returns ok=false, not an error, when the lane has never been edited.
func (s *NodeService) LaneChangeAt(area, lane string, now time.Time) (LaneChange, bool, error) {
	var out LaneChange
	at, moved, ok, err := s.db.LaneLastChange(area, lane)
	if err != nil || !ok {
		return out, false, err
	}
	out.ChangedAt, out.MovedM = at, moved

	// Day-aligned either side of the edit, the stored rows being daily. The edit
	// day belongs to neither window: it mixes both geometries.
	editDay := at.UTC().Truncate(24 * time.Hour)
	beforeTo := editDay
	beforeFrom := beforeTo.AddDate(0, 0, -14)
	afterFrom := editDay.AddDate(0, 0, 1)
	afterTo := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)

	before, err := s.db.LaneWindowBetween(area, lane, beforeFrom, beforeTo)
	if err != nil {
		return out, false, err
	}
	after, err := s.db.LaneWindowBetween(area, lane, afterFrom, afterTo)
	if err != nil {
		return out, false, err
	}
	out.NBefore, out.NAfter = before.Samples, after.Samples
	out.DaysBefore, out.DaysAfter = before.Days, after.Days
	out.BelowMinN = before.Samples < BoardMinSamples || after.Samples < BoardMinSamples

	rate := func(w *robotconfidence.LaneWindow) float64 {
		if w.Samples == 0 {
			return 0
		}
		return float64(w.SentinelSamples) / float64(w.Samples)
	}
	out.NoEstimateBefore, out.NoEstimateAfter = rate(before), rate(after)
	if d := out.NoEstimateAfter - out.NoEstimateBefore; d > noEstimateMovedMaterially || d < -noEstimateMovedMaterially {
		out.SuppressP50 = true
		out.Suppressed = fmt.Sprintf("the no-estimate rate moved %.0f points",
			(out.NoEstimateAfter-out.NoEstimateBefore)*100)
	}

	if v, ok := before.PercentileEstimate(0.50); ok {
		out.P50Before = &v
	}
	if v, ok := after.PercentileEstimate(0.50); ok {
		out.P50After = &v
	}

	// The plant over the SAME days, so the comparison is like for like.
	pb, err := s.db.PlantWindowBetween(beforeFrom, beforeTo)
	if err != nil {
		return out, false, err
	}
	pa, err := s.db.PlantWindowBetween(afterFrom, afterTo)
	if err != nil {
		return out, false, err
	}
	if b, ok1 := pb.PercentileEstimate(0.50); ok1 {
		if a, ok2 := pa.PercentileEstimate(0.50); ok2 {
			d := a - b
			out.PlantDelta = &d
		}
	}
	return out, true, nil
}
