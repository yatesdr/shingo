package robotconfidence

import (
	"database/sql"
	"fmt"
	"sort"
	"time"

	"shingocore/scenemap"
)

// The nightly roll-up. Raw samples expire; these aggregates do not, and they
// cannot be rebuilt once the rows behind them are gone — which is why the job
// ships with the collection rather than after it.

// RollUpConfig carries the tunables the job reads. Coverage is separate
// because it defines the statistic rather than tuning the deployment; see
// robotconfidence.go.
type RollUpConfig struct {
	// SnapTolerance is how far (metres) a sample may sit from a lane and still
	// be on it; Core's config sets it (RobotConfidenceConfig's
	// SnapToleranceMetres, 2.0 by default). The snap runs against the real
	// curve, so it carries no allowance for a chord's error, and a wider one
	// starts to admit off-network positions.
	SnapTolerance float64
	// BaselineDays is the trailing window the fleet median is computed over.
	BaselineDays int
	Coverage     Coverage
	// Versions resolves which geometry a lane had when a sample was taken.
	// Required: version_id is NOT NULL, so a roll-up without one would
	// quarantine every sample and write nothing, a lost day reported as
	// success; RollUp returns an error instead.
	Versions VersionResolver
	// AreaClasses labels each zone row with the kind of zone it describes.
	// Optional, unlike Versions: a missing class resolver costs one
	// descriptive column while the zone statistics stay correct.
	// PIN: TestRollUp_ZonesAreStillWrittenWithNoClassResolver
	AreaClasses AreaClassResolver
}

// RollUpResult reports what the job did, for the caller's log line.
type RollUpResult struct {
	Day       time.Time
	RobotRows int
	// LaneRows and LanesFailOnly count per-lane rows (the undirected lane, not
	// the directed segment).
	LaneRows    int
	AreaRows    int
	SamplesRead int
	Orphans     int
	// MapMismatch counts samples quarantined for having been taken on a
	// different map than the fleet's majority. Logged on every run because
	// a non-zero value here means a robot is out of step with the scene the
	// numbers are computed against, and nothing else in the system can see
	// that.
	MapMismatch int
	// UnkeyableEdges counts scene edges that carry no endpoint names and so
	// cannot be aggregated onto a physical lane; UnkeyableSamples counts the
	// readings that landed on one. Both, because one alone is ambiguous:
	// four defective edges nobody drives is a housekeeping note, four that
	// carry a shift's traffic is a hole in the data. Non-zero means scene
	// sync wrote a row it could not name — see Segment.Keyable.
	UnkeyableEdges   int
	UnkeyableSamples int
	// UnversionedSamples counts readings on a lane that has no geometry
	// version at all: the scene sync has not versioned it, a defect to
	// surface rather than a hole to carry in a key. A versioned lane covers
	// every reading, since its first version opens at
	// sceneversion.beginningOfTime.
	UnversionedSamples int
	// UnattributedSamples counts readings held out for a reloc_status that is
	// neither SUCCESS nor FAILED (state 3, COMPLETED): read, and in no
	// statistic.
	// PIN: TestRollUp_PlantDailyRecordsWhatHasNoLane
	UnattributedSamples int
	ResidualsNull       int
	LanesFailOnly       int
	// LaneRobotRows counts per-lane-per-robot rows. Same lifetime as
	// LaneRows (kept forever); same pass, just keyed by vehicle too. See
	// lane_robot_confidence_daily.
	LaneRobotRows int
}

// dayKey truncates to the UTC day the partitions are cut on. Not plant-local,
// so a plant's shift can land in two rows; for the trend questions these
// tables answer a consistent 24-hour bucket is what matters, and incident
// forensics reads the raw samples, which keep their timestamps.
func dayKey(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// accum is a running count and sum, resolved to a CellStat at the end.
type accum struct {
	n   int
	sum float64
}

func (a *accum) add(v float64) { a.n++; a.sum += v }

func (a accum) stat() CellStat {
	if a.n == 0 {
		return CellStat{}
	}
	return CellStat{N: a.n, Mean: a.sum / float64(a.n)}
}

// RollUp computes and stores one day's aggregates.
//
// Run this BEFORE the retention drop. With a 14-day raw window and a 14-day
// baseline there is slack, but the ordering is made explicit at the call site
// rather than left to depend on it.
func RollUp(db *sql.DB, day time.Time, cfg RollUpConfig) (RollUpResult, error) {
	res := RollUpResult{Day: dayKey(day)}

	segments, err := LoadSegments(db)
	if err != nil {
		return res, err
	}
	// Unkeyable edges stay in the index (Segment.Keyable), so their samples do
	// not snap to a neighbour; counted so the defect is a number in the log.
	for _, s := range segments {
		if !s.Keyable() {
			res.UnkeyableEdges++
		}
	}
	index := NewSegmentIndex(segments)

	from := dayKey(day)
	to := from.AddDate(0, 0, 1)

	// ── Pass 1: the day being rolled up ────────────────────────────────────
	// dayRC and the lane statistics take reloc_status 1 only: a robot sitting
	// in FAILED at a charge point would drag that place down for every healthy
	// robot passing through.
	// PIN: TestRollUp_FailedSamplesDoNotEnterTheMean

	// The fleet's majority map for the day; a sample on another map is
	// quarantined. A whole-fleet change of map mid-day quarantines the
	// minority half, the conservative direction.
	// PIN: TestRollUp_SamplesFromAnotherMapAreQuarantined
	fleetMap, err := FleetMapMode(db, from, to)
	if err != nil {
		return res, err
	}

	// The version index resolves, per sample, which geometry the lane had when
	// the reading was taken, loaded once for the window. A missing resolver is
	// an error, not a degraded mode (RollUpConfig.Versions).
	if cfg.Versions == nil {
		return res, fmt.Errorf(
			"robot confidence: roll-up has no version resolver; every sample " +
				"would be quarantined and the day would silently produce no rows")
	}
	versions, err := cfg.Versions.Load(db, from, to)
	if err != nil {
		return res, err
	}

	a := newDayAccum()

	err = ScanSamples(db, from, to, func(s RawSample) {
		res.SamplesRead++
		a.robotSeen[s.VehicleID] = true

		seg, onPath := index.Nearest(s.X, s.Y, cfg.SnapTolerance)
		if !onPath {
			res.Orphans++
		}

		// -- gates that disqualify the reading, not just its lane -----------
		// A foreign-map reading is not a reading of this plant, so it counts
		// nowhere below. An empty hash (a row written before the column) is
		// not a mismatch. The lane quarantines come after the robot and zone
		// figures, which a reading with no nameable lane still feeds.
		if fleetMap != "" && s.MapMD5 != "" && s.MapMD5 != fleetMap {
			res.MapMismatch++
			a.robotMismatch[s.VehicleID]++
			if onPath && seg.Keyable() {
				if v := versions.At(seg.Area, seg.Lane(), s.SampledAt); v != nil {
					a.laneMismatch[versionedKey(seg.Key(), v)]++
				}
			}
			return
		}

		if s.RelocStatus == 0 {
			// The confidence value cannot be trusted; the failure can. Counted
			// with its distinct robots, never averaged: fourteen failures by one
			// robot is a robot problem, by six robots a place problem.
			if onPath && seg.Keyable() {
				if v := versions.At(seg.Area, seg.Lane(), s.SampledAt); v != nil {
					key := versionedKey(seg.Key(), v)
					a.segFailed[key]++
					if a.segFailedRobots[key] == nil {
						a.segFailedRobots[key] = map[string]bool{}
					}
					a.segFailedRobots[key][s.VehicleID] = true
				}
			}
			return
		}
		if s.RelocStatus != 1 {
			// COMPLETED: settled but unconfirmed. Held out of every statistic
			// and counted (UnattributedSamples).
			res.UnattributedSamples++
			return
		}

		// -- the robot's own figure -----------------------------------------
		// Over the readings it produced: a no-estimate is left out rather than
		// counted as zero, since a robot is not degraded by a zone the plant
		// cannot localize in. Orphans and unkeyed or unversioned readings stay.
		// PIN: TestRollUp_LaneQuarantineDoesNotErasyTheRobotsOwnReading
		if !s.NoEstimate() {
			a.robotVals[s.VehicleID] = append(a.robotVals[s.VehicleID], s.Confidence)
		}

		// -- zone attribution: one reading, many zones ----------------------
		// Independent of the lane: a reading that snapped to nothing still
		// happened in zones the robot named (rbk_report.area_ids), normalised
		// because the robot says "8" and the map "08".
		// PIN: TestRollUp_ZonesCountReadingsThatSnappedToNoLane
		for _, raw := range s.AreaIDs {
			id := scenemap.NormalizeAreaID(raw)
			if id == "" {
				continue
			}
			if a.areaRobots[id] == nil {
				a.areaRobots[id] = map[string]bool{}
			}
			a.areaRobots[id][s.VehicleID] = true
			if a.areaHist[id] == nil {
				a.areaHist[id] = &Hist{}
			}
			a.areaHist[id].Add(s.Confidence)
			if s.NoEstimate() {
				a.areaAll[id] = append(a.areaAll[id], 0)
				a.areaSentinel[id]++
				if a.areaSentinelRobots[id] == nil {
					a.areaSentinelRobots[id] = map[string]bool{}
				}
				a.areaSentinelRobots[id][s.VehicleID] = true
				continue
			}
			a.areaAll[id] = append(a.areaAll[id], s.Confidence)
			a.areaGood[id] = append(a.areaGood[id], s.Confidence)
		}

		// -- lane attribution ------------------------------------------------
		if !onPath {
			return
		}
		// A reading that landed on an edge with no endpoint names has no lane
		// to be attributed to. Counted and held out of the LANE statistics,
		// never guessed at: keying it on the directed instance name would put
		// it in the same table at a different granularity.
		if !seg.Keyable() {
			res.UnkeyableSamples++
			return
		}
		// The key carries the geometry version, so an edit at 14:00 splits the
		// day into one row per geometry instead of averaging across it.
		versionID := versions.At(seg.Area, seg.Lane(), s.SampledAt)
		if versionID == nil {
			// A lane with no version at all cannot be attributed to a
			// geometry, and inventing one would be the same defect as keying
			// an unnameable edge on its directed name.
			res.UnversionedSamples++
			return
		}
		key := versionedKey(seg.Key(), versionID)

		if a.laneRobots[key] == nil {
			a.laneRobots[key] = map[string]bool{}
		}
		a.laneRobots[key][s.VehicleID] = true
		if a.laneHist[key] == nil {
			a.laneHist[key] = &Hist{}
		}
		a.laneHist[key].Add(s.Confidence)

		// The per-lane-per-robot grain: same accumulation as the lane, keyed by
		// the lane's versioned key + vehicle. The composite key is built once
		// here and used for the all/good/hist/sentinel maps below.
		rkey := key + "\x03" + s.VehicleID
		a.laneRobotKey[rkey] = key
		a.laneRobotVeh[rkey] = s.VehicleID
		if a.laneRobotHist[rkey] == nil {
			a.laneRobotHist[rkey] = &Hist{}
		}
		a.laneRobotHist[rkey].Add(s.Confidence)

		// THE FULL POPULATION, WITH A MISS COUNTED AS THE ZERO IT IS. This is
		// the statistic the map bands, and it is only bandable because it is
		// unconditioned: a lane that returns 0.98 half the time and nothing
		// the rest reads as 0.49 here and as 0.98 in mean_good, and the
		// difference between those two columns is the whole finding.
		if s.NoEstimate() {
			a.laneAll[key] = append(a.laneAll[key], 0)
			a.laneSentinel[key]++
			if a.laneSentinelRobots[key] == nil {
				a.laneSentinelRobots[key] = map[string]bool{}
			}
			a.laneSentinelRobots[key][s.VehicleID] = true
			a.laneRobotAll[rkey] = append(a.laneRobotAll[rkey], 0)
			a.laneRobotSent[rkey]++
			return
		}
		a.laneAll[key] = append(a.laneAll[key], s.Confidence)
		a.laneGood[key] = append(a.laneGood[key], s.Confidence)
		a.laneRobotAll[rkey] = append(a.laneRobotAll[rkey], s.Confidence)
		a.laneRobotGood[rkey] = append(a.laneRobotGood[rkey], s.Confidence)

		// The residual compares robots to each other at the same place, so it
		// reads good ticks only -- a miss is a property of the floor and would
		// otherwise be charged to whichever robot happened to drive there.
		if a.dayRC[s.VehicleID] == nil {
			a.dayRC[s.VehicleID] = map[string]*accum{}
		}
		if a.dayRC[s.VehicleID][key] == nil {
			a.dayRC[s.VehicleID][key] = &accum{}
		}
		a.dayRC[s.VehicleID][key].add(s.Confidence)
	})
	if err != nil {
		return res, err
	}

	// ── Pass 2: the trailing baseline ──────────────────────────────────────
	// A trailing window including this day, not the same day: against a
	// same-day median a plant-wide dip moves the median with it and vanishes.
	// A plant holding fewer raw days than BaselineDays finds less, and the
	// statistic degrades toward same-day rather than failing.
	baseFrom := to.AddDate(0, 0, -cfg.BaselineDays)
	baseRC := map[string]map[string]*accum{}
	err = ScanSamples(db, baseFrom, to, func(s RawSample) {
		if s.RelocStatus != 1 || s.NoEstimate() {
			return
		}
		if fleetMap != "" && s.MapMD5 != "" && s.MapMD5 != fleetMap {
			return
		}
		seg, onPath := index.Nearest(s.X, s.Y, cfg.SnapTolerance)
		if !onPath || !seg.Keyable() {
			return
		}
		// The baseline deliberately does NOT split by version: it is the
		// fleet's typical reading at a place over fourteen days, and a lane
		// that was edited mid-window still describes one piece of floor for
		// the purpose of comparing robots to each other on it.
		key := seg.Key()
		if baseRC[s.VehicleID] == nil {
			baseRC[s.VehicleID] = map[string]*accum{}
		}
		if baseRC[s.VehicleID][key] == nil {
			baseRC[s.VehicleID][key] = &accum{}
		}
		baseRC[s.VehicleID][key].add(s.Confidence)
	})
	if err != nil {
		return res, err
	}

	medians := FleetMedians(resolve(baseRC), cfg.Coverage)

	// ── Write the robot rows ───────────────────────────────────────────────
	if err := a.writeRobotRows(db, from, medians, cfg.Coverage, &res); err != nil {
		return res, err
	}

	if err := a.writeLaneRows(db, from, &res); err != nil {
		return res, err
	}

	if err := a.writeLaneRobotRows(db, from, &res); err != nil {
		return res, err
	}

	// -- Write the zone rows ------------------------------------------------
	// writeAreaRows' doc says why the rows overlap. The class label is
	// resolved at the day being rolled up, not at now.
	// PIN: TestRollUp_ZoneClassComesFromTheMapAsItWasThatDay
	var classes map[string]string
	if cfg.AreaClasses != nil {
		var cerr error
		classes, cerr = cfg.AreaClasses.ClassesAt(db, from)
		if cerr != nil {
			// The error is dropped, not logged: a missing label must not
			// cost the measurement.
			classes = nil
		}
	}
	if err := a.writeAreaRows(db, from, classes, &res); err != nil {
		return res, err
	}

	// -- Write the plant row ------------------------------------------------
	// Last, because it records what the rest of this function did; it is also
	// the marker PendingDays reads as "this day is done".
	if err := UpsertPlantDaily(db, PlantDaily{
		Day:                 from,
		SamplesRead:         res.SamplesRead,
		OrphanSamples:       res.Orphans,
		UnkeyableEdges:      res.UnkeyableEdges,
		UnkeyableSamples:    res.UnkeyableSamples,
		UnversionedSamples:  res.UnversionedSamples,
		MapMismatchSamples:  res.MapMismatch,
		UnattributedSamples: res.UnattributedSamples,
		RobotRows:           res.RobotRows,
		LaneRows:            res.LaneRows,
		AreaRows:            res.AreaRows,
		LaneRobotRows:       res.LaneRobotRows,
		ResidualsNull:       res.ResidualsNull,
		LanesFailOnly:       res.LanesFailOnly,
	}); err != nil {
		return res, err
	}
	return res, nil
}

// sortedKeys returns a set's members in a stable order.
//
// Sorted rather than map-iteration order so the stored array is
// deterministic: an upsert that rewrites the same day must produce the same
// row, or a diff of two roll-up runs is full of noise that is only ordering.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// resolve converts the running accumulators to finished CellStats.
func resolve(in map[string]map[string]*accum) map[string]map[string]CellStat {
	out := make(map[string]map[string]CellStat, len(in))
	for robot, segs := range in {
		m := make(map[string]CellStat, len(segs))
		for seg, a := range segs {
			m[seg] = a.stat()
		}
		out[robot] = m
	}
	return out
}

// String renders the result as the job's one-line summary.
func (r RollUpResult) String() string {
	return fmt.Sprintf(
		"day=%s robots=%d lanes=%d lane_robot=%d areas=%d samples=%d orphans=%d map_mismatch=%d "+
			"unkeyable_edges=%d unkeyable_samples=%d unversioned_samples=%d "+
			"unattributed_samples=%d residuals_null=%d fail_only_lanes=%d",
		r.Day.Format("2006-01-02"), r.RobotRows, r.LaneRows, r.LaneRobotRows, r.AreaRows,
		r.SamplesRead, r.Orphans, r.MapMismatch,
		r.UnkeyableEdges, r.UnkeyableSamples, r.UnversionedSamples,
		r.UnattributedSamples, r.ResidualsNull, r.LanesFailOnly)
}

// dayAccum is every accumulator the sample pass fills and the writers drain:
// one value per grain (lane, zone, robot, lane-robot), filled by one pass and
// read by one set of writers, so adding a grain is one place.
type dayAccum struct {
	dayRC              map[string]map[string]*accum // robot -> lane -> accum (good ticks)
	laneAll            map[string][]float64         // lane -> every tick, misses as 0
	laneGood           map[string][]float64         // lane -> ticks that produced a number
	laneRobots         map[string]map[string]bool
	laneSentinel       map[string]int
	laneSentinelRobots map[string]map[string]bool
	laneMismatch       map[string]int
	segFailed          map[string]int // lane -> reloc_status = 0 count
	segFailedRobots    map[string]map[string]bool
	robotVals          map[string][]float64
	robotSeen          map[string]bool
	robotMismatch      map[string]int
	// Zone accumulators. Keyed on the NORMALISED area id, so the robot "8" and
	// the map "08" are one zone rather than two that never join.
	areaAll            map[string][]float64
	areaGood           map[string][]float64
	areaRobots         map[string]map[string]bool
	areaSentinel       map[string]int
	areaSentinelRobots map[string]map[string]bool
	// The distributions. Built alongside the raw slices rather than derived
	// from them afterwards, so the histogram sees exactly the population the
	// percentiles are taken over -- deriving it later is how the two drift.
	laneHist map[string]*Hist
	areaHist map[string]*Hist
	// Per-lane-per-robot grain, for the map's ?robot= filter. Keyed by the
	// lane's versioned key + vehicle_id, so it is a finer cut of the SAME
	// conditioned population laneHist accumulates over (orphan/unkeyable/
	// unversioned samples have already returned above). The snap already ran
	// for the lane; this reuses its result and adds map entries, nothing more.
	laneRobotAll  map[string][]float64
	laneRobotGood map[string][]float64
	laneRobotHist map[string]*Hist
	laneRobotSent map[string]int
	laneRobotKey  map[string]string // composite key -> lane versioned key (for splitVersionedKey)
	laneRobotVeh  map[string]string // composite key -> vehicle_id
}

func newDayAccum() *dayAccum {
	return &dayAccum{
		dayRC:              map[string]map[string]*accum{},
		laneAll:            map[string][]float64{},
		laneGood:           map[string][]float64{},
		laneRobots:         map[string]map[string]bool{},
		laneSentinel:       map[string]int{},
		laneSentinelRobots: map[string]map[string]bool{},
		laneMismatch:       map[string]int{},
		segFailed:          map[string]int{},
		segFailedRobots:    map[string]map[string]bool{},
		robotVals:          map[string][]float64{},
		robotSeen:          map[string]bool{},
		robotMismatch:      map[string]int{},
		areaAll:            map[string][]float64{},
		areaGood:           map[string][]float64{},
		areaRobots:         map[string]map[string]bool{},
		areaSentinel:       map[string]int{},
		areaSentinelRobots: map[string]map[string]bool{},
		laneHist:           map[string]*Hist{},
		areaHist:           map[string]*Hist{},
		laneRobotAll:       map[string][]float64{},
		laneRobotGood:      map[string][]float64{},
		laneRobotHist:      map[string]*Hist{},
		laneRobotSent:      map[string]int{},
		laneRobotKey:       map[string]string{},
		laneRobotVeh:       map[string]string{},
	}
}

// writeAreaRows writes one row per zone touched today.
//
// ONE READING CAN BE IN SEVERAL ZONES, so these rows do not partition the
// day and their `samples` does not sum to SamplesRead. SEER areas overlap
// by design; the robot reports membership as a list and this preserves it.
//
// The class label is resolved AT THE DAY being rolled up, not at now. A
// zone re-declared between then and now describes a different thing, and
// stamping last Tuesday with today's class is the defect the lane
// versioning exists to prevent, one table over.
func (a *dayAccum) writeAreaRows(db *sql.DB, from time.Time, classes map[string]string, res *RollUpResult) error {
	for id, all := range a.areaAll {
		good := a.areaGood[id]
		row := AreaDaily{
			Day:             from,
			AreaName:        id,
			ClassName:       classes[id],
			Samples:         len(all),
			SamplesGood:     len(good),
			Robots:          len(a.areaRobots[id]),
			RobotsSeen:      sortedKeys(a.areaRobots[id]),
			SentinelSamples: a.areaSentinel[id],
			SentinelRobots:  len(a.areaSentinelRobots[id]),
		}
		if h := a.areaHist[id]; h != nil {
			row.ConfHist = *h
		}
		row.P05, row.P25, row.P50, row.P75, row.P95 = percentilesOf(all)
		row.MeanGood, row.MinConf = goodStatsOf(good)
		// len(good) == 0 leaves MeanGood and MinConf NULL rather than 0.0: a
		// zone where every reading was a no-estimate has no valid reading to
		// average, and 0.0 would read as a catastrophic measurement rather
		// than an absent one. That zone is the most important one on the map.
		if err := UpsertAreaDaily(db, row); err != nil {
			return err
		}
		res.AreaRows++
	}
	return nil
}

// writeLaneRobotRows writes the lane-per-robot grain.
//
// SAME SAMPLES, DIFFERENT DENOMINATOR. The lane row above answers "how is
// this lane"; this row answers "how is this lane AS THIS ROBOT SEES IT",
// which is the view the map switches to when an operator picks one AMR.
// The lane is the union of its robots and the robot is the union of its
// lanes, and neither union recovers the intersection — so this grain is
// its own row, written on the same single pass, not a GROUP BY in SQL.
func (a *dayAccum) writeLaneRobotRows(db *sql.DB, from time.Time, res *RollUpResult) error {
	for rkey := range a.laneRobotKey {
		all := a.laneRobotAll[rkey]
		good := a.laneRobotGood[rkey]
		laneKey, versionID := splitVersionedKey(a.laneRobotKey[rkey])
		area, lane := SplitKey(laneKey)
		row := LaneRobotDaily{
			Day:             from,
			Area:            area,
			Lane:            lane,
			VehicleID:       a.laneRobotVeh[rkey],
			Samples:         len(all),
			SamplesGood:     len(good),
			SentinelSamples: a.laneRobotSent[rkey],
			VersionID:       versionID,
		}
		if h := a.laneRobotHist[rkey]; h != nil {
			row.ConfHist = *h
		}
		row.P05, row.P25, row.P50, row.P75, row.P95 = percentilesOf(all)
		row.MeanGood, row.MinConf = goodStatsOf(good)
		if err := UpsertLaneRobotDaily(db, row); err != nil {
			return err
		}
		res.LaneRobotRows++
	}
	return nil
}

// writeLaneRows writes one row per lane touched today. The key set is the
// union of the failed, mismatched and valid-reading maps (segFailed,
// laneMismatch, laneAll): a lane whose every sample was a localization
// failure has no valid reading, and walking laneAll alone would drop it, the
// worst place on the floor, while every other case came out right. A GROUP BY
// over valid samples has the same trap.
// PIN: TestRollUp_FailureOnlySegmentStillGetsARow
func (a *dayAccum) writeLaneRows(db *sql.DB, from time.Time, res *RollUpResult) error {
	keys := make(map[string]bool, len(a.laneAll)+len(a.segFailed))
	for _, m := range []map[string]int{a.segFailed, a.laneMismatch} {
		for key := range m {
			keys[key] = true
		}
	}
	for key := range a.laneAll {
		keys[key] = true
	}
	for key := range keys {
		all := a.laneAll[key]
		good := a.laneGood[key]
		failed := a.segFailed[key]
		// No row for a lane nobody drove. Every key above comes from a map
		// entry holding a reading, so this should never fire.
		if len(all) == 0 && failed == 0 && a.laneMismatch[key] == 0 {
			continue
		}
		row := LaneDaily{
			Day:                from,
			Samples:            len(all),
			SamplesGood:        len(good),
			Robots:             len(a.laneRobots[key]),
			RobotsSeen:         sortedKeys(a.laneRobots[key]),
			SentinelSamples:    a.laneSentinel[key],
			SentinelRobots:     len(a.laneSentinelRobots[key]),
			RelocFailedSamples: failed,
			RelocFailedRobots:  len(a.segFailedRobots[key]),
			MapMismatchSamples: a.laneMismatch[key],
		}
		if h := a.laneHist[key]; h != nil {
			row.ConfHist = *h
		}
		laneKey, versionID := splitVersionedKey(key)
		row.Area, row.Lane = SplitKey(laneKey)
		row.VersionID = versionID
		row.P05, row.P25, row.P50, row.P75, row.P95 = percentilesOf(all)
		row.MeanGood, row.MinConf = goodStatsOf(good)
		if len(good) == 0 {
			// Nothing to average: every measure over the good population
			// stays NULL, not 0.0, which would read as catastrophic. The row
			// is still written, since an absent row reads as fine.
			res.LanesFailOnly++
		}
		if err := UpsertLaneDaily(db, row); err != nil {
			return err
		}
		res.LaneRows++
	}
	return nil
}

// writeRobotRows writes one row per robot seen today, scoring each robot's
// residual against the fleet median for the same lane.
func (a *dayAccum) writeRobotRows(
	db *sql.DB, from time.Time, medians map[string]float64, cov Coverage, res *RollUpResult,
) error {
	dayStats := resolve(a.dayRC)
	for robot := range a.robotSeen {
		row := RobotDaily{Day: from, VehicleID: robot, MapMismatchSamples: a.robotMismatch[robot]}

		vals := a.robotVals[robot]
		row.Samples = len(vals)
		if len(vals) > 0 {
			mean := Mean(vals)
			p05 := Percentile(vals, 0.05)
			row.Mean, row.P05 = &mean, &p05
		}

		residual, cells, ok := Residual(dayStats[robot], medians, cov)
		row.Cells = cells
		if ok {
			row.Residual = &residual
		} else {
			// Left NULL on purpose. A robot compared to its peers in too few
			// places has not scored 0.0 — it has not been scored.
			res.ResidualsNull++
		}
		if err := UpsertRobotDaily(db, row); err != nil {
			return err
		}
		res.RobotRows++
	}
	return nil
}

// percentilesOf is the five-number summary of a day's readings, or five nils
// when there were none: NULL, not 0.0, which is a real confidence meaning
// "catastrophic", while a lane nobody drove did not drive badly. The lane,
// lane-robot and zone writers share it.
func percentilesOf(all []float64) (p05, p25, p50, p75, p95 *float64) {
	if len(all) == 0 {
		return nil, nil, nil, nil, nil
	}
	a, b, c := Percentile(all, 0.05), Percentile(all, 0.25), Percentile(all, 0.50)
	d, e := Percentile(all, 0.75), Percentile(all, 0.95)
	return &a, &b, &c, &d, &e
}

// goodStatsOf is the mean and floor of the readings that produced a number, or
// nils when none did. Same NULL-not-zero rule as percentilesOf.
func goodStatsOf(good []float64) (mean, minConf *float64) {
	if len(good) == 0 {
		return nil, nil
	}
	m, lo := Mean(good), Min(good)
	return &m, &lo
}
