package robotconfidence

import (
	"database/sql"
	"fmt"
	"regexp"
	"time"
)

// SQL shell for the localization-confidence tables (store/schema/baseline.sql).
// The analytical math is robotconfidence.go's pure functions; this file only
// reads and writes. Same split as store/heartbeat.

// The two partitioned sample tables. Exported so the boot/nightly wiring in
// cmd/shingocore can name them without restating string literals.
const (
	TableSamples = "robot_confidence_samples"
	TableLow     = "robot_confidence_low"
)

// partitionedTables is the allow-list for every function that interpolates a
// table name into DDL. Table names cannot be bound as query parameters, so
// the only safe construction is one that can never carry a caller's string
// through to the server.
var partitionedTables = map[string]bool{TableSamples: true, TableLow: true}

// Sample is one stored localization reading, one field per column of
// TableSamples. RelocStatus has no harmless zero (0 is FAILED), so a caller
// sets it: InsertBatch writes whatever it holds, and the column carries no
// DEFAULT, so an INSERT that leaves the column out fails rather than recording
// a pose nobody observed.
// PIN: TestSamples_RelocStatusHasNoDefault
type Sample struct {
	VehicleID      string
	SampledAt      time.Time
	Confidence     float64
	X              float64
	Y              float64
	Angle          float64
	RDSStation     string
	LastRDSStation string
	OrderID        int64
	OnTask         bool
	Blocked        bool
	RelocStatus    int
	// AreaIDs is the robot's advanced-area membership at sample time: what
	// separates "this zone has no localization" from "this robot is lost",
	// since a confidence of -0.0 inside a known area is the vendor saying it
	// has no estimate there. InsertBatch writes an empty slice for a robot in
	// no area; NULL means the row predates the column.
	AreaIDs []string
	// MapMD5 is the hash of the map this robot was localizing against when
	// the reading was taken. A fleet is not always on one map, and this is
	// what lets RollUp quarantine a reading snapped against a scene built
	// from another map; nothing else records it afterwards.
	// PIN: TestRollUp_SamplesFromAnotherMapAreQuarantined
	MapMD5 string
	// AlarmCodes are the robot's active alarm codes at sample time. Elsewhere
	// they are kept only at mission endpoints (mission_telemetry), so this
	// column is what joins a no-estimate reading to the alarm beside it (54018,
	// "reflectors in map not enough", names the zones it complains about).
	// []int32, not []int: pgx has an int4 array codec, and int has no fixed
	// Postgres partner; that a slice binds through the database/sql shim is
	// asserted by a round trip, not assumed.
	// PIN: TestSamples_MapMD5AndAlarmCodesRoundTrip
	AlarmCodes []int32
}

const insertSampleSQL = `INSERT INTO %s
	(vehicle_id, sampled_at, confidence, x, y, angle, rds_station, last_rds_station, order_id, on_task, blocked, reloc_status, area_ids, map_md5, alarm_codes)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`

// InsertBatch writes one poll tick's samples in one transaction, the batch
// committing or failing whole, double-writing anything below lowThreshold
// into TableLow: one Exec per sample, and one more per low one. Written at
// sample time rather than copied before a drop, because the low trail
// outlives raw retention by months as the forensic record, and a failed
// nightly copy would lose the only rows still wanted in ninety days.
func InsertBatch(db *sql.DB, samples []Sample, lowThreshold float64) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("robot confidence: begin: %w", err)
	}
	defer tx.Rollback() // no-op after Commit

	rawStmt, err := tx.Prepare(fmt.Sprintf(insertSampleSQL, TableSamples))
	if err != nil {
		return fmt.Errorf("robot confidence: prepare raw: %w", err)
	}
	defer rawStmt.Close()

	var lowStmt *sql.Stmt
	for _, s := range samples {
		// areaIDs is normalised to a non-nil empty slice so the column is
		// written as '{}' ("in no area", an observation) rather than NULL
		// ("not collected", which this writer never means).
		areaIDs := s.AreaIDs
		if areaIDs == nil {
			areaIDs = []string{}
		}
		// Same rule for alarms: '{}' is "we looked and there were none",
		// NULL would be "we did not look". The writer always looked.
		alarms := s.AlarmCodes
		if alarms == nil {
			alarms = []int32{}
		}
		if _, err := rawStmt.Exec(s.VehicleID, s.SampledAt, s.Confidence, s.X, s.Y, s.Angle,
			s.RDSStation, s.LastRDSStation, s.OrderID, s.OnTask, s.Blocked, s.RelocStatus, areaIDs,
			s.MapMD5, alarms); err != nil {
			return fmt.Errorf("robot confidence: insert sample: %w", err)
		}
		if s.Confidence >= lowThreshold {
			continue
		}
		if lowStmt == nil {
			lowStmt, err = tx.Prepare(fmt.Sprintf(insertSampleSQL, TableLow))
			if err != nil {
				return fmt.Errorf("robot confidence: prepare low: %w", err)
			}
			defer lowStmt.Close()
		}
		if _, err := lowStmt.Exec(s.VehicleID, s.SampledAt, s.Confidence, s.X, s.Y, s.Angle,
			s.RDSStation, s.LastRDSStation, s.OrderID, s.OnTask, s.Blocked, s.RelocStatus, areaIDs,
			s.MapMD5, alarms); err != nil {
			return fmt.Errorf("robot confidence: insert low: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("robot confidence: commit: %w", err)
	}
	return nil
}

// ── Partition lifecycle ────────────────────────────────────────────────────

// EnsurePartitions creates today's and tomorrow's partitions on both sample
// tables if absent, so an INSERT does not fall through a day boundary into a
// missing partition. Idempotent; Core runs it at boot and on each hourly pass
// (cmd/shingocore). Daily, not monthly like store/heartbeat: retention is in
// days, and a partition can only be dropped once its whole span has aged out.
func EnsurePartitions(db *sql.DB, ref time.Time) error {
	for _, table := range []string{TableSamples, TableLow} {
		for _, d := range []time.Time{ref, ref.AddDate(0, 0, 1)} {
			if err := createDayPartition(db, table, d); err != nil {
				return err
			}
		}
	}
	return nil
}

func createDayPartition(db *sql.DB, table string, day time.Time) error {
	if !partitionedTables[table] {
		return fmt.Errorf("robot confidence: not a partitioned table: %q", table)
	}
	start := day.UTC().Truncate(24 * time.Hour)
	end := start.AddDate(0, 0, 1)
	name := partitionName(table, start)
	// name and bounds derive from validated date components and an
	// allow-listed table, not from user input.
	q := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')`,
		name, table, start.Format("2006-01-02"), end.Format("2006-01-02"))
	if _, err := db.Exec(q); err != nil {
		return fmt.Errorf("create partition %s: %w", name, err)
	}
	return nil
}

// partitionName is store/heartbeat.partitionName's <table>_YYYY_MM form with a
// day component, so partitions should keep one naming convention.
func partitionName(table string, day time.Time) string {
	return fmt.Sprintf("%s_%04d_%02d_%02d", table, day.Year(), int(day.Month()), day.Day())
}

var partitionSuffixRe = regexp.MustCompile(`_(\d{4})_(\d{2})_(\d{2})$`)

// DropOldPartitions drops partitions of table whose day ends before
// now-keepDays, and returns how many went. DROP, not DELETE, which is why the
// tables are partitioned: a dropped partition is instant and leaves no dead
// tuples. Retention is the dial in this design: a config edit and the next
// pass, with no rewrite or backfill.
// PIN: TestPartitions_DropTakesOnlyAgedDays
func DropOldPartitions(db *sql.DB, table string, keepDays int, now time.Time) (int, error) {
	if !partitionedTables[table] {
		return 0, fmt.Errorf("robot confidence: not a partitioned table: %q", table)
	}
	cutoff := now.UTC().AddDate(0, 0, -keepDays).Truncate(24 * time.Hour)
	rows, err := db.Query(`SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = $1`, table)
	if err != nil {
		return 0, fmt.Errorf("list partitions of %s: %w", table, err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return 0, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	dropped := 0
	for _, name := range names {
		m := partitionSuffixRe.FindStringSubmatch(name)
		if m == nil {
			// Not a partition this code named. Leave it alone rather than
			// guess — an unrecognised child is somebody else's business.
			continue
		}
		var y, mo, d int
		if _, err := fmt.Sscanf(m[1]+" "+m[2]+" "+m[3], "%d %d %d", &y, &mo, &d); err != nil {
			continue
		}
		start := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
		// The partition covers [start, start+1d); it is expendable once its
		// whole span is older than the cutoff.
		if !start.Before(cutoff) {
			continue
		}
		if _, err := db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s`, name)); err != nil {
			return dropped, fmt.Errorf("drop partition %s: %w", name, err)
		}
		dropped++
	}
	return dropped, nil
}

// ── Reads for the roll-up ──────────────────────────────────────────────────

// RawSample is one row as the roll-up reads it back: only the columns the
// aggregation needs.
type RawSample struct {
	VehicleID string
	// SampledAt is when the reading was taken, and the roll-up needs it to
	// resolve WHICH geometry the lane had at that instant. A day is no
	// longer a fine enough grain for that: maps are edited close to daily,
	// so an edit at 14:00 splits the day into two geometries and a row that
	// averaged across it would be a blend presented as a measurement.
	SampledAt   time.Time
	Confidence  float64
	X           float64
	Y           float64
	RelocStatus int
	// MapMD5 is the map this robot was localizing against. Empty on rows
	// written before the column, which means "not collected", never "no map",
	// and the roll-up does not quarantine on it.
	MapMD5 string
	// AreaIDs are the declared map areas the robot reported itself inside, as
	// the vendor sees them, so the zone roll-up attributes rather than
	// re-derives from polygons (which would say where the robot was, not
	// where it thought it was). SEER areas overlap, so a reading can be in
	// several and zone totals do not sum to the plant's. Stored unpadded as
	// the wire sends it ("8") where the map stores "08": compare through
	// scenemap.NormalizeAreaID. NULL means the row predates the column.
	AreaIDs []string
}

// NoEstimate reports whether the tick produced no position estimate: the
// vendor publishes literal -0.0 confidence when it cannot compute a pose,
// almost always inside a declared ReflectorArea, and its colour bands (>0.8,
// >0.3, >0) leave exactly zero out too. `<= 0`, not `== 0`, because the wire
// value is negative zero and the test must not hang on IEEE sign surviving the
// driver; genuine readings sit well clear of zero.
func (s RawSample) NoEstimate() bool { return s.Confidence <= 0 }

// ScanSamples streams rows in [from, to) to fn without materialising the
// window: the baseline pass covers fourteen days. Whether a caller's
// accumulators stay small is the caller's: RollUp's baseline pass keeps one
// accum per robot and lane, its day pass every reading of the day.
//
// A stored figure that is not a confidence is skipped: the write rule refuses
// one now, but a row from before it did stays for the retention window, and one
// is enough to swamp a fourteen-day mean.
// PIN: TestCatchUp_SkipsAStoredInvalidReading
func ScanSamples(db *sql.DB, from, to time.Time, fn func(RawSample)) error {
	rows, err := db.Query(
		`SELECT vehicle_id, sampled_at, confidence, x, y, reloc_status,
		        coalesce(map_md5, ''), coalesce(area_ids, '{}')
		 FROM `+TableSamples+`
		 WHERE sampled_at >= $1 AND sampled_at < $2`, from, to)
	if err != nil {
		return fmt.Errorf("scan samples: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s RawSample
		// area_ids arrives as Postgres's array LITERAL, not as a slice: the
		// pgx database/sql shim binds []string on the way in and cannot scan
		// one on the way out. See parsePGTextArray.
		var areaIDs string
		if err := rows.Scan(&s.VehicleID, &s.SampledAt, &s.Confidence, &s.X, &s.Y,
			&s.RelocStatus, &s.MapMD5, &areaIDs); err != nil {
			return err
		}
		if !ValidConfidence(s.Confidence) {
			continue
		}
		s.AreaIDs = parsePGTextArray(areaIDs)
		fn(s)
	}
	return rows.Err()
}

// FleetMapMode returns the map hash the most samples in [from, to) were taken
// against, the fleet's majority map for the window. Empty hashes (rows written
// before the column) do not vote, or "unknown" would win and quarantine every
// robot that knows its map; an empty return means nothing is known, and the
// caller quarantines nothing. Ties break on the hash, so the result is
// deterministic.
// PIN: TestRollUp_MissingMapHashIsNotAMismatch
func FleetMapMode(db *sql.DB, from, to time.Time) (string, error) {
	rows, err := db.Query(
		`SELECT map_md5, count(*) FROM `+TableSamples+`
		  WHERE sampled_at >= $1 AND sampled_at < $2
		    AND map_md5 IS NOT NULL AND map_md5 <> ''
		  GROUP BY map_md5`, from, to)
	if err != nil {
		return "", fmt.Errorf("fleet map mode: %w", err)
	}
	defer rows.Close()
	best, bestN := "", 0
	for rows.Next() {
		var md5 string
		var n int
		if err := rows.Scan(&md5, &n); err != nil {
			return "", err
		}
		if n > bestN || (n == bestN && md5 < best) {
			best, bestN = md5, n
		}
	}
	return best, rows.Err()
}

// LoadSegments reads the synced scene's path segments for snapping: the
// endpoint names, which make the undirected lane key (Segment.Lane), and the
// control handles, which make the snap run against the curve.
// Scar: robotconfidence-load-segments-handles
func LoadSegments(db *sql.DB) ([]Segment, error) {
	rows, err := db.Query(
		`SELECT area_name, instance_name, from_name, to_name,
		        from_x, from_y, to_x, to_y,
		        ctrl1_x, ctrl1_y, ctrl2_x, ctrl2_y
		   FROM scene_edges`)
	if err != nil {
		return nil, fmt.Errorf("load scene edges: %w", err)
	}
	defer rows.Close()
	var out []Segment
	for rows.Next() {
		var s Segment
		if err := rows.Scan(&s.Area, &s.Instance, &s.FromName, &s.ToName,
			&s.FromX, &s.FromY, &s.ToX, &s.ToY,
			&s.Ctrl1X, &s.Ctrl1Y, &s.Ctrl2X, &s.Ctrl2Y); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ── Roll-up writes ─────────────────────────────────────────────────────────

// RobotDaily is one row of robot_confidence_daily. Residual is nil when
// coverage is too thin (Residual's third return); Mean and P05 are nil when
// the robot produced no counted reading that day. NULL has to reach the
// renderer as something other than zero: "not enough data" and "exactly
// average" are opposite findings.
type RobotDaily struct {
	Day       time.Time
	VehicleID string
	Residual  *float64
	Cells     int
	Samples   int
	Mean      *float64
	P05       *float64
	// MapMismatchSamples counts this robot's ticks quarantined for a map the
	// rest of the fleet was not on. On the robot row as well as the lane's,
	// because it is a fact about the robot out of step: a maintenance
	// signal, not a data-quality footnote.
	MapMismatchSamples int
}

// UpsertRobotDaily writes one robot's day, replacing any existing row.
//
// Idempotent on the primary key so the job is safe to re-run for a past day.
// That is not a theoretical nicety: the first time the snap tolerance or the
// coverage thresholds change, every affected day wants recomputing, and a job
// that could only ever append would make that a manual repair.
func UpsertRobotDaily(db *sql.DB, r RobotDaily) error {
	_, err := db.Exec(
		`INSERT INTO robot_confidence_daily
		   (day, vehicle_id, residual, cells, samples, mean, p05, map_mismatch_samples)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		 ON CONFLICT (day, vehicle_id) DO UPDATE SET
		   residual = EXCLUDED.residual, cells = EXCLUDED.cells,
		   samples = EXCLUDED.samples, mean = EXCLUDED.mean, p05 = EXCLUDED.p05,
		   map_mismatch_samples = EXCLUDED.map_mismatch_samples`,
		r.Day, r.VehicleID, r.Residual, r.Cells, r.Samples, r.Mean, r.P05,
		r.MapMismatchSamples)
	if err != nil {
		return fmt.Errorf("upsert robot_confidence_daily: %w", err)
	}
	return nil
}

// LaneDaily is one row of lane_confidence_daily: one physical lane, one day,
// one geometry version. It keeps two populations apart. P05..P95 are over
// every tick, a no-estimate counted as the zero it is: unconditioned, so the
// map bands them. MeanGood and SamplesGood are over the ticks that produced a
// number: conditioned on the thing measured, so never banded on that scale
// (docs/ui-style-guide/06-data-visualization.md, rule 5 "Never band a
// conditioned statistic"). MinConf is over the good ticks. Every measure is a
// pointer: a lane whose every tick failed has no mean, and is written with
// NULLs rather than 0.0 or no row.
// PIN: TestRollUp_NoEstimateCountsAsZeroInTheBandedStatistic
type LaneDaily struct {
	Day time.Time
	// Area and Lane are the key. Lane is the UNDIRECTED endpoint pair, so
	// the two directed rows of a reciprocal pair aggregate as one piece of
	// floor. See Segment.Lane.
	Area string
	Lane string
	// Percentiles over ALL ticks, misses counted as zero.
	P05 *float64
	P25 *float64
	P50 *float64
	P75 *float64
	P95 *float64
	// Samples is every tick that counted toward the percentiles.
	Samples int
	// The conditioned view, kept separately and never banded.
	MeanGood    *float64
	SamplesGood int
	MinConf     *float64
	// Robots is the count; RobotsSeen is which ones. A lane's statistics are
	// a mix over whichever robots drove it, and location dominates
	// confidence, so a change of robot mix moves a lane's numbers with no
	// geometry cause; without this column a change annotation cannot tell
	// "my re-route worked" from "that robot stopped driving here", and it
	// cannot be added afterwards.
	Robots     int
	RobotsSeen []string
	// SentinelSamples counts ticks where the robot produced no estimate
	// (confidence <= 0), a different fact from RelocFailed*, which counts the
	// vendor's FAILED state and fires far less often.
	SentinelSamples int
	SentinelRobots  int
	// RelocFailed* count the vendor's own FAILED state. Counts of events,
	// needing no trust in the reported number. Both, because one alone is
	// ambiguous: fourteen failures by one robot is a robot problem, fourteen
	// by six robots is a place problem.
	RelocFailedSamples int
	RelocFailedRobots  int
	// MapMismatchSamples counts ticks quarantined because the robot was
	// localizing against a different map than the fleet. They are recorded
	// rather than silently dropped — a silent exclusion trades a silent
	// corruption for a silent omission, which is this project's signature
	// failure mode.
	MapMismatchSamples int
	// ConfHist is the day's confidence distribution, 51 bins. It is what
	// makes a WINDOW answerable: percentiles do not re-aggregate, histograms
	// do. See histogram.go.
	ConfHist Hist
	// VersionID is the geometry this row describes. NOT NULL in the
	// database, because there is no such thing as a reading on a lane with
	// no geometry — a lane's first version opens at the beginning of time
	// (a year-1 timestamp, not Postgres '-infinity') precisely so
	// that every reading has one. A lane that has never been versioned at
	// all is a defect, and its samples are quarantined and counted rather
	// than written with a hole in the key.
	VersionID *int64
}

// LaneRobotDaily is one lane's day for one robot, the grain the map's ?robot=
// filter reads: LaneDaily's percentile and good-tick columns with VehicleID in
// the key, and no robot counts, failure counts or mismatch counts. Its rows
// come from SUCCESS readings, so a lane a robot only failed on has none. It
// sits beside lane_confidence_daily, which merges its robots irreversibly.
type LaneRobotDaily struct {
	Day       time.Time
	Area      string
	Lane      string
	VehicleID string
	// Percentiles over ALL of this robot's ticks on the lane, misses as zero.
	P05         *float64
	P25         *float64
	P50         *float64
	P75         *float64
	P95         *float64
	Samples     int
	MeanGood    *float64
	SamplesGood int
	MinConf     *float64
	// SentinelSamples counts this robot's no-estimate ticks on the lane. No
	// map-mismatch count: RollUp returns on a foreign-map reading before the
	// lane-robot grain, so it would always be zero, and an always-zero
	// column reads as "measured and clean". The lane and robot tables carry
	// the mismatch counts.
	SentinelSamples int
	ConfHist        Hist
	VersionID       *int64
}

// UpsertLaneDaily writes one lane's day, replacing any existing row.
func UpsertLaneDaily(db *sql.DB, s LaneDaily) error {
	robots := s.RobotsSeen
	if robots == nil {
		robots = []string{}
	}
	_, err := db.Exec(
		`INSERT INTO lane_confidence_daily
		   (day, area_name, lane, p05, p25, p50, p75, p95, samples,
		    mean_good, samples_good, min_conf, robots, robots_seen,
		    sentinel_samples, sentinel_robots,
		    reloc_failed_samples, reloc_failed_robots,
		    map_mismatch_samples, version_id, conf_hist)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		 ON CONFLICT (day, area_name, lane, version_id) DO UPDATE SET
		   p05 = EXCLUDED.p05, p25 = EXCLUDED.p25, p50 = EXCLUDED.p50,
		   p75 = EXCLUDED.p75, p95 = EXCLUDED.p95, samples = EXCLUDED.samples,
		   mean_good = EXCLUDED.mean_good, samples_good = EXCLUDED.samples_good,
		   min_conf = EXCLUDED.min_conf, robots = EXCLUDED.robots,
		   robots_seen = EXCLUDED.robots_seen,
		   sentinel_samples = EXCLUDED.sentinel_samples,
		   sentinel_robots = EXCLUDED.sentinel_robots,
		   reloc_failed_samples = EXCLUDED.reloc_failed_samples,
		   reloc_failed_robots = EXCLUDED.reloc_failed_robots,
		   map_mismatch_samples = EXCLUDED.map_mismatch_samples,
		   version_id = EXCLUDED.version_id,
		   conf_hist = EXCLUDED.conf_hist`,
		s.Day, s.Area, s.Lane, s.P05, s.P25, s.P50, s.P75, s.P95, s.Samples,
		s.MeanGood, s.SamplesGood, s.MinConf, s.Robots, robots,
		s.SentinelSamples, s.SentinelRobots,
		s.RelocFailedSamples, s.RelocFailedRobots,
		s.MapMismatchSamples, s.VersionID, s.ConfHist.Slice())
	if err != nil {
		return fmt.Errorf("upsert lane_confidence_daily: %w", err)
	}
	return nil
}

// UpsertLaneRobotDaily writes one lane's day for one robot, replacing any
// existing row.
func UpsertLaneRobotDaily(db *sql.DB, s LaneRobotDaily) error {
	_, err := db.Exec(
		`INSERT INTO lane_robot_confidence_daily
		   (day, area_name, lane, vehicle_id, p05, p25, p50, p75, p95, samples,
		    mean_good, samples_good, min_conf, sentinel_samples, version_id, conf_hist)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		 ON CONFLICT (day, area_name, lane, version_id, vehicle_id) DO UPDATE SET
		   p05 = EXCLUDED.p05, p25 = EXCLUDED.p25, p50 = EXCLUDED.p50,
		   p75 = EXCLUDED.p75, p95 = EXCLUDED.p95, samples = EXCLUDED.samples,
		   mean_good = EXCLUDED.mean_good, samples_good = EXCLUDED.samples_good,
		   min_conf = EXCLUDED.min_conf, sentinel_samples = EXCLUDED.sentinel_samples,
		   version_id = EXCLUDED.version_id,
		   conf_hist = EXCLUDED.conf_hist`,
		s.Day, s.Area, s.Lane, s.VehicleID, s.P05, s.P25, s.P50, s.P75, s.P95,
		s.Samples, s.MeanGood, s.SamplesGood, s.MinConf, s.SentinelSamples,
		s.VersionID, s.ConfHist.Slice())
	if err != nil {
		return fmt.Errorf("upsert lane_robot_confidence_daily: %w", err)
	}
	return nil
}

// ── The zone roll-up, and the plant-day record ─────────────────────────────

// AreaDaily is one declared zone's day.
//
// ONE READING CAN BE IN SEVERAL ZONES, so these rows do not partition the day
// and `samples` DOES NOT SUM to the plant total. SEER areas overlap by design
// and the robot reports membership as a list; adding this column across rows
// is the same class of error as adding percentages.
type AreaDaily struct {
	Day      time.Time
	AreaName string
	// ClassName is the field measured to predict a zone's loss of readings
	// (a ReflectorArea loses them, a LocConfigArea does not), denormalised so
	// a reader is spared a temporal join to scene_areas. Empty when the map
	// sync has not run, which differs from a zone with no class.
	ClassName string
	// P05..P95 are over EVERY tick with a no-estimate counted as the zero it
	// is. Unconditioned, therefore bandable.
	P05, P25, P50, P75, P95 *float64
	Samples                 int
	// MeanGood is over the ticks that produced a number: conditioned, so
	// never banded, and most tempting here, since the zone is the
	// reflector-area membership itself (LaneDaily's doc).
	MeanGood        *float64
	SamplesGood     int
	MinConf         *float64
	Robots          int
	RobotsSeen      []string
	SentinelSamples int
	SentinelRobots  int
	// ConfHist is the zone's distribution for the day, same 51-bin structure
	// as the lane row. This is the row that would have overflowed a smallint.
	ConfHist Hist
}

// UpsertAreaDaily writes one zone's day, replacing any existing row.
func UpsertAreaDaily(db *sql.DB, s AreaDaily) error {
	robots := s.RobotsSeen
	if robots == nil {
		robots = []string{}
	}
	_, err := db.Exec(
		`INSERT INTO area_confidence_daily
		   (day, area_name, class_name, p05, p25, p50, p75, p95, samples,
		    mean_good, samples_good, min_conf, robots, robots_seen,
		    sentinel_samples, sentinel_robots, conf_hist)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		 ON CONFLICT (day, area_name) DO UPDATE SET
		   class_name = EXCLUDED.class_name,
		   p05 = EXCLUDED.p05, p25 = EXCLUDED.p25, p50 = EXCLUDED.p50,
		   p75 = EXCLUDED.p75, p95 = EXCLUDED.p95, samples = EXCLUDED.samples,
		   mean_good = EXCLUDED.mean_good, samples_good = EXCLUDED.samples_good,
		   min_conf = EXCLUDED.min_conf, robots = EXCLUDED.robots,
		   robots_seen = EXCLUDED.robots_seen,
		   sentinel_samples = EXCLUDED.sentinel_samples,
		   sentinel_robots = EXCLUDED.sentinel_robots,
		   conf_hist = EXCLUDED.conf_hist`,
		s.Day, s.AreaName, s.ClassName, s.P05, s.P25, s.P50, s.P75, s.P95,
		s.Samples, s.MeanGood, s.SamplesGood, s.MinConf, s.Robots, robots,
		s.SentinelSamples, s.SentinelRobots, s.ConfHist.Slice())
	if err != nil {
		return fmt.Errorf("upsert area_confidence_daily: %w", err)
	}
	return nil
}

// PlantDaily is the day's record for what has no lane to hang on: an
// unkeyable edge has no lane key, an orphan snapped to nothing, an unversioned
// reading has no geometry. Kept here because the raw samples behind the counts
// expire at retention. RollUp writes it last, and PendingDays reads it as
// "done".
// PIN: TestRollUp_PlantDailyRecordsWhatHasNoLane
type PlantDaily struct {
	Day         time.Time
	SamplesRead int
	// OrphanSamples snapped to no lane at all. Also the only counter that can
	// absorb a roll-up landing mid-scene-replace, which is why it is worth
	// keeping even now that the replace is transactional.
	OrphanSamples int
	// UnkeyableEdges counts SCENE ROWS, not samples. The unit differs from
	// every other column here and the two must never be summed.
	UnkeyableEdges      int
	UnkeyableSamples    int
	UnversionedSamples  int
	MapMismatchSamples  int
	UnattributedSamples int
	RobotRows           int
	LaneRows            int
	AreaRows            int
	// LaneRobotRows mirrors LaneRows at the lane×robot grain. The completion
	// marker records what this run did, and a day rolled up with the per-robot
	// grain populated is a different fact from one that was not — weeks later
	// that is the only way to tell from the marker alone.
	LaneRobotRows int
	ResidualsNull int
	LanesFailOnly int
}

// UpsertPlantDaily writes the plant's day, replacing any existing row.
func UpsertPlantDaily(db *sql.DB, s PlantDaily) error {
	_, err := db.Exec(
		`INSERT INTO plant_confidence_daily
		   (day, samples_read, orphan_samples, unkeyable_edges, unkeyable_samples,
		    unversioned_samples, map_mismatch_samples, unattributed_samples,
		    robot_rows, lane_rows, area_rows, lane_robot_rows, residuals_null, lanes_fail_only)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		 ON CONFLICT (day) DO UPDATE SET
		   samples_read = EXCLUDED.samples_read,
		   orphan_samples = EXCLUDED.orphan_samples,
		   unkeyable_edges = EXCLUDED.unkeyable_edges,
		   unkeyable_samples = EXCLUDED.unkeyable_samples,
		   unversioned_samples = EXCLUDED.unversioned_samples,
		   map_mismatch_samples = EXCLUDED.map_mismatch_samples,
		   unattributed_samples = EXCLUDED.unattributed_samples,
		   robot_rows = EXCLUDED.robot_rows,
		   lane_rows = EXCLUDED.lane_rows,
		   area_rows = EXCLUDED.area_rows,
		   lane_robot_rows = EXCLUDED.lane_robot_rows,
		   residuals_null = EXCLUDED.residuals_null,
		   lanes_fail_only = EXCLUDED.lanes_fail_only`,
		s.Day, s.SamplesRead, s.OrphanSamples, s.UnkeyableEdges, s.UnkeyableSamples,
		s.UnversionedSamples, s.MapMismatchSamples, s.UnattributedSamples,
		s.RobotRows, s.LaneRows, s.AreaRows, s.LaneRobotRows, s.ResidualsNull, s.LanesFailOnly)
	if err != nil {
		return fmt.Errorf("upsert plant_confidence_daily: %w", err)
	}
	return nil
}
