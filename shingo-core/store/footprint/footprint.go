// Package footprint computes the Operations Overview's "Plant Footprint"
// metrics: how much of the floor shingo manages and the daily load and unload
// rhythm. It reads across edge_registry, bins, Core's copy of the stations'
// logs (station_log) and bin_uop_ledger, so it is its own package rather than
// one aggregate's.
package footprint

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
	"shingocore/store/stationlog"
)

// Footprint is the plant-footprint summary. Counts are plant-wide totals;
// BinsSeries and LoadSeries cover the last 30 plant days, and the sparks the
// last 30 days that had a registration or a new bin. It ignores the
// dashboard's station and robot filters: footprint is a growth story, not a
// snapshot.
type Footprint struct {
	// CellsManaged counts edge_registry rows: Edge registrations, one per line
	// (e.g. "edge1.line1"), not physical cells, so the overview labels it
	// "Lines".
	CellsManaged int64 `json:"cells_managed"`
	// ProcessesManaged counts distinct (station, process) pairs among the
	// ticks in Core's copy of the stations' logs.
	ProcessesManaged int64 `json:"processes_managed"`
	BinsManaged      int64 `json:"bins_managed"` // total — the headline
	// BinsFull counts bins holding stock (helpers.StockSQL: uop_remaining > 0);
	// BinsEmpty is the rest, so the two sum to BinsManaged.
	BinsFull   int64   `json:"bins_full"`
	BinsEmpty  int64   `json:"bins_empty"`
	CellsSpark []int64 `json:"cells_spark"` // cumulative-by-day, last 30 pts
	BinsSpark  []int64 `json:"bins_spark"`  // cumulative total; the overview page does not read it
	// BinsSeries is the full/empty split per day, reconstructed by replaying
	// the bin_uop_ledger uop log, so its depth is the log's.
	BinsSeries []BinDayBucket `json:"bins_series"`
	LoadSeries []Bucket       `json:"load_series"` // last 30 days, daily
}

// BinDayBucket is one day's reconstructed bin occupancy: total bins managed and
// the full (uop > 0) / empty split as of end-of-day.
type BinDayBucket struct {
	Day   time.Time `json:"day"`
	Full  int64     `json:"full"`
	Empty int64     `json:"empty"`
	Total int64     `json:"total"`
}

// Bucket is one day of bin load/unload activity.
type Bucket struct {
	Day      time.Time `json:"day"`
	Loaded   int64     `json:"loaded"`
	Unloaded int64     `json:"unloaded"`
}

// Get assembles the footprint. Count queries are fatal; the trend series are
// best-effort (a failed series returns empty rather than failing the call).
// loadedOp / unloadedOps are the bin_uop_ledger op tags counted as loaded vs
// unloaded; the caller (outer store layer) supplies them from store/audit so
// this sub-package doesn't cross-import another store aggregate.
func Get(db *sql.DB, loc *time.Location, loadedOp string, unloadedOps []string) (*Footprint, error) {
	if loc == nil {
		loc = time.UTC
	}
	fp := &Footprint{}
	if err := db.QueryRow(`SELECT COUNT(*) FROM edge_registry`).Scan(&fp.CellsManaged); err != nil {
		return nil, err
	}
	// Distinct producing processes across lines, best-effort: the readings
	// in Core's copy of each station's log that count (stationlog.CountsSQL)
	// and are ticks (helpers.StationLogTickSQL).
	// PIN: TestFootprint_ProcessesManagedOverFixture
	_ = db.QueryRow(`SELECT COUNT(DISTINCT (s.station_uid, (s.body->>'process')::bigint)) FROM station_log s
		WHERE s.kind = '` + protocol.LogKindReading + `' AND ` + stationlog.CountsSQL("s") +
		` AND ` + helpers.StationLogTickSQL("s")).Scan(&fp.ProcessesManaged)
	// Full = a bin currently holding stock (helpers.StockSQL); empty = the rest.
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE `+helpers.StockSQL("b")+`) FROM bins b`).
		Scan(&fp.BinsManaged, &fp.BinsFull); err != nil {
		return nil, err
	}
	fp.BinsEmpty = fp.BinsManaged - fp.BinsFull
	fp.CellsSpark = cumulativeDaily(db, `SELECT date_trunc('day', registered_at)::date, COUNT(*) FROM edge_registry GROUP BY 1 ORDER BY 1`, 30)
	fp.BinsSpark = cumulativeDaily(db, `SELECT date_trunc('day', created_at)::date, COUNT(*) FROM bins GROUP BY 1 ORDER BY 1`, 30)
	fp.BinsSeries = binsOccupancyDaily(db, loc, 30)
	fp.LoadSeries = loadUnloadDaily(db, loc, loadedOp, unloadedOps, 30)
	return fp, nil
}

// cumulativeDaily runs a (day, count) query, accumulates a running total, and
// returns the last n cumulative values — the tail of the growth curve for a
// sparkline. A read that fails part way is empty, like one that fails at once:
// a curve cut short reads as a plant that stopped growing.
// PIN: TestSeries_AReadCutShortIsEmpty
func cumulativeDaily(db *sql.DB, query string, n int) []int64 {
	rows, err := db.Query(query)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var cum int64
	var all []int64
	for rows.Next() {
		var d time.Time
		var c int64
		if err := rows.Scan(&d, &c); err != nil {
			return nil
		}
		cum += c
		all = append(all, cum)
	}
	if err := rows.Err(); err != nil {
		log.Printf("footprint: growth curve: %v", err)
		return nil
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all
}

// binsOccupancyDaily reconstructs total/full/empty bins per (plant-local) day
// over the trailing n days by replaying the bin_uop_ledger uop log: a bin's uop
// as of a day is the after_uop of its latest change up to that day (else the
// before_uop of its first later change, else its current uop if never logged).
// full = uop > 0. History depth is bounded by how far back bin_uop_ledger goes;
// the (bin_id, applied_at DESC) index keeps the per-day lookups cheap.
func binsOccupancyDaily(db *sql.DB, loc *time.Location, n int) []BinDayBucket {
	tz := loc.String()
	rows, err := db.Query(`
		WITH days AS (
			SELECT generate_series(
				date_trunc('day', now() AT TIME ZONE $1) - (($2 - 1) || ' days')::interval,
				date_trunc('day', now() AT TIME ZONE $1),
				interval '1 day') AS dl)
		SELECT (dl AT TIME ZONE $1) AS day,
			count(q.id) FILTER (WHERE q.uop > 0)               AS full,
			count(q.id) FILTER (WHERE COALESCE(q.uop, 0) <= 0) AS empty,
			count(q.id)                                        AS total
		FROM days
		LEFT JOIN LATERAL (
			SELECT b.id, COALESCE(
				(SELECT a.after_uop  FROM bin_uop_ledger a WHERE a.bin_id = b.id AND a.applied_at <  (dl + interval '1 day') AT TIME ZONE $1 ORDER BY a.applied_at DESC LIMIT 1),
				(SELECT a.before_uop FROM bin_uop_ledger a WHERE a.bin_id = b.id AND a.applied_at >= (dl + interval '1 day') AT TIME ZONE $1 ORDER BY a.applied_at ASC  LIMIT 1),
				b.uop_remaining) AS uop
			FROM bins b WHERE b.created_at < (dl + interval '1 day') AT TIME ZONE $1) q ON TRUE
		GROUP BY dl ORDER BY dl`, tz, n)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []BinDayBucket
	for rows.Next() {
		var b BinDayBucket
		if err := rows.Scan(&b.Day, &b.Full, &b.Empty, &b.Total); err != nil {
			return nil
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		log.Printf("footprint: bins by day: %v", err)
		return nil
	}
	return out
}

// loadUnloadDaily returns zero-filled daily loaded and unloaded counts for the
// last n plant days from bin_uop_ledger: loaded counts loadedOp (an operator
// setting a bin's manifest for production), unloaded every op of unloadedOps,
// which the caller passes as audit.ReleaseFamilyOps, so a new release op is
// counted with no edit here. Both sides key days in the plant zone
// (plantDayKeys, opDayCounts).
// Scar: store-footprint-unloads-are-the-release-family
func loadUnloadDaily(db *sql.DB, loc *time.Location, loadedOp string, unloadedOps []string, n int) []Bucket {
	tz := loc.String()
	loaded := opDayCounts(db, tz, n, loadedOp)
	unloaded := opDayCounts(db, tz, n, unloadedOps...)

	out := make([]Bucket, 0, n)
	for _, day := range plantDayKeys(time.Now(), loc, n) {
		key := day.Format("2006-01-02")
		out = append(out, Bucket{Day: day, Loaded: loaded[key], Unloaded: unloaded[key]})
	}
	return out
}

// plantDayKeys returns the trailing n plant-local calendar-day midnights,
// oldest first, anchored on now. It keys in the plant zone, as opDayCounts
// buckets the SQL side, so the string keys line up.
// PIN: TestPlantDayKeys_KeysInPlantZone
func plantDayKeys(now time.Time, loc *time.Location, n int) []time.Time {
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	out := make([]time.Time, 0, n)
	for i := n - 1; i >= 0; i-- {
		out = append(out, today.AddDate(0, 0, -i))
	}
	return out
}

// opDayCounts returns per-(plant-local-)day counts of bin_uop_ledger rows whose
// op is in the given set, over the trailing n days. tz is an IANA name; the
// AT TIME ZONE conversion buckets each row's day in the plant zone.
func opDayCounts(db *sql.DB, tz string, n int, ops ...string) map[string]int64 {
	if len(ops) == 0 {
		return map[string]int64{}
	}
	ph := make([]string, len(ops))
	args := []any{n, tz} // $1 = days, $2 = tz; ops follow at $3…
	for i, op := range ops {
		ph[i] = fmt.Sprintf("$%d", i+3)
		args = append(args, op)
	}
	// Bucket the day as a 'YYYY-MM-DD' string in SQL, not ::date: pgx's
	// date-to-time.Time conversion shifts the calendar day, and a shifted key
	// misses the Go axis, so the chart reads zero over real rows.
	q := fmt.Sprintf(`SELECT to_char(date_trunc('day', applied_at AT TIME ZONE $2), 'YYYY-MM-DD') AS day, COUNT(*)
		FROM bin_uop_ledger
		WHERE applied_at >= NOW() - make_interval(days => $1)
		  AND op IN (%s)
		GROUP BY 1`, strings.Join(ph, ", "))
	return dayCounts(db, q, args...)
}

func dayCounts(db *sql.DB, query string, args ...any) map[string]int64 {
	m := make(map[string]int64)
	rows, err := db.Query(query, args...)
	if err != nil {
		// Log the error rather than return an empty map in silence: a
		// swallowed parameter-type error reads as a chart of zeros over real
		// data.
		log.Printf("footprint: load/unload day-count query: %v", err)
		return m
	}
	defer rows.Close()
	for rows.Next() {
		var day string // 'YYYY-MM-DD', already plant-tz-bucketed in SQL
		var c int64
		if err := rows.Scan(&day, &c); err != nil {
			log.Printf("footprint: load/unload day-count row: %v", err)
			return map[string]int64{}
		}
		m[day] = c
	}
	if err := rows.Err(); err != nil {
		log.Printf("footprint: load/unload day-count read: %v", err)
		return map[string]int64{}
	}
	return m
}
