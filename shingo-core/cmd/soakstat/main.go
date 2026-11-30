// Command soakstat reads a running or finished soak's measures and invariants
// off the Core database it is pointed at (and Edges' with -edge-db or
// -edge-dir). The full report exits non-zero on a violation or an instrument
// that failed to run; -oneline prints the summary lines and exits 0. It is rig
// code: it opens Core's database without migrating it. The measures read from
// Core's log (burial shadow, steals, mid-lift dissolves, lost slots, last-arm
// announcements) need -log; without it they read n/a or ?, since a zero nobody
// measured is not a reading. -ledger FILE -sample N appends one books-over-time
// sample and exits (its format is ledger.go's header). The kanban rig runs it
// (docs/dev-env/kanban-rig.md, "The runs").
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

func main() {
	configPath := flag.String("config", "/etc/shingo/shingocore.dev.yaml", "path to the core config YAML")
	logSource := flag.String("log", "", "core log: a file path, `-` for stdin (the reliable form), or docker:<container>")
	oneline := flag.Bool("oneline", false, "print the single-line summary and nothing else")
	ledgerPath := flag.String("ledger", "", "append one ledger sample to this file and exit (see ledger.go)")
	sampleN := flag.Int("sample", 0, "the ledger sample number (with -ledger)")
	pullPath := flag.String("pull", "", "read each station's orders against this baseline (see station_pull.go)")
	pullOut := flag.String("pull-out", "", "write this run's station rates as a baseline to this file")
	strandedOnly := flag.Bool("stranded", false, "print the stranded-orders table and Active Orders only (reads main's schema too)")
	var edgeDBs edgeDBFlag
	flag.Var(&edgeDBs, "edge-db", "an Edge SQLite to read, read-only (repeatable, or a comma list; see edge.go)")
	edgeDir := flag.String("edge-dir", "", "a directory of <svc>/shingoedge.db (and optional <svc>/edge.log), one per Edge")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	// Without migrating: the Core under test owns its schema, and the migrating
	// open would move it to this binary's version mid-run. An instrument does
	// not write to what it measures.
	// PIN: TestSoakstat_NeverMigratesTheCoreItMeasures
	db, err := store.OpenWithoutMigrate(&cfg.Database)
	if err != nil {
		log.Fatalf("open core db: %v", err)
	}
	defer db.Close()

	if *ledgerPath != "" {
		if err := appendLedger(db.DB, *ledgerPath, *sampleN, simSeconds(cfg)); err != nil {
			log.Fatalf("ledger: %v", err)
		}
		return
	}

	if *strandedOnly {
		sr, err := readStranded(db.DB, simNowTime(cfg))
		if err != nil {
			log.Fatalf("stranded: %v", err)
		}
		sr.print()
		if sr.noRel > 0 {
			os.Exit(1)
		}
		return
	}

	r := collect(db, *logSource, *pullPath, simNowTime(cfg))
	sources, err := edgeSources(edgeDBs, *edgeDir)
	if err != nil {
		log.Fatalf("%v", err)
	}
	r.addEdges(sources)
	if *pullOut != "" {
		if err := writePullBaseline(*pullOut, r.pulls, r.pullHours); err != nil {
			log.Fatalf("pull-out: %v", err)
		}
	}
	if *oneline {
		fmt.Println(r.summary())
		fmt.Println(r.pair.pairLine())
		return
	}
	r.report()
	fmt.Println()
	fmt.Println(r.summary())
	fmt.Println(r.pair.pairLine())
	if code := r.exitCode(); code != 0 {
		os.Exit(code)
	}
}

// report is every measure the soak collects, plus the invariant violations that
// decide its exit code.
type report struct {
	orders     counts
	digs       digStats
	lanes      []laneShape
	gated      map[bool]flowStats // true = the lane carries a mark
	dissolves  reading
	depthCost  []depthBucket
	logCounts  *logStats // nil when -log was not given
	violations []string
	robotReuse reuseStats
	waitCauses []causeCount
	dwell      dwellStats

	// failedToRun is every measure and check whose query errored, one
	// failedToRunPrefix line each. It is reported apart from the violations
	// and it fails the run the same way (exitCode): an instrument that did not
	// run has measured nothing, and its silence is not "clean".
	failedToRun []string
	// unrunMeasures marks the measure sections whose query failed, so the
	// report prints FAILED-TO-RUN in place of their (empty) numbers.
	unrunMeasures map[string]bool

	pulls         []stationPull
	pullHours     float64
	pullFindings  []string
	pullBaselined bool
	pair          pairStats
	// stranded is the jam check, printed first after any stopped line
	// (stranded.go). nil when its query failed, which is a failed-to-run line.
	stranded *strandedReport
	// balance is the fixture check, printed after the stranded table and the
	// line ticks (fixture_balance.go).
	balance []payloadBalance
	// divergences is the run's lineside report episodes (divergences.go).
	divergences []divergenceClass
	// forecast is the forecasts' record over the run (forecast.go).
	forecast domain.ForecastScore
	// handoff is the carrier-handoff before-numbers (handoff.go); nil when its
	// reads failed.
	handoff *handoffCore
	// edges is one reading per -edge-db / -edge-dir Edge, nil where it failed
	// to read (edge.go).
	edges []*edgeReading
}

// addEdges reads the Edges named on the command line. Run after collect, and
// a failure joins its failed-to-run lines, so an Edge that did not read fails
// the run as any instrument does.
func (r *report) addEdges(sources []edgeSource) {
	if len(sources) == 0 {
		return
	}
	u := &unrun{}
	r.edges = readEdges(sources, u)
	r.failedToRun = append(r.failedToRun, u.lines...)
	// A LINE THAT STOPPED IS A FINDING, at the top and among the violations.
	for _, s := range stoppedLines(r.edges) {
		r.violations = append(r.violations, stoppedText(s))
	}
	if r.unrunMeasures == nil {
		r.unrunMeasures = map[string]bool{}
	}
	for m := range u.measures {
		r.unrunMeasures[m] = true
	}
}

// pairStats is what a sim pair compares, base tip against phase tip, on the same
// plant, anchor and duration. One line (PAIR:) so two journals diff by eye.
//
//   - dispatches: history rows into `dispatched`, re-dispatches included.
//   - parks: history rows into the waiting status, `queued` (the scanner or the
//     complex path saying "not yet"), which is what a change to acquiring moves
//     first.
//   - wedges: orders the stall checker reports, by its per-population budgets,
//     aged from updated_at (it reports at most 12 per population).
//   - hist-wedges: the same populations and budgets, aged from the order's LAST
//     HISTORY ROW against the sim clock (the newest history row in the table).
//     updated_at is refreshed by every scanner pass that re-parks an order, so
//     "wedges" never sees a long material wait; this column does. The oldest
//     such age is reported beside the count.
//   - time-to-dispatch: created_at to the FIRST `dispatched`, per order.
//   - holds-at-rest: orders waiting while holding a hard claim, right now.
type pairStats struct {
	dispatches, parks, wedges, holdsAtRest int
	// digLockAtRest is reported beside holdsAtRest and does not gate: a dig
	// parent holding its lane's lock at rest (orders.DigLocksAtRestSQL).
	digLockAtRest int
	// storage is bins in lane slots over lane slots, per lane group, in group
	// order. A measurement only: a dig needs a free slot outside its own lane,
	// so a group near full starves its digs.
	storage       []groupFill
	histWedges    int
	histOldestMin float64
	// vacatedHolds counts the pair legs parked reserve-holding while their fed
	// press's dependent position holds no bin, past vacatedHoldBound on the sim
	// clock (vacatedLineHolds). Zero is the bar.
	vacatedHolds     int
	vacatedOldestMin float64
	ttdN             int
	ttdAvgS, ttdP95S float64
}

// ── failed-to-run ─────────────────────────────────────────────────────────────
//
// A query error is not a reading: every query site reports its failure as a
// FAILED TO RUN line, never as a zero or as no rows, and the run exits non-zero
// on it.
// PIN: TestEveryCheckReportsFailedToRunOnABrokenDB
// PIN: TestEveryMeasureReportsFailedToRunOnABrokenDB

// failedToRunPrefix starts every failed-to-run line; collect() uses it to split
// a check's output into violations and instruments that never ran.
const failedToRunPrefix = "FAILED TO RUN: "

// failedToRun renders one failed-to-run line.
func failedToRun(what string, err error) string {
	return fmt.Sprintf("%s%s: %v", failedToRunPrefix, what, err)
}

// splitFailedToRun separates a check's output into real findings and
// failed-to-run lines.
func splitFailedToRun(lines []string) (findings, unrun []string) {
	for _, l := range lines {
		if strings.HasPrefix(l, failedToRunPrefix) {
			unrun = append(unrun, l)
		} else {
			findings = append(findings, l)
		}
	}
	return findings, unrun
}

// unrun collects the measures whose query failed.
type unrun struct {
	lines    []string
	measures map[string]bool
}

func (u *unrun) fail(measure string, err error) {
	if u.measures == nil {
		u.measures = map[string]bool{}
	}
	u.measures[measure] = true
	u.lines = append(u.lines, failedToRun(measure, err))
}

// read runs a scalar measure, recording a failure against `measure`.
func (u *unrun) read(db *store.DB, measure, q string, args ...any) reading {
	n, err := scalar(db, q, args...)
	if err != nil {
		u.fail(measure, err)
		return reading{failed: true}
	}
	return reading{n: n}
}

// reading is one scalar measure: a value, or the fact that it could not be read.
type reading struct {
	n      int
	failed bool
}

func (r reading) String() string {
	if r.failed {
		return "FAILED-TO-RUN"
	}
	return strconv.Itoa(r.n)
}

// The measure sections, as the report names them.
const (
	measureStranded  = "STRANDED ORDERS"
	measureOrders    = "ORDERS"
	measureDigs      = "[3.8] ROBOTS PER DIG"
	measureReuse     = "[8.8] ROBOT REUSE ACROSS LEGS"
	measureLanes     = "[8.1] LANE SHAPE"
	measureGated     = "[8.2] GATED vs UNGATED"
	measureDwell     = "[R.71] OUTBOUND DWELL"
	measureDepth     = "[8.6] TIME TO COMPLETE BY SOURCE DEPTH"
	measureDissolves = "[8.4] DISSOLVES"
	measureCauses    = "WAIT CAUSES SEEN"
	measurePair      = "PAIR"
)

type counts struct{ total, completed, failed, cancelled, inFlight, queued reading }

type digStats struct {
	parents      int
	legs         int
	byRobotCount map[int]int // distinct robots used -> number of digs
	maxLegs      int
}

type reuseStats struct{ consecutivePairs, sameRobot, resumeSameRobot, resumes int }

type laneShape struct {
	group, lane string
	marked      bool
	depth       int
	occupied    int
	deepestFull int
}

type flowStats struct {
	completed int
	waits     int
	avgCycleS float64
}

type depthBucket struct {
	depth     int
	n         int
	avgCycleS float64
}

type causeCount struct {
	cause string
	n     int
}

// dwellStats is the OUTBOUND DWELL measure: how long dig legs stand in the
// lanes they are digging, holding a blocker, while Core chooses where it goes.
// It is watched, not capped: no per-node dweller count is built, because a
// dwelling dig's lane is visibly locked and Core chooses at release against
// fresh state. A dwell should be short; one that balloons means legs standing
// loaded in a group with nowhere to put anything, the signal to stop starting
// digs into a lock-saturated group. open is the legs dwelling now, aged to the
// sample: a soak that ends with open dwellers and a large max is a different
// report from one whose dwells all closed.
type dwellStats struct {
	n          int     // dig legs that have dwelled at all in this window
	open       int     // of those, how many are still standing
	avgS, maxS float64 // seconds, an open dwell aged to the sim clock's now (dwellDuration)
}

type logStats struct {
	source                       string
	softN, hardN, churnN, stealN int
	digPastGrantN, undatedN      int
	// midLiftDissolves counts dig legs a dissolve cancelled after their bin was
	// lifted and before it was set down, leaving the bin in _TRANSIT with no
	// order. Read from the log's transit and dissolve lines; like the dissolve
	// count, it is the rate of a race.
	midLiftDissolves int
	// lostSlots counts, per dig leg, the slots the dwell chose and then lost to
	// another order's claim before its own (dispatch dig_dwell.go, "lost <slot>
	// between choosing it and claiming it"): the race the slot book cannot
	// close at plan time.
	lostSlots map[string]int
	// lastArmLandings counts the announcements the last arm sent (no claiming
	// station, no order station), landings and lifecycle announcements alike,
	// one "bin_landing: last arm" line each, and lastArmRows the outbox rows
	// they wrote (one per Edge addressed). It should be about 0 a run.
	lastArmLandings, lastArmRows int
}

var (
	liftRe     = regexp.MustCompile(`transit: bin \d+ entered _TRANSIT \(order (\d+)`)
	setDownRe  = regexp.MustCompile(`transit: bin \d+ stored at \S+ on dropoff \(order (\d+)`)
	dissolveRe = regexp.MustCompile(`order (\d+) cancelled: reshuffle dissolved`)
	lostSlotRe = regexp.MustCompile(`dig dwell: leg (\d+) lost \S+ between choosing it and claiming it`)
	lastArmRe  = regexp.MustCompile(`bin_landing: last arm .* sent to (\d+) Edge`)
)

func collect(db *store.DB, logSource, pullPath string, simNow *time.Time) *report {
	r := &report{gated: map[bool]flowStats{}}
	u := &unrun{}
	if dv, err := lineSideDivergences(db.DB, simNow); err != nil {
		u.fail(measureDivergence, err)
	} else {
		r.divergences = dv
	}
	if fs, err := readForecast(db); err != nil {
		u.fail(measureForecast, err)
	} else {
		r.forecast = fs
	}
	if sr, err := readStranded(db.DB, simNow); err != nil {
		u.fail(measureStranded, err)
	} else {
		r.stranded = sr
	}
	if bal, err := fixtureBalance(db.DB); err != nil {
		u.fail(measureBalance, err)
	} else {
		r.balance = bal
	}
	if h, err := readHandoff(db.DB); err != nil {
		u.fail(measureHandoff, err)
	} else {
		r.handoff = h
	}
	r.orders = orderCounts(db, u)
	r.digs = digDistribution(db, u)
	r.robotReuse = robotReuse(db, u)
	r.lanes = laneShapes(db, u)
	r.gated = gatedVsUngated(db, u)
	// Every way a chapter ends (dispatch.ChapterEndCancelDetails), not the
	// stale-plan dissolve alone: a chapter a failed leg closed is the other half
	// of the measure that says whether the dissolve arm fires at all.
	r.dissolves = u.read(db, measureDissolves, chapterEndCancelCountQuery(), chapterEndCancelArgs()...)
	r.depthCost = depthCost(db, u)
	r.waitCauses = waitCauses(db, u)
	r.dwell = dwellDuration(db, u)
	if logSource != "" {
		r.logCounts = readLog(logSource)
	}
	var checksUnrun []string
	r.violations, checksUnrun = splitFailedToRun(checkInvariants(db))
	if r.stranded != nil && r.stranded.noRel > 0 {
		r.violations = append([]string{strandedVerdictPrefix + " " + r.stranded.verdict()}, r.violations...)
	}
	// After the checks (it counts the stall violations) and before the
	// failed-to-run lines are gathered, so a pair query that fails is one.
	r.pair = pairMeasures(db, u, r.violations, r.lanes)
	if pulls, hours, err := stationPulls(db.DB); err != nil {
		u.fail(measurePull, err)
	} else {
		r.pulls, r.pullHours = pulls, hours
		if pullPath != "" {
			base, berr := readPullBaseline(pullPath)
			if berr != nil {
				u.fail(measurePull, berr)
			} else {
				var silent []string
				r.pulls, silent = applyPullBaseline(r.pulls, base)
				r.pullFindings = pullFindings(r.pulls, silent)
				r.pullBaselined = true
				// A station below its pull is the run failing the plant: a violation.
				r.violations = append(r.violations, r.pullFindings...)
			}
		}
	}
	r.failedToRun = append(u.lines, checksUnrun...)
	r.unrunMeasures = u.measures
	return r
}

func pairMeasures(db *store.DB, u *unrun, violations []string, lanes []laneShape) pairStats {
	var p pairStats
	count := func(q string, args ...any) int {
		n, err := scalar(db, q, args...)
		if err != nil {
			u.fail(measurePair, err)
			return -1
		}
		return n
	}
	p.dispatches = count(`SELECT COUNT(*) FROM order_history WHERE status = $1`, string(protocol.StatusDispatched))
	p.parks = count(fmt.Sprintf(`SELECT COUNT(*) FROM order_history WHERE status IN (%s)`,
		protocol.WaitingStatusSQLList()))
	for _, v := range violations {
		if strings.HasPrefix(v, stalledPrefix) {
			p.wedges++
		}
	}
	var err error
	if p.histWedges, p.histOldestMin, err = historyWedges(db); err != nil {
		u.fail(measurePair, err)
	}
	if p.vacatedHolds, p.vacatedOldestMin, err = vacatedLineHolds(db); err != nil {
		u.fail(measurePair, err)
	}
	if held, err := orders.ListHoldsAtRest(db.DB); err == nil {
		p.holdsAtRest = len(held)
	} else {
		u.fail(measurePair, err)
		p.holdsAtRest = -1
	}
	p.storage = storageFill(lanes)
	if dug, err := orders.ListDigLocksAtRest(db.DB); err == nil {
		p.digLockAtRest = len(dug)
	} else {
		u.fail(measurePair, err)
		p.digLockAtRest = -1
	}
	if err := db.DB.QueryRow(`
		WITH first AS (
			SELECT o.id, EXTRACT(EPOCH FROM (MIN(h.created_at) - o.created_at))::float8 AS s
			FROM orders o JOIN order_history h ON h.order_id = o.id AND h.status = $1
			GROUP BY o.id, o.created_at)
		SELECT COUNT(*), COALESCE(AVG(s), 0),
		       COALESCE(PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY s), 0)
		FROM first`, string(protocol.StatusDispatched)).Scan(&p.ttdN, &p.ttdAvgS, &p.ttdP95S); err != nil {
		u.fail(measurePair, err)
		p.ttdN = -1
	}
	return p
}

// historyWedges counts the orders, across the stall populations, whose last
// history row is older than their population's budget, measured against the
// newest history row (the sim's own clock), and the oldest such age in
// sim-minutes. -1 when the query fails.
func historyWedges(db *store.DB) (int, float64, error) {
	n, oldest := 0, 0.0
	for _, s := range stallPopulations {
		var c int
		var o float64
		err := db.DB.QueryRow(fmt.Sprintf(`
			WITH now_sim AS (SELECT MAX(created_at) AS t FROM order_history),
			     last AS (
			       SELECT o.id, MAX(h.created_at) AS at
			       FROM (SELECT id FROM orders WHERE %s) o
			       JOIN order_history h ON h.order_id = o.id
			       GROUP BY o.id)
			SELECT COUNT(*), COALESCE(MAX(EXTRACT(EPOCH FROM ((SELECT t FROM now_sim) - at)) / 60.0), 0)
			FROM last WHERE at < (SELECT t FROM now_sim) - interval '%s'`, s.clause(), s.after)).Scan(&c, &o)
		if err != nil {
			return -1, -1, fmt.Errorf("history wedges: %w", err)
		}
		n += c
		if o > oldest {
			oldest = o
		}
	}
	return n, oldest, nil
}

// vacatedHoldBound is how long a pair leg may hold its reserve with its
// dependent position empty before vacatedLineHolds counts it: a swap's own
// lift empties the position briefly, and a carrier coming to it lands in a few
// sim-minutes.
const vacatedHoldBound = "10 minutes"

// vacatedLineHolds counts the pair legs (a sibling named) parked
// reserve-holding at a press fed from behind (the active claim at the leg's
// station and process node, bins.FedClaimSQL) while the claim's paired
// position, the one Core's vacant fallback re-anchors (dispatch
// Allocator.dependentSource), holds no bin, once the leg's last history row is
// older than vacatedHoldBound on the sim clock (the newest history row), and
// the oldest such age in sim-minutes; -1 when the query fails. The bar is zero:
// such a pair should re-anchor to its claim's inbound source or hold for a
// carrier coming (holding-for-outside, not counted); one sitting
// reserve-holding is the wedge.
// PIN: TestVacatedLineHolds_APairAtAVacantDependentPosition
func vacatedLineHolds(db *store.DB) (int, float64, error) {
	var n int
	var oldest float64
	err := db.DB.QueryRow(`
		WITH now_sim AS (SELECT MAX(created_at) AS t FROM order_history),
		     held AS (
		       SELECT o.id, MAX(h.created_at) AS at
		       FROM orders o JOIN order_history h ON h.order_id = o.id
		       WHERE o.status = $1 AND o.queue_cause = $2 AND o.sibling_order_uuid <> ''
		         AND EXISTS (SELECT 1 FROM style_claims sc
		                     JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
		                     CROSS JOIN LATERAL (VALUES (sc.paired_core_node)) d(pos)
		                     WHERE ps.is_active AND ps.station_uid = o.station_uid AND sc.core_node_name = o.process_node
		                       AND `+bins.FedClaimSQL("sc")+`
		                       AND d.pos <> ''
		                       AND NOT EXISTS (SELECT 1 FROM bins b JOIN nodes n ON n.id = b.node_id
		                                        WHERE n.name = d.pos))
		       GROUP BY o.id)
		SELECT COUNT(*), COALESCE(MAX(EXTRACT(EPOCH FROM ((SELECT t FROM now_sim) - at)) / 60.0), 0)
		FROM held WHERE at < (SELECT t FROM now_sim) - interval '`+vacatedHoldBound+`'`,
		string(protocol.StatusQueued), string(dispatch.CauseReserveHolding)).Scan(&n, &oldest)
	if err != nil {
		return -1, -1, fmt.Errorf("vacated-line holds: %w", err)
	}
	return n, oldest, nil
}

// pairLine is the sim-pair row. A -1 is a query that failed, never a zero.
func (p pairStats) pairLine() string {
	return fmt.Sprintf("PAIR: dispatches %d · parks %d · wedges %d · hist-wedges %d (oldest %.1fm) · "+
		"vacated-line holds %d (oldest %.1fm) · "+
		"time-to-dispatch n=%d avg %.1fs p95 %.1fs · holds-at-rest %d · dig-lock-at-rest %d · storage %s",
		p.dispatches, p.parks, p.wedges, p.histWedges, p.histOldestMin, p.vacatedHolds, p.vacatedOldestMin,
		p.ttdN, p.ttdAvgS, p.ttdP95S, p.holdsAtRest, p.digLockAtRest, storageText(p.storage))
}

// groupFill is one lane group's storage: bins in its lanes' slots, and slots.
type groupFill struct {
	group         string
	occupied, cap int
}

// storageFill sums the lane shapes (laneShapes: the one spelling of a lane
// slot here) per lane group.
func storageFill(shapes []laneShape) []groupFill {
	var out []groupFill
	for _, sh := range shapes {
		if n := len(out); n > 0 && out[n-1].group == sh.group {
			out[n-1].occupied += sh.occupied
			out[n-1].cap += sh.depth
			continue
		}
		out = append(out, groupFill{group: sh.group, occupied: sh.occupied, cap: sh.depth})
	}
	return out
}

// storageText renders the storage column: "SYN_COMP 26/37, SYN_MARKET 10/20".
func storageText(fill []groupFill) string {
	if len(fill) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(fill))
	for _, f := range fill {
		parts = append(parts, fmt.Sprintf("%s %d/%d", f.group, f.occupied, f.cap))
	}
	return strings.Join(parts, ", ")
}

// ── the measures ──────────────────────────────────────────────────────────────

// orderCounts counts the run's orders by outcome. Success is `confirmed`:
// there is no `completed` status, and a count of one reads zero against a
// working rig. The statuses are protocol's, and the SQL forms are generated
// from them rather than retyped.
// Scar: soakstat-success-is-confirmed
func orderCounts(db *store.DB, u *unrun) counts {
	var c counts
	c.total = u.read(db, measureOrders+" total", `SELECT COUNT(*) FROM orders`)
	c.completed = u.read(db, measureOrders+" completed", `SELECT COUNT(*) FROM orders WHERE status = $1`, string(protocol.StatusConfirmed))
	c.failed = u.read(db, measureOrders+" failed", `SELECT COUNT(*) FROM orders WHERE status = $1`, string(protocol.StatusFailed))
	c.cancelled = u.read(db, measureOrders+" cancelled", `SELECT COUNT(*) FROM orders WHERE status = $1`, string(protocol.StatusCancelled))
	// Pre-dispatch, from the predicate rather than typed out (orders.PreDispatchSQL:
	// pending or queued, no ask open), so a status joining that family joins this
	// count with it, and an order Core is asking the fleet for counts in flight.
	c.queued = u.read(db, measureOrders+" queued", fmt.Sprintf(
		`SELECT COUNT(*) FROM orders WHERE %s`, orders.PreDispatchSQL("")))
	c.inFlight = u.read(db, measureOrders+" in-flight", fmt.Sprintf(
		`SELECT COUNT(*) FROM orders WHERE status NOT IN (%s) AND %s`,
		protocol.TerminalStatusSQLList(), orders.PastPreDispatchSQL("")))
	return c
}

// stallPopulation is one progress kind the stall checker watches: which orders
// belong to it, how long one may sit before it is worth a line, and the words
// for the report. The predicate is the definition and the SQL is rendered from
// it, so the set the query returns and the set the tests reason about cannot
// come apart. It reads the status and whether Core is asking the fleet for the
// order (asked_vendor_order_id): an order with an ask open is spoken for
// whatever its status says (domain.PreDispatch), so the kind turns on both.
// PIN: TestStallPopulationsPartitionTheNonTerminalStatuses
type stallPopulation struct {
	label string
	after string // a Postgres interval literal
	match func(s protocol.Status, asking bool) bool
}

// askedIf is an ask for the domain predicates: any non-empty id reads as open.
func askedIf(asking bool) string {
	if asking {
		return "asking"
	}
	return ""
}

// clause renders the population as a SQL predicate over `status` and
// `asked_vendor_order_id`: one arm per side of the ask the kind holds a status
// on. A kind whose predicate matches nothing renders `FALSE` rather than an
// empty `IN ()`, a syntax error. That is a definition mistake, which
// TestStallPopulationClausesAreRealSQL catches, so this only has to fail
// harmlessly.
func (p stallPopulation) clause() string {
	var arms []string
	for _, asking := range []bool{false, true} {
		list := protocol.StatusSQLList(func(s protocol.Status) bool { return p.match(s, asking) })
		if list == "" {
			continue
		}
		op := "="
		if asking {
			op = "<>"
		}
		arms = append(arms, fmt.Sprintf("(status IN (%s) AND asked_vendor_order_id %s '')", list, op))
	}
	if len(arms) == 0 {
		return "FALSE"
	}
	return "(" + strings.Join(arms, " OR ") + ")"
}

// stallPopulations PARTITIONS the non-terminal orders, by status and ask. Every
// one of them is in exactly one kind, which is what makes "nothing is stalled" a
// statement about the whole plant rather than about the statuses somebody
// remembered.
//
// The three kinds are progress shapes, not lifecycle stages:
//
//   - DWELLING AT A MARK is a robot committed and standing still. Core owes it a
//     decision, so the threshold is the length of somebody else's lane transit.
//   - PARKED is pre-dispatch: no robot is committed or asked for, the order is
//     waiting for material, a slot, a lane or the fleet. Long waits here are
//     legitimate. domain.PreDispatch is exactly this set: pending or queued,
//     no ask open.
//   - IN FLIGHT is everything else non-terminal: asked for, handed over, moving,
//     or waiting on a human (delivered), plus the compound parent's own
//     `reshuffling`.
var stallPopulations = []stallPopulation{
	{
		label: "dwelling at a mark",
		after: "90 seconds",
		match: func(s protocol.Status, _ bool) bool { return s == protocol.StatusStaged },
	},
	{
		label: "parked",
		after: "15 minutes",
		match: func(s protocol.Status, asking bool) bool { return domain.PreDispatch(s, askedIf(asking)) },
	},
	{
		label: "in flight",
		after: "20 minutes",
		match: func(s protocol.Status, asking bool) bool {
			return !protocol.IsTerminal(s) && !domain.PreDispatch(s, askedIf(asking)) && s != protocol.StatusStaged
		},
	},
}

// digDistribution answers how many robots a dig actually costs.
// Keyed on the PARENT, counting distinct non-empty robot ids across its legs —
// a leg that never reached the fleet has no robot and must not count as one.
func digDistribution(db *store.DB, u *unrun) digStats {
	d := digStats{byRobotCount: map[int]int{}}
	rows, err := db.DB.Query(`
		SELECT parent_order_id,
		       COUNT(*)                                              AS legs,
		       COUNT(DISTINCT NULLIF(robot_id, ''))                  AS robots
		FROM orders
		WHERE parent_order_id IS NOT NULL
		GROUP BY parent_order_id`)
	if err != nil {
		u.fail(measureDigs, err)
		return d
	}
	defer rows.Close()
	for rows.Next() {
		var parent int64
		var legs, robots int
		if err := rows.Scan(&parent, &legs, &robots); err != nil {
			u.fail(measureDigs, err)
			return d
		}
		d.parents++
		d.legs += legs
		d.byRobotCount[robots]++
		if legs > d.maxLegs {
			d.maxLegs = legs
		}
	}
	if err := rows.Err(); err != nil {
		u.fail(measureDigs, err)
		return d
	}
	return d
}

// robotReuse answers whether the same robot takes leg N+1 after finishing leg
// N, and whether the resumed parent's own retrieve goes to the robot that
// cleared the last blocker. Sim assignment is not RDS assignment: this does not
// measure whether the vendor prefers the nearby robot, only whether Core's
// timing leaves that robot free and nearest when the next create fires.
func robotReuse(db *store.DB, u *unrun) reuseStats {
	var s reuseStats
	rows, err := db.DB.Query(`
		SELECT parent_order_id, robot_id
		FROM orders
		WHERE parent_order_id IS NOT NULL AND robot_id <> ''
		ORDER BY parent_order_id, sequence`)
	if err != nil {
		u.fail(measureReuse, err)
		return s
	}
	defer rows.Close()
	var lastParent sql.NullInt64
	var lastRobot string
	for rows.Next() {
		var parent int64
		var robot string
		if err := rows.Scan(&parent, &robot); err != nil {
			u.fail(measureReuse, err)
			return s
		}
		if lastParent.Valid && lastParent.Int64 == parent {
			s.consecutivePairs++
			if robot == lastRobot {
				s.sameRobot++
			}
		}
		lastParent = sql.NullInt64{Int64: parent, Valid: true}
		lastRobot = robot
	}
	if err := rows.Err(); err != nil {
		u.fail(measureReuse, err)
		return s
	}
	// The resume leg: the parent's own robot against its LAST child's robot.
	rows2, err := db.DB.Query(`
		SELECT p.robot_id, c.robot_id
		FROM orders p
		JOIN LATERAL (
			SELECT robot_id FROM orders c
			WHERE c.parent_order_id = p.id AND c.robot_id <> ''
			ORDER BY c.sequence DESC LIMIT 1
		) c ON TRUE
		WHERE p.robot_id <> ''`)
	if err != nil {
		u.fail(measureReuse, err)
		return s
	}
	defer rows2.Close()
	for rows2.Next() {
		var parentRobot, lastChild string
		if err := rows2.Scan(&parentRobot, &lastChild); err != nil {
			u.fail(measureReuse, err)
			return s
		}
		s.resumes++
		if parentRobot == lastChild {
			s.resumeSameRobot++
		}
	}
	if err := rows2.Err(); err != nil {
		u.fail(measureReuse, err)
		return s
	}
	return s
}

// laneShapes reads where blockers lie after hours of digging. Depth 1 is the
// mouth; a lane emptied mouth-first and refilled deepest-first stays
// contiguous from the back, so deepestFull is the drift signal: a lane holding
// bins whose deepest full slot is short of its depth has an empty slot behind
// a cart, an air bubble.
func laneShapes(db *store.DB, u *unrun) []laneShape {
	rows, err := db.DB.Query(`
		SELECT g.name                                            AS grp,
		       l.name                                            AS lane,
		       (COALESCE(NULLIF(p.value, ''), NULLIF(gp.value, '')) IS NOT NULL) AS marked,
		       COUNT(s.id)                                        AS depth,
		       COUNT(b.id)                                        AS occupied,
		       COALESCE(MAX(s.depth) FILTER (WHERE b.id IS NOT NULL), 0) AS deepest_full
		FROM nodes l
		JOIN nodes g            ON g.id = l.parent_id
		LEFT JOIN nodes s       ON s.parent_id = l.id
		LEFT JOIN bins  b       ON b.node_id = s.id
		LEFT JOIN node_properties p  ON p.node_id  = l.id AND p.key = $1
		-- THE GROUP'S LIST IS THE OTHER HALF. The wait points moved to the NGRP;
		-- the lane key is the legacy override and still wins for its own lane.
		-- Reading only the lane key reports a group-gated plant as ungated, which
		-- makes the whole gated-vs-ungated comparison this file exists for read
		-- zero in the gated column and every lane in the ungated one.
		LEFT JOIN node_properties gp ON gp.node_id = g.id AND gp.key = $2
		WHERE l.node_type_id = (SELECT id FROM node_types WHERE code = 'LANE')
		GROUP BY g.name, l.name, marked
		ORDER BY g.name, l.name`, dispatch.PropLaneGatePoint, dispatch.PropGroupWaitPoints)
	if err != nil {
		u.fail(measureLanes, err)
		return nil
	}
	defer rows.Close()
	var out []laneShape
	for rows.Next() {
		var s laneShape
		if err := rows.Scan(&s.group, &s.lane, &s.marked, &s.depth, &s.occupied, &s.deepestFull); err != nil {
			u.fail(measureLanes, err)
			return nil
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		u.fail(measureLanes, err)
		return nil
	}
	return out
}

// gatedVsUngated is the case for marks, in numbers: completed orders, waits
// and cycle time on marked lanes against unmarked ones. An order counts for
// the lane of its source node, or of its delivery node when it names no
// source. Orders touching no lane are excluded rather than counted as
// ungated, because they never asked the question.
func gatedVsUngated(db *store.DB, u *unrun) map[bool]flowStats {
	out := map[bool]flowStats{}
	rows, err := db.DB.Query(`
		WITH touched AS (
			SELECT o.id,
			       o.status,
			       o.queue_cause,
			       EXTRACT(EPOCH FROM (o.completed_at - o.created_at)) AS cycle_s,
			       (COALESCE(NULLIF(p.value, ''), NULLIF(gp.value, '')) IS NOT NULL) AS marked
			FROM orders o
			JOIN nodes s  ON s.name = COALESCE(NULLIF(o.source_node, ''), o.delivery_node)
			JOIN nodes l  ON l.id = s.parent_id
			LEFT JOIN node_properties p  ON p.node_id  = l.id AND p.key = $1
			-- Same two-key read as laneShapes; see the note there.
			LEFT JOIN node_properties gp ON gp.node_id = l.parent_id AND gp.key = $3
			WHERE l.node_type_id = (SELECT id FROM node_types WHERE code = 'LANE')
		)
		SELECT marked,
		       COUNT(*) FILTER (WHERE status = $2)                   AS completed,
		       COUNT(*) FILTER (WHERE queue_cause IS NOT NULL
		                          AND queue_cause <> '')             AS waits,
		       COALESCE(AVG(cycle_s) FILTER (WHERE status = $2), 0)  AS avg_cycle
		FROM touched GROUP BY marked`, dispatch.PropLaneGatePoint, string(protocol.StatusConfirmed),
		dispatch.PropGroupWaitPoints)
	if err != nil {
		u.fail(measureGated, err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var marked bool
		var f flowStats
		if err := rows.Scan(&marked, &f.completed, &f.waits, &f.avgCycleS); err != nil {
			u.fail(measureGated, err)
			return out
		}
		out[marked] = f
	}
	if err := rows.Err(); err != nil {
		u.fail(measureGated, err)
		return out
	}
	return out
}

// dwellDuration measures how long dig legs stand loaded in the lane they are
// digging: whether the outbound dwell is a pause or a stall. A dwell starts at
// the leg's last `staged` history row and ends at its next status change, the
// release, both written by the lifecycle, so the measure needs no writer of
// its own. The last `staged` row, because a leg digging a marked lane stages
// twice (at the mark to be let in, then at the dwell) and the second is the
// outbound one. An open dwell is aged to the sim clock's now (the newest
// history row, on the clock history is stamped on) and counted: a leg still
// standing is the population a ballooning trend is made of.
// PIN: TestDwell_AnOpenDwellIsAgedOnTheSimClock
func dwellDuration(db *store.DB, u *unrun) dwellStats {
	var s dwellStats
	// The terminal set is RENDERED from the transition table rather than passed as
	// an array parameter: that is how every other status predicate in this tree is
	// written (protocol.TerminalStatusSQLList), and a second spelling of "which
	// statuses are terminal" is exactly what a status added later would break.
	err := db.DB.QueryRow(fmt.Sprintf(`
		WITH now_sim AS (SELECT MAX(created_at) AS t FROM order_history),
		last_stage AS (
			SELECT DISTINCT ON (h.order_id) h.order_id, h.created_at AS started
			FROM order_history h
			JOIN orders o ON o.id = h.order_id
			WHERE h.status = $1 AND o.parent_order_id IS NOT NULL
			ORDER BY h.order_id, h.created_at DESC
		),
		dwell AS (
			SELECT ls.order_id,
			       ls.started,
			       (SELECT MIN(h2.created_at) FROM order_history h2
			         WHERE h2.order_id = ls.order_id
			           AND h2.created_at > ls.started
			           AND h2.status <> $1)                       AS ended,
			       (o.delivery_node = '' AND o.status NOT IN (%s)) AS still_open
			FROM last_stage ls
			JOIN orders o ON o.id = ls.order_id
		)
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE still_open),
		       COALESCE(AVG(EXTRACT(EPOCH FROM (COALESCE(ended, (SELECT t FROM now_sim)) - started))), 0),
		       COALESCE(MAX(EXTRACT(EPOCH FROM (COALESCE(ended, (SELECT t FROM now_sim)) - started))), 0)
		FROM dwell`, protocol.TerminalStatusSQLList()),
		string(protocol.StatusStaged)).
		Scan(&s.n, &s.open, &s.avgS, &s.maxS)
	if err != nil {
		u.fail(measureDwell, err)
		return dwellStats{}
	}
	return s
}

// depthCost answers what depth costs, in seconds, before and after
// marks. Bucketed by the SOURCE slot's depth, so a retrieve out of slot 5 lands
// in bucket 5 whether or not it needed a dig.
func depthCost(db *store.DB, u *unrun) []depthBucket {
	rows, err := db.DB.Query(`
		SELECT s.depth,
		       COUNT(*),
		       AVG(EXTRACT(EPOCH FROM (o.completed_at - o.created_at)))
		FROM orders o
		JOIN nodes s ON s.name = o.source_node
		WHERE o.status = $1 AND o.completed_at IS NOT NULL AND s.depth IS NOT NULL
		GROUP BY s.depth ORDER BY s.depth`, string(protocol.StatusConfirmed))
	if err != nil {
		u.fail(measureDepth, err)
		return nil
	}
	defer rows.Close()
	var out []depthBucket
	for rows.Next() {
		var b depthBucket
		if err := rows.Scan(&b.depth, &b.n, &b.avgCycleS); err != nil {
			u.fail(measureDepth, err)
			return nil
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		u.fail(measureDepth, err)
		return nil
	}
	return out
}

func waitCauses(db *store.DB, u *unrun) []causeCount {
	rows, err := db.DB.Query(`
		SELECT queue_cause, COUNT(*) FROM orders
		WHERE queue_cause IS NOT NULL AND queue_cause <> ''
		GROUP BY queue_cause ORDER BY 2 DESC`)
	if err != nil {
		u.fail(measureCauses, err)
		return nil
	}
	defer rows.Close()
	var out []causeCount
	for rows.Next() {
		var c causeCount
		if err := rows.Scan(&c.cause, &c.n); err != nil {
			u.fail(measureCauses, err)
			return nil
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		u.fail(measureCauses, err)
		return nil
	}
	return out
}

// ── the invariants that decide the exit code ──────────────────────────────────
//
// Each is a statement the soak claims: a non-empty result means the claim is
// false, and a non-zero exit is how an unattended run says so.

// invariantChecks is the flat registry checkInvariants runs, in report order:
// one named function per question, listed once, so each can be seeded and
// asserted on its own. Every line a check returns is a violation (collect).
var invariantChecks = []struct {
	name string
	run  func(*store.DB) []string
}{
	{"a terminal order carrying a congestion-shaped queue cause", checkTerminalWithCongestionCause},
	{"a lane with two occupancy owners", checkDoubleOccupancy},
	{"an entrant the lane never saw arrive", checkPhantomEntrants},
	{"a leg that reached the destination end unjudged", checkNotJudgedAtDestEnd},
	{"a leg judged with no bin to judge", checkNotJudgedNoBin},
	{"two legs traversing one lane at once", checkTraversalOverlap},
	{"a reservation still held by a terminal order", checkTerminalOrderReservations},
	{"an order queued five minutes with no cause on the row", checkQueuedWithoutCause},
	{"an order wearing armor the fleet never took", checkArmoredWithNoVendorOrder},
	{"how orders were freed by the periodic floor release", checkFloorReleaseHistogram},
	{"orders waiting under a cause nothing declares", checkUndeclaredWaits},
	{"orders that have not moved for their population's budget", checkStalledOrders},
	{"a negative total UOP across bins", checkNegativeTotalUOP},
	{"a carrier type with no empty left to source", checkExhaustedCarrierPool},
	{"two bins with overlapping residence at one node", checkBinResidenceOverlap},
	{"an order waiting while it holds a hard claim", checkHoldsAtRest},
}

// checkHoldsAtRest reports every order that has not reached `dispatched` and
// holds something hard (orders.HoldsAtRestSQL; compound legs excepted, and a dig
// lock counted apart on the PAIR line). A hard claim is taken for the fleet
// call, so a waiting order that holds one withholds it from every other order
// and counts at the dropoff gate as if it were on its way. The hand takes the
// holds and opens the ask in one transaction (orders.TakeAskTx), so an order
// mid-acquire is not pre-dispatch, and one hit in one sample is a finding.
func checkHoldsAtRest(db *store.DB) []string {
	held, err := orders.ListHoldsAtRest(db.DB)
	if err != nil {
		return []string{failedToRun("holds at rest", err)}
	}
	var out []string
	for _, h := range held {
		out = append(out, "HOLDS AT REST: "+h.Line())
	}
	return out
}

func checkInvariants(db *store.DB) []string {
	var v []string
	for _, c := range invariantChecks {
		v = append(v, c.run(db)...)
	}
	return v
}

// ── the log-only measures ─────────────────────────────────────────────────────

func readLog(source string) *logStats {
	var body string
	switch {
	case source == "-":
		// STDIN, and this is the form that actually works against a container.
		// `-log docker:NAME` shells out to the docker CLI, which is not in the
		// image soakstat ships in — so from inside core it fails, which is
		// where you most want to run it. Piping in is the way:
		//
		//	docker logs shingo-dev-core-1 | \
		//	  docker exec -i shingo-dev-core-1 soakstat -log -
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return &logStats{source: fmt.Sprintf("stdin read failed: %v", err)}
		}
		body = string(b)
	case strings.HasPrefix(source, "docker:"):
		out, err := exec.Command("docker", "logs", strings.TrimPrefix(source, "docker:")).CombinedOutput()
		if err != nil {
			return &logStats{source: fmt.Sprintf("docker logs failed: %v — try `docker logs X | soakstat -log -`", err)}
		}
		body = string(out)
	default:
		b, err := os.ReadFile(source)
		if err != nil {
			return &logStats{source: fmt.Sprintf("read failed: %v", err)}
		}
		body = string(b)
	}
	s := &logStats{source: source, lostSlots: map[string]int{}}
	lifted, setDown, counted := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if m := liftRe.FindStringSubmatch(line); m != nil {
			lifted[m[1]] = true
		} else if m := setDownRe.FindStringSubmatch(line); m != nil {
			setDown[m[1]] = true
		} else if m := lostSlotRe.FindStringSubmatch(line); m != nil {
			s.lostSlots[m[1]]++
		} else if m := lastArmRe.FindStringSubmatch(line); m != nil {
			s.lastArmLandings++
			n, _ := strconv.Atoi(m[1])
			s.lastArmRows += n
		} else if m := dissolveRe.FindStringSubmatch(line); m != nil {
			if lifted[m[1]] && !setDown[m[1]] && !counted[m[1]] {
				counted[m[1]] = true
				s.midLiftDissolves++
			}
		}
		switch {
		case strings.Contains(line, "burial-shadow"):
			// A running tally, not an event: logBurialShadow re-emits each line on
			// every reconciliation sweep while it stands, so each counter takes the
			// last value a line reports, not a count of lines. BYPASS= is the
			// should-be-zero (the claim stood before the placer committed); CHURN=
			// is the accepted population. A soft hold buried is data.
			// PIN: TestTallyValue_ReadsTheValueNotTheRepetition
			if n, ok := tallyValue(line, "BYPASS="); ok {
				s.hardN = n
			}
			if n, ok := tallyValue(line, "CHURN="); ok {
				s.churnN = n
			}
			if n, ok := tallyValue(line, "DIGPASTGRANT="); ok {
				s.digPastGrantN = n
			}
			if n, ok := tallyValue(line, "BYPASS-UNDATED="); ok {
				s.undatedN = n
			}
			if n, ok := tallyValue(line, "soft-hold burials "); ok {
				s.softN = n
			}
		case strings.Contains(line, "outranked the holder on a positional blocker"):
			// Per event: one line per steal. The phrase is the substring both
			// steal logs share (the ordinary un-point and the cart's); reaching
			// either means the dig won the rank contest.
			s.stealN++
		}
	}
	return s
}

// ── output ────────────────────────────────────────────────────────────────────

func (r *report) report() {
	// A STOPPED LINE FIRST: a line that stopped before the end is the jam the
	// stranded table can miss (its waiters can each look released).
	for _, s := range stoppedLines(r.edges) {
		fmt.Println(stoppedText(s))
	}
	// THE JAM CHECK FIRST. Throughput is read only after it, never before.
	r.printStranded()
	fmt.Println("SOAK MEASURES")
	fmt.Println(strings.Repeat("=", 78))
	r.printFailedToRun()

	c := r.orders
	fmt.Printf("\nORDERS  total %s · completed %s · failed %s · cancelled %s · in-flight %s · queued %s\n",
		c.total, c.completed, c.failed, c.cancelled, c.inFlight, c.queued)

	fmt.Printf("\n[3.8] ROBOTS PER DIG  ")
	if r.unrunMeasures[measureDigs] {
		fmt.Println("FAILED-TO-RUN")
	} else {
		fmt.Printf("%d digs, %d legs, deepest %d legs\n", r.digs.parents, r.digs.legs, r.digs.maxLegs)
	}
	for n := 0; n <= 6; n++ {
		if k, ok := r.digs.byRobotCount[n]; ok {
			fmt.Printf("        %d robot(s): %d dig(s)%s\n", n, k, tailNote(n))
		}
	}

	fmt.Printf("\n[8.8] ROBOT REUSE ACROSS LEGS  ")
	if r.unrunMeasures[measureReuse] {
		fmt.Println("FAILED-TO-RUN")
	} else if r.robotReuse.consecutivePairs == 0 {
		fmt.Println("no consecutive leg pairs yet")
	} else {
		fmt.Printf("%d/%d leg handoffs kept the same robot (%.0f%%)\n",
			r.robotReuse.sameRobot, r.robotReuse.consecutivePairs,
			100*float64(r.robotReuse.sameRobot)/float64(r.robotReuse.consecutivePairs))
	}
	if r.robotReuse.resumes > 0 {
		fmt.Printf("        %d/%d resumed parents reused the last blocker's robot\n",
			r.robotReuse.resumeSameRobot, r.robotReuse.resumes)
	}
	fmt.Println("        caveat: sim assignment is not RDS assignment — this measures whether")
	fmt.Println("        our timing INVITES chaining, not whether the vendor prefers it.")

	fmt.Printf("\n[8.2] GATED vs UNGATED%s\n", unrunTag(r, measureGated))
	fmt.Printf("        %-9s %9s %9s %12s\n", "lane", "completed", "waits", "avg cycle s")
	for _, marked := range []bool{true, false} {
		f := r.gated[marked]
		fmt.Printf("        %-9s %9d %9d %12.1f\n", markedLabel(marked), f.completed, f.waits, f.avgCycleS)
	}

	fmt.Printf("\n[8.6] TIME TO COMPLETE BY SOURCE DEPTH%s\n", unrunTag(r, measureDepth))
	for _, b := range r.depthCost {
		fmt.Printf("        depth %d: n=%-5d avg %.1fs\n", b.depth, b.n, b.avgCycleS)
	}

	fmt.Printf("\n[8.1] LANE SHAPE  (air bubble = occupied>0 with the mouth empty)%s\n", unrunTag(r, measureLanes))
	fmt.Printf("        %-10s %-8s %-7s %6s %9s %10s\n", "group", "lane", "marked", "depth", "occupied", "deepest")
	for _, l := range r.lanes {
		fmt.Printf("        %-10s %-8s %-7s %6d %9d %10d\n",
			l.group, l.lane, yesNo(l.marked), l.depth, l.occupied, l.deepestFull)
	}

	if r.unrunMeasures[measureDwell] {
		fmt.Printf("\n[R.71] OUTBOUND DWELL  FAILED-TO-RUN\n")
	} else {
		fmt.Printf("\n[R.71] OUTBOUND DWELL  %d leg(s) dwelled · avg %.1fs · max %.1fs · %d still standing\n",
			r.dwell.n, r.dwell.avgS, r.dwell.maxS, r.dwell.open)
	}
	fmt.Println("        A dwell is a dig leg standing in the lane it is digging, holding a blocker,")
	fmt.Println("        while Core chooses where it goes. EXPECTED FLAT and short: the ordinary case")
	fmt.Println("        is an open destination and a robot that barely pauses. A rising average or a")
	fmt.Println("        max that keeps growing means legs are standing loaded in a group with nowhere")
	fmt.Println("        to put anything — the signal for the oracle to stop starting digs into a")
	fmt.Println("        lock-saturated group (§R.71 rider 2). It is a WATCHED measure, not a gate:")
	fmt.Println("        no per-node dweller counting is built, by owner ruling.")

	fmt.Printf("\n[8.4] DISSOLVES  %s  (with a leg mid-lift: %s)\n", r.dissolves, r.midLiftText())
	fmt.Println("        NOTE: the catalog expected ~0 'with settle-then-plan'. That mechanism")
	fmt.Println("        does not exist (see FINDINGS F-02) — the dissolve is the built answer,")
	fmt.Println("        so this number is the RATE OF THE RACE, not a defect count.")

	fmt.Printf("\n[7.5] SHADOW COUNTERS + [8.5] STEALS\n")
	if r.logCounts == nil {
		fmt.Println("        n/a (no -log). A zero nobody measured is worse than no number.")
	} else if r.logCounts.softN+r.logCounts.hardN+r.logCounts.churnN+r.logCounts.stealN == 0 && strings.Contains(r.logCounts.source, "failed") {
		fmt.Printf("        n/a — %s\n", r.logCounts.source)
	} else {
		fmt.Printf("        soft burials (data):     %d\n", r.logCounts.softN)
		// The hard count is TWO numbers since the PLAN R.4 split, and printing only
		// the tripwire would hide the population it was mostly made of. Bypass is
		// the should-be-zero (never-asked); churn is approved-then-invalidated,
		// which the design accepts and heals — non-zero there is the measured price
		// of law 6, not a finding.
		fmt.Printf("        hard burials (TRIPWIRE): %d   <- expected value is ZERO (never-asked)\n", r.logCounts.hardN)
		fmt.Printf("        approved-then-invalid.:  %d   <- accepted churn, healed\n", r.logCounts.churnN)
		fmt.Printf("        dig past grant:          %d   <- expected value is ZERO (the dig's planner)\n", r.logCounts.digPastGrantN)
		fmt.Printf("        of the tripwire, undated: %d   <- no moment to compare; a missing date\n", r.logCounts.undatedN)
		fmt.Printf("        dig steals:              %d\n", r.logCounts.stealN)
		fmt.Printf("        slots lost choose->claim: %s\n", lostSlotsText(r.logCounts.lostSlots))
	}

	if r.unrunMeasures[measureCauses] {
		fmt.Printf("\nWAIT CAUSES SEEN  FAILED-TO-RUN\n")
	} else if len(r.waitCauses) > 0 {
		fmt.Printf("\nWAIT CAUSES SEEN\n")
		for _, c := range r.waitCauses {
			fmt.Printf("        %-28s %d\n", c.cause, c.n)
		}
	}

	r.printPullSection()
	printDivergences(r.divergences, r.unrunMeasures[measureDivergence])
	r.printHandoffSections()
	printForecast(os.Stdout, r.forecast, r.unrunMeasures[measureForecast])

	r.printInvariants()
}

// printInvariants is the report's last section: every violation found, or all
// clear only when every instrument ran.
func (r *report) printInvariants() {
	fmt.Printf("\nINVARIANTS\n")
	switch {
	case len(r.violations) == 0 && len(r.failedToRun) == 0:
		fmt.Println("        all clear")
	case len(r.violations) == 0:
		fmt.Printf("        NOT clear: no violation found, but %d instrument(s) failed to run (above)\n", len(r.failedToRun))
	}
	for _, v := range r.violations {
		fmt.Printf("        VIOLATION: %s\n", v)
	}
}

// printFailedToRun lists the instruments that did not measure, when any.
func (r *report) printFailedToRun() {
	if len(r.failedToRun) == 0 {
		return
	}
	fmt.Printf("\nFAILED TO RUN — %d instrument(s) did not measure; their sections read FAILED-TO-RUN, not zero\n", len(r.failedToRun))
	for _, l := range r.failedToRun {
		fmt.Printf("        %s\n", l)
	}
}

// printStranded prints the stranded-orders table and Active Orders, or says the
// table failed to run (stranded.go), and then the fixture balance, which is what
// tells a fixture's material waits from Core's.
func (r *report) printStranded() {
	if r.stranded == nil {
		fmt.Println("STRANDED ORDERS AT RUN END  FAILED-TO-RUN")
		fmt.Println()
	} else {
		r.stranded.print()
	}
	printLineTicks(r.edges)
	printBalance(r.balance, r.unrunMeasures[measureBalance])
}

// summary is the one line a soak run is read by at a glance, with the
// tripwire and the violation count on it: the two numbers that decide whether
// anyone needs to look further.
func (r *report) summary() string {
	hard := "?"
	if r.logCounts != nil {
		hard = fmt.Sprintf("%d", r.logCounts.hardN)
	}
	reuse := "n/a"
	if r.robotReuse.consecutivePairs > 0 {
		reuse = fmt.Sprintf("%.0f%%", 100*float64(r.robotReuse.sameRobot)/float64(r.robotReuse.consecutivePairs))
	}
	jam := "stranded ?"
	if r.stranded != nil {
		jam = "stranded " + r.stranded.verdict()
	}
	if !r.unrunMeasures[measureBalance] {
		jam += " · " + balanceFlags(r.balance)
	}
	return jam + " · " + fmt.Sprintf(
		"SOAK: orders %s done/%s fail · digs %d (max %d legs) · reuse %s · gated %.0fs vs ungated %.0fs · "+
			"dwell %d avg %.0fs max %.0fs (%d open) · dissolves %s (mid-lift %s) · hard-burials %s · holds-at-rest %d · violations %d · failed-to-run %d",
		r.orders.completed, r.orders.failed, r.digs.parents, r.digs.maxLegs, reuse,
		r.gated[true].avgCycleS, r.gated[false].avgCycleS,
		r.dwell.n, r.dwell.avgS, r.dwell.maxS, r.dwell.open,
		r.dissolves, r.midLiftText(), hard, r.pair.holdsAtRest, len(r.violations), len(r.failedToRun))
}

// exitCode is the process exit status for a full report. A soak whose
// instruments did not run is not a clean soak: failed-to-run exits non-zero
// exactly as a violation does.
func (r *report) exitCode() int {
	if len(r.violations) > 0 || len(r.failedToRun) > 0 {
		return 1
	}
	return 0
}

// unrunTag is the heading suffix for a measure section whose query failed.
func unrunTag(r *report, measure string) string {
	if r.unrunMeasures[measure] {
		return "  FAILED-TO-RUN"
	}
	return ""
}

// lostSlotsText is the dwell's lost-slot race per leg: the total, the legs that
// lost one, and the most any one leg lost.
func lostSlotsText(perLeg map[string]int) string {
	total, most := 0, 0
	for _, n := range perLeg {
		total += n
		if n > most {
			most = n
		}
	}
	return fmt.Sprintf("%d over %d leg(s), most on one leg %d", total, len(perLeg), most)
}

// midLiftText is the mid-lift dissolve count, or n/a when no log was read.
func (r *report) midLiftText() string {
	if r.logCounts == nil {
		return "n/a"
	}
	return fmt.Sprintf("%d", r.logCounts.midLiftDissolves)
}

func tailNote(n int) string {
	if n >= 3 {
		return "   <- the tail that prices the chainer"
	}
	return ""
}

func markedLabel(m bool) string {
	if m {
		return "marked"
	}
	return "unmarked"
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "-"
}

// chapterEndCancelCountQuery / chapterEndCancelArgs build the count over EVERY
// way a chapter ends, from dispatch's own list, with a placeholder per entry so
// no driver-array dependency is needed for a two-element IN.
func chapterEndCancelCountQuery() string {
	details := dispatch.ChapterEndCancelDetails()
	ph := make([]string, len(details))
	for i := range details {
		ph[i] = fmt.Sprintf("$%d", i+1)
	}
	return `SELECT COUNT(*) FROM orders WHERE error_detail IN (` + strings.Join(ph, ",") + `)`
}

func chapterEndCancelArgs() []any {
	details := dispatch.ChapterEndCancelDetails()
	args := make([]any, len(details))
	for i, d := range details {
		args[i] = d
	}
	return args
}

// scalar runs a one-number query and returns its error. A failed query is not
// a reading of any value: every caller reports its check or measure as FAILED
// TO RUN.
// PIN: TestScalarSurfacesQueryErrors
// PIN: TestEveryCheckReportsFailedToRunOnABrokenDB
func scalar(db *store.DB, q string, args ...any) (int, error) {
	var n int
	if err := db.DB.QueryRow(q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// tallyValue pulls the integer immediately following `prefix` out of a running
// tally line, e.g. "BYPASS=3" or "soft-hold burials 12 (longest ...)".
//
// It exists because the burial-shadow lines are re-emitted every sweep, so the
// only honest reading is the VALUE they carry rather than how many times they
// were printed. Returns false when the prefix is absent or not followed by
// digits, so a format change degrades to "no reading" instead of to a wrong one.
func tallyValue(line, prefix string) (int, bool) {
	i := strings.Index(line, prefix)
	if i < 0 {
		return 0, false
	}
	rest := line[i+len(prefix):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

// checkTerminalWithCongestionCause reports a failed order carrying a congestion-shaped queue cause.
func checkTerminalWithCongestionCause(db *store.DB) []string {
	var out []string
	// "Terminating demand is a no-no", executable. A congestion-shaped cause on
	// a failed order means something waited and then died anyway.
	n, err := scalar(db, `
		SELECT COUNT(*) FROM orders
		WHERE status = $1
		  AND queue_cause IS NOT NULL AND queue_cause <> ''
		  AND queue_cause NOT IN ('config-failure', 'fleet-error')`,
		string(protocol.StatusFailed))
	if err != nil {
		return append(out, failedToRun("terminal order with a congestion-shaped cause", err))
	}
	if n > 0 {
		out = append(out, fmt.Sprintf("%d order(s) FAILED carrying a congestion-shaped queue cause", n))
	}
	return out
}

// checkDoubleOccupancy reports a lane with two occupancy owners.
func checkDoubleOccupancy(db *store.DB) []string {
	var out []string

	// Two occupants in one lane: hold B admits the asker and refuses everyone
	// else, so two owners is the hold not holding. Not the whole collision
	// check: an order drops its row when it lifts its bin, while its robot still
	// drives out, so two robots can share a lane on one row
	// (checkTraversalOverlap is the other half).
	n, err := scalar(db, `
		SELECT COUNT(*) FROM (
			SELECT node_id FROM reservations
			WHERE resource_kind = 'occupancy' AND state <> 'released'
			GROUP BY node_id HAVING COUNT(DISTINCT order_id) > 1
		) x`)
	if err != nil {
		return append(out, failedToRun("double occupancy", err))
	}
	if n > 0 {
		out = append(out, fmt.Sprintf("%d lane(s) with TWO occupancy owners", n))
	}
	return out
}

// checkPhantomEntrants reports an entrant the lane never saw arrive: an order
// past pre-dispatch with a vendor order, sent to pick in a lane, whose bin is
// still in that lane and which holds no occupancy row there. It asks after a
// row that should exist, where the other occupancy checks hunt rows that
// should not. Staged orders (a gate-staged order dwells outside the corridor
// and holds no row) are excluded. Only the source end is judged: an order
// drops its row when its bin lifts, and a multi-segment order takes occupancy
// for its pre-wait nodes only, so no column here can judge the destination
// end without the plan (checkNotJudgedAtDestEnd counts what it leaves).
// Scar: soakstat-phantom-entrant-source-end
// PIN: TestCharSeam_GatedCreate_TakesNoOccupancyUntilTheTail
func checkPhantomEntrants(db *store.DB) []string {
	var out []string

	// The discriminator is where the bin is: while the bin is still in the
	// source lane the robot is inbound or inside and must be declared; once it
	// has left, the release was right. Reported with lane and status, for the
	// reader to judge.
	phantomQ := fmt.Sprintf(`
		SELECT DISTINCT o.id, o.status, l.name
		FROM orders o
		JOIN nodes s ON s.name = o.source_node
		JOIN nodes l ON l.id = s.parent_id
		JOIN node_types lt ON lt.id = l.node_type_id AND lt.code = 'LANE'
		LEFT JOIN reservations r
		       ON r.order_id = o.id AND r.resource_kind = 'occupancy'
		      AND r.node_id = l.id AND r.state <> 'released'
		JOIN order_bins ob ON ob.order_id = o.id AND `+store.StepNodeSQL("o", "ob.pick_step")+` = o.source_node
		JOIN bins b   ON b.id = ob.bin_id
		LEFT JOIN nodes bn ON bn.id = b.node_id
		WHERE o.vendor_order_id <> ''
		  AND o.status NOT IN (%s)
		  AND %s
		  AND o.status <> '%s'
		  AND r.id IS NULL
		  AND bn.parent_id IS NOT DISTINCT FROM l.id
		ORDER BY o.id LIMIT 12`,
		protocol.TerminalStatusSQLList(), orders.PastPreDispatchSQL("o"),
		protocol.StatusStaged)
	rows, err := db.DB.Query(phantomQ)
	if err != nil {
		return append(out, failedToRun("phantom entrants", err))
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var status, lane string
		if err := rows.Scan(&id, &status, &lane); err != nil {
			return append(out, failedToRun("phantom entrants", err))
		}
		out = append(out, fmt.Sprintf(
			"PHANTOM ENTRANT: order %d (%s) was sent to pick in lane %s, its bin is still in "+
				"that lane so it has not lifted, and it holds no occupancy row — it is invisible "+
				"to everyone else's admission", id, status, lane))
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("phantom entrants", err))
	}
	rows.Close()
	return out
}

// checkNotJudgedAtDestEnd reports a leg that reached the destination end unjudged.
func checkNotJudgedAtDestEnd(db *store.DB) []string {
	var out []string

	// What the phantom check refuses to judge, counted rather than dropped, so
	// a filter that removes its hard cases does not read as covering them: the
	// dest-end rows (by design or not, which needs the plan) here, and
	// executing orders carrying no cart in checkNotJudgedNoBin.
	n, err := scalar(db, fmt.Sprintf(`
		SELECT COUNT(DISTINCT o.id)
		FROM orders o
		JOIN nodes s ON s.name = o.delivery_node
		JOIN nodes l ON l.id = s.parent_id
		JOIN node_types lt ON lt.id = l.node_type_id AND lt.code = 'LANE'
		LEFT JOIN reservations r
		       ON r.order_id = o.id AND r.resource_kind = 'occupancy'
		      AND r.node_id = l.id AND r.state <> 'released'
		WHERE o.vendor_order_id <> ''
		  AND o.status NOT IN (%s)
		  AND %s
		  AND o.status <> '%s'
		  AND r.id IS NULL`,
		protocol.TerminalStatusSQLList(), orders.PastPreDispatchSQL("o"),
		protocol.StatusStaged))
	if err != nil {
		return append(out, failedToRun("not judged (dest end)", err))
	}
	if n > 0 {
		out = append(out, fmt.Sprintf(
			"NOT JUDGED (dest end): %d executing order(s) name a delivery node in a lane and hold no "+
				"occupancy row. Expected whenever that dropoff is in a post-wait segment the robot "+
				"has not been sent on — deciding needs steps_json, which this tool does not parse. "+
				"Neither a violation nor a clean bill", n))
	}
	return out
}

// checkNotJudgedNoBin reports executing orders in a lane with no occupancy row
// and no cart, so no cart to locate against the mouth.
func checkNotJudgedNoBin(db *store.DB) []string {
	var out []string
	n, err := scalar(db, fmt.Sprintf(`
		SELECT COUNT(DISTINCT o.id)
		FROM orders o
		JOIN nodes s ON s.name IN (o.source_node, o.delivery_node)
		JOIN nodes l ON l.id = s.parent_id
		JOIN node_types lt ON lt.id = l.node_type_id AND lt.code = 'LANE'
		LEFT JOIN reservations r
		       ON r.order_id = o.id AND r.resource_kind = 'occupancy'
		      AND r.node_id = l.id AND r.state <> 'released'
		WHERE o.vendor_order_id <> ''
		  AND o.status NOT IN (%s)
		  AND %s
		  AND o.status <> '%s'
		  AND r.id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id)`,
		protocol.TerminalStatusSQLList(), orders.PastPreDispatchSQL("o"),
		protocol.StatusStaged))
	if err != nil {
		return append(out, failedToRun("not judged (no bin)", err))
	}
	if n > 0 {
		out = append(out, fmt.Sprintf(
			"NOT JUDGED (no bin): %d executing order(s) in a lane hold no occupancy row AND carry no "+
				"cart (no row), so there is no cart to locate against the mouth. An executing order "+
				"carrying no cart is its own finding", n))
	}
	return out
}

// checkTraversalOverlap reports two legs traversing one lane at once: a lane
// where one order holds occupancy while another, its bin already out of the
// lane and its row released, is still driving out of it. That is one row and
// one un-rowed robot, which checkDoubleOccupancy cannot see. A non-zero count
// is the early exit release's window biting rather than proof that something
// broke, though its line, like every check's, is a violation (collect).
func checkTraversalOverlap(db *store.DB) []string {
	var out []string

	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT l.name, COUNT(DISTINCT o.id)
		FROM orders o
		JOIN nodes s  ON s.name = o.source_node
		JOIN nodes l  ON l.id = s.parent_id
		JOIN node_types lt ON lt.id = l.node_type_id AND lt.code = 'LANE'
		LEFT JOIN reservations r
		       ON r.order_id = o.id AND r.resource_kind = 'occupancy'
		      AND r.node_id = l.id AND r.state <> 'released'
		JOIN order_bins ob ON ob.order_id = o.id AND `+store.StepNodeSQL("o", "ob.pick_step")+` = o.source_node
		JOIN bins b   ON b.id = ob.bin_id
		LEFT JOIN nodes bn ON bn.id = b.node_id
		WHERE o.vendor_order_id <> ''
		  AND o.status NOT IN (%s)
		  AND %s
		  AND o.status <> '%s'
		  AND r.id IS NULL
		  AND bn.parent_id IS DISTINCT FROM l.id
		  AND EXISTS (
		    SELECT 1 FROM reservations h
		    WHERE h.resource_kind = 'occupancy' AND h.state <> 'released'
		      AND h.node_id = l.id AND h.order_id <> o.id
		  )
		GROUP BY l.name ORDER BY l.name LIMIT 12`,
		protocol.TerminalStatusSQLList(), orders.PastPreDispatchSQL("o"),
		protocol.StatusStaged))
	if err != nil {
		return append(out, failedToRun("traversal overlap", err))
	}
	defer rows.Close()
	for rows.Next() {
		var lane string
		var n int
		if err := rows.Scan(&lane, &n); err != nil {
			return append(out, failedToRun("traversal overlap", err))
		}
		out = append(out, fmt.Sprintf(
			"TRAVERSAL OVERLAP (watch, not a violation): lane %s has an occupancy holder AND %d "+
				"order(s) still driving out of it having already released. This is the window the "+
				"exit release opened by owner ruling — it is what the EXIT MARKER decision waits "+
				"on, and the phantom count is not", lane, n))
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("traversal overlap", err))
	}
	rows.Close()
	return out
}

// checkTerminalOrderReservations reports a reservation still held by a terminal order.
func checkTerminalOrderReservations(db *store.DB) []string {
	var out []string

	// A hold outliving its order: terminalization releases by order, so a live
	// reservation owned by a terminal order is an orphan nothing will clear.
	// Broken out by kind, because a leaked occupancy row is a lane that reads
	// occupied to every future entrant, and a leaked slot or mouth row is
	// narrower.
	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT r.resource_kind, COUNT(*) FROM reservations r
		JOIN orders o ON o.id = r.order_id
		WHERE r.state <> 'released'
		  AND o.status IN (%s)
		GROUP BY 1 ORDER BY 1`, protocol.TerminalStatusSQLList()))
	if err != nil {
		return append(out, failedToRun("reservations held by terminal orders", err))
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return append(out, failedToRun("reservations held by terminal orders", err))
		}
		detail := ""
		if kind == "occupancy" {
			detail = " — that lane reads OCCUPIED to every future entrant, permanently"
		}
		out = append(out, fmt.Sprintf("%d %s reservation(s) held by a TERMINAL order%s", n, kind, detail))
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("reservations held by terminal orders", err))
	}
	rows.Close()
	return out
}

// checkQueuedWithoutCause reports an order waiting five minutes with no cause on
// the row: one in a waiting status (protocol.WaitingStatusSQLList), or a
// compound leg waiting `pending` behind its sibling. It is the plant twin of
// the lifecycle's refusal to write `queued` without a code
// (dispatch.WaitWithoutCause). It ages created_at against Postgres's now().
func checkQueuedWithoutCause(db *store.DB) []string {
	var out []string

	// A parked order nobody can explain is the shape parking exists to refuse.
	// A dig leg born `pending` behind its sibling waits too, and is read here.
	// Scar: soakstat-pending-dig-leg-is-a-wait
	n, err := scalar(db, fmt.Sprintf(`
		SELECT COUNT(*) FROM orders
		WHERE (status IN (%s) OR (status = '%s' AND parent_order_id IS NOT NULL))
		  AND (queue_cause IS NULL OR queue_cause = '')
		  AND created_at < now() - interval '5 minutes'`,
		protocol.WaitingStatusSQLList(), protocol.StatusPending))
	if err != nil {
		return append(out, failedToRun("waiting with no cause", err))
	}
	if n > 0 {
		out = append(out, fmt.Sprintf("%d order(s) waiting 5min+ with NO cause on the row", n))
	}
	return out
}

// checkArmoredWithNoVendorOrder reports an order wearing armor the fleet never
// took, the crash sliver: an order in a fleet-active status
// (protocol.VendorActiveStatusSQLList) with an empty vendor_order_id, updated
// more than five minutes ago. Every other dispatched-family check filters for
// a vendor id, and the poller's re-registration selects non-empty ids only
// (orders.ListTrackedVendorOrderIDs), so nothing else watches it.
// orders_dispatched_names_its_job refuses a new one and is NOT VALID, so it
// finds a row written before the rule. The age bound, the same five minutes
// as checkQueuedWithoutCause and testdb's crashSliverAge, makes it a finding
// rather than a race; what to do with the bin and lane it holds is the reader's.
// PIN: TestArmoredWithNoVendorOrder
func checkArmoredWithNoVendorOrder(db *store.DB) []string {
	var out []string
	rows, err := db.DB.Query(fmt.Sprintf(`
		SELECT id, status, EXTRACT(EPOCH FROM (now() - updated_at))::bigint
		FROM orders
		WHERE status IN (%s)
		  AND (vendor_order_id IS NULL OR vendor_order_id = '')
		  AND updated_at < now() - interval '5 minutes'
		ORDER BY id LIMIT 12`, protocol.VendorActiveStatusSQLList()))
	if err != nil {
		return append(out, failedToRun("armored with no fleet order", err))
	}
	defer rows.Close()
	for rows.Next() {
		var id, ageSec int64
		var status string
		if err := rows.Scan(&id, &status, &ageSec); err != nil {
			return append(out, failedToRun("armored with no fleet order", err))
		}
		out = append(out, fmt.Sprintf(
			"ARMORED, NO FLEET ORDER: order %d has been %s for %s with an empty vendor_order_id — "+
				"Core wrote the status and the create never landed, so it holds its claims and its "+
				"lane while nothing polls it (the poller's re-registration selects non-empty ids only)",
			id, status, protocol.FormatDuration(time.Duration(ageSec)*time.Second)))
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("armored with no fleet order", err))
	}
	return out
}

// checkFloorReleaseHistogram reports how orders were freed by the periodic
// floor release, by cause; each line it returns is a violation (collect).
func checkFloorReleaseHistogram(db *store.DB) []string {
	var out []string

	// Every release the lane liveness floor made is a recovery_actions row; this
	// is their histogram by cause, the worklist of waits whose event releaser did
	// not fire. It should trend to zero as the emitters are found, except under
	// fleet-error, which no event announces: those releases are by design, a
	// fleet-health reading, so they are shown apart rather than suppressed.
	rows, err := db.DB.Query(`
		SELECT COALESCE(NULLIF(split_part(split_part(detail, 'cause "', 2), '"', 1), ''), '(none)'),
		       COUNT(*)
		FROM recovery_actions
		WHERE action = $1
		GROUP BY 1 ORDER BY 2 DESC`, dispatch.FloorReleaseAction)
	if err != nil {
		return append(out, failedToRun("floor-release histogram", err))
	}
	defer rows.Close()
	for rows.Next() {
		var cause string
		var n int
		if err := rows.Scan(&cause, &n); err != nil {
			return append(out, failedToRun("floor-release histogram", err))
		}
		switch cause {
		case string(dispatch.CauseFleetRefusedCreate):
			out = append(out, fmt.Sprintf("FLOOR-RELEASE (expected, absence-class): %d under %s — "+
				"no event exists for this; read it as fleet health, not a missing emitter", n, cause))
		case "(none)", "(no cause on the row)":
			// A blank cause is not one missing emitter but two opposite ones: an
			// arm that refused without recording, or nothing having evaluated the
			// order. A third reading, a waiter born this interval with its event
			// behind the floor's tick, is one the floor no longer records (it frees
			// only a waiter its previous pass left waiting, dispatch lane_floor.go).
			out = append(out, fmt.Sprintf("FLOOR-RELEASE (blank cause): %d order(s) freed by the "+
				"floor with NO cause on the row. Three readings: (a) an arm refused them "+
				"without calling setQueueReason; (b) nothing ever evaluated them and the missing "+
				"EVENT is the defect; (c) born this interval, event in flight: the waiter was "+
				"milliseconds old and its event was behind the floor's tick (not a defect; an R1 "+
				"Core no longer records these). Check the log for a refusal naming the order — no "+
				"refusal means (b) or (c); a second \"advancing compound … step N\", a `complex "+
				"release` or a `transit:` line within ~100 ms before the floor line means (c). Not "+
				"an inventory gap either way", n))
		default:
			out = append(out, fmt.Sprintf("FLOOR-RELEASE: %d order(s) freed by the periodic floor "+
				"under cause %s — an event should have done this; see causeReleasers for which",
				n, cause))
		}
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("floor-release histogram", err))
	}
	rows.Close()
	return out
}

// checkUndeclaredWaits reports orders waiting under a cause nothing declares.
func checkUndeclaredWaits(db *store.DB) []string {
	var out []string

	// Observed against declared: the plant's own (status, cause) pairs minus the
	// declared inventory, read from dispatch rather than a copy. A pair the plant
	// produces and the table does not describe is a hold class nobody designed a
	// way out of.
	declared := map[string]bool{}
	for _, c := range dispatch.DeclaredQueueCauses() {
		declared[c] = true
	}
	rows, err := db.DB.Query(`
		SELECT DISTINCT status, COALESCE(queue_cause, '')
		FROM orders
		WHERE COALESCE(queue_cause, '') <> ''`)
	if err != nil {
		return append(out, failedToRun("undeclared waits", err))
	}
	defer rows.Close()
	for rows.Next() {
		var status, cause string
		if err := rows.Scan(&status, &cause); err != nil {
			return append(out, failedToRun("undeclared waits", err))
		}
		if !declared[cause] {
			out = append(out, fmt.Sprintf("UNDECLARED WAIT: orders sit at status=%s under cause %q, "+
				"which has no causeReleasers row — nothing on record says what ends it, and no "+
				"floor claims it", status, cause))
		}
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("undeclared waits", err))
	}
	rows.Close()
	return out
}

// stalledPrefix starts every stall line; the PAIR line counts wedges by it.
const stalledPrefix = "STALLED:"

// checkStalledOrders reports orders that have not moved for their kind's
// budget, each with its cause: the cause is the difference between a long
// honest wait and a wedge, which is the reader's judgement. It watches
// progress, which no invariant above does. The budget is per kind
// (stallPopulations), from what the rig does:
//
//	dwelling at a mark  90s  about the rig's mean cycle; past it, nothing is coming
//	parked              15m  a material wait runs to the next production tick
//	in flight           20m  past the sim's longest transit
//
// One number would flag every honest material wait or miss a stuck dwell; at
// most 12 orders a kind are listed.
// Scar: soakstat-stall-progress-watch
func checkStalledOrders(db *store.DB) []string {
	var out []string

	for _, s := range stallPopulations {
		rows, err := db.DB.Query(fmt.Sprintf(`
			SELECT id, status, COALESCE(NULLIF(queue_cause,''), '(no cause on the row)'),
			       EXTRACT(EPOCH FROM (now() - updated_at))::int
			FROM orders
			WHERE %s AND updated_at < now() - interval '%s'
			ORDER BY updated_at LIMIT 12`, s.clause(), s.after))
		if err != nil {
			out = append(out, failedToRun("stalled orders ("+s.label+")", err))
			continue
		}
		for rows.Next() {
			var id, age int
			var status, cause string
			if err := rows.Scan(&id, &status, &cause, &age); err != nil {
				rows.Close()
				return append(out, failedToRun("stalled orders ("+s.label+")", err))
			}
			out = append(out, fmt.Sprintf(stalledPrefix+" order %d %s (%s) for %dm — cause: %s",
				id, s.label, status, age/60, cause))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return append(out, failedToRun("stalled orders ("+s.label+")", err))
		}
		rows.Close()
	}
	return out
}

// checkNegativeTotalUOP reports a negative total UOP across bins.
func checkNegativeTotalUOP(db *store.DB) []string {
	var out []string

	// The inventory invariant /api/inventory/invariant serves (store's SumBinUOP
	// spells the same sum), on bins.uop_remaining.
	// PIN: TestEverySoakstatQueryRunsAgainstTheMigratedSchema
	total, err := scalar(db, `SELECT COALESCE(SUM(uop_remaining), 0) FROM bins`)
	if err != nil {
		// UNREADABLE is a finding in itself — a zero here would read as
		// "inventory healthy" on a probe that never ran.
		return append(out, failedToRun("negative total UOP", err))
	}
	if total < 0 {
		out = append(out, fmt.Sprintf("negative total UOP across bins: %d", total))
	}
	return out
}

// checkExhaustedCarrierPool reports a carrier type none of whose carriers is
// sourceable as an empty: every carrier full, the deadlock (no producer on the
// type can start another, and none frees one), or empties that exist but are
// claimed, locked, staged, reserved or on a cell's own position, a different
// fault named apart. It counts over bins.EmptyCarrierWhere, the population the
// finders read, at a run's end rather than at seed time: the exhaustion builds
// over a run from a rate asymmetry simcalc cannot predict (simcalc's
// inputCoupling). A bare type is not a pool: its carriers are not sourceable
// as empties by design.
// PIN: TestExhaustedCarrierPool_EveryCarrierFull
// PIN: TestExhaustedCarrierPool_EmptiesThatNobodyCanHave
// PIN: TestExhaustedCarrierPool_ABareTypeIsNotAPool
func checkExhaustedCarrierPool(db *store.DB) []string {
	var out []string

	rows, err := db.DB.Query(`
		SELECT bt.code,
		       COUNT(*) AS total,
		       COUNT(*) FILTER (WHERE COALESCE(b.payload_code, '') <> '') AS full
		FROM bins b
		JOIN bin_types bt ON bt.id = b.bin_type_id
		WHERE NOT bt.bare
		GROUP BY bt.code
		ORDER BY bt.code`)
	if err != nil {
		return append(out, failedToRun("carrier pools", err))
	}
	defer rows.Close()

	type pool struct{ total, full int }
	pools := map[string]pool{}
	for rows.Next() {
		var code string
		var total, full int
		if err := rows.Scan(&code, &total, &full); err != nil {
			return append(out, failedToRun("carrier pools", err))
		}
		pools[code] = pool{total, full}
	}
	if err := rows.Err(); err != nil {
		return append(out, failedToRun("carrier pools", err))
	}
	rows.Close()

	for code, p := range pools {
		if p.total == 0 {
			continue
		}
		// The SOURCEABLE count, over the population the finders read.
		sourceable, err := scalar(db, `SELECT COUNT(*) `+
			bins.BinFromClause+bins.EmptyCarrierWhere+bins.OfTypeArm(1), code)
		if err != nil {
			out = append(out, failedToRun("carrier pool "+code+" sourceable count", err))
			continue
		}
		if sourceable > 0 {
			continue
		}
		// Distinguish the two zeros. Every carrier full is the deadlock; empties
		// that exist but are all spoken for is a different fault with a different
		// fix, and calling both "exhausted" sends the reader to the wrong place.
		switch {
		case p.full == p.total:
			out = append(out, fmt.Sprintf(
				"carrier type %s is exhausted: all %d carriers are FULL, so no produce station "+
					"on this type can start another — and none can free one either",
				code, p.total))
		default:
			out = append(out, fmt.Sprintf(
				"carrier type %s has %d empty carriers and NONE sourceable (%d of %d full): the "+
					"empties exist but are claimed, locked, staged, reserved, or standing on a "+
					"cell's own position",
				code, p.total-p.full, p.full, p.total))
		}
	}
	sort.Strings(out)
	return out
}

// checkBinResidenceOverlap reports a bin placed at a node another bin still
// stands on: positions, which no lane invariant protects. Steps are timed off
// the per-block ledger (mission_events at engine.BlockLegState, one row per
// block the fleet finished), not an order's `delivered` stamp, which times a
// swap's lift and placement at one instant; a final dropoff with no ledger row
// is read from its order's `delivered` row (addFinalDeliveries). Both are
// Core's created_at, one clock; the vendor's stamps in blocks_json are not
// read. It tracks whether a position is occupied, not which bin is on it: a
// pickup frees it, a node whose first event is a lift held a pre-run
// resident, bin ids are labels, and _TRANSIT is excluded.
// PIN: TestBinResidenceOverlap_SingleRobotSwapIsNotAnOverlap
// PIN: TestBinResidenceOverlap_PlacingOntoAnOccupiedPosition
func checkBinResidenceOverlap(db *store.DB) []string {
	type ev = residenceEvent
	events := map[string][]ev{} // node → events

	// ── EXECUTED BLOCKS ────────────────────────────────────────────────────
	rows, err := db.DB.Query(`
		SELECT me.order_id, me.created_at, me.blocks_json,
		       COALESCE((SELECT json_agg(json_build_array(ob.bin_id, `+store.StepNodeSQL("o", "ob.pick_step")+`,
		                                                  `+store.StepNodeSQL("o", "ob.drop_step")+`) ORDER BY ob.pick_step, ob.id)
		                   FROM order_bins ob WHERE ob.order_id = o.id)::text, '[]')
		FROM mission_events me
		JOIN orders o ON o.id = me.order_id
		WHERE me.new_state = $1`, engine.BlockLegState)
	if err != nil {
		return []string{failedToRun("bin residence overlap (block ledger)", err)}
	}
	// Which (order, node) pairs already have a dropoff on the ledger, so the
	// final-delivery arm below does not add a second arrival for the same
	// placement.
	type orderNode = residenceKey
	ledgerDropoff := map[orderNode]bool{}
	defer rows.Close()
	for rows.Next() {
		var orderID int64
		var at time.Time
		var blocksJSON, cartsJSON string
		if err := rows.Scan(&orderID, &at, &blocksJSON, &cartsJSON); err != nil {
			return []string{failedToRun("bin residence overlap (block ledger)", err)}
		}
		legs, err := engine.LegBlocks(blocksJSON)
		if err != nil {
			continue
		}
		for _, leg := range legs {
			if leg.Location == "" || leg.Location == "_TRANSIT" {
				continue
			}
			switch leg.Action {
			case protocol.ActionDropoff:
				events[leg.Location] = append(events[leg.Location],
					ev{at: at, arrival: true, orderID: orderID, binID: cartAt(cartsJSON, leg.Location, 2)})
				ledgerDropoff[orderNode{orderID, leg.Location}] = true
			case protocol.ActionPickup:
				events[leg.Location] = append(events[leg.Location],
					ev{at: at, arrival: false, orderID: orderID, binID: cartAt(cartsJSON, leg.Location, 1)})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return []string{failedToRun("bin residence overlap (block ledger)", err)}
	}
	rows.Close()

	// ── FINAL DELIVERIES THE LEDGER DOES NOT CARRY ─────────────────────────
	if err := addFinalDeliveries(db, events, ledgerDropoff); err != nil {
		return []string{failedToRun("bin residence overlap (deliveries)", err)}
	}

	var out []string
	for node, evs := range events {
		sort.Slice(evs, func(i, j int) bool {
			if evs[i].at.Equal(evs[j].at) {
				// A lift sorts before an arrival at the same instant: one order
				// that lifts and places at a node did them in that order, and a
				// tie is a fixture-grain artefact, not a collision.
				return !evs[i].arrival && evs[j].arrival
			}
			return evs[i].at.Before(evs[j].at)
		})
		var resident *ev
		for i := range evs {
			e := evs[i]
			if !e.arrival {
				resident = nil // whatever stood here has been lifted
				continue
			}
			if resident != nil && resident.orderID != e.orderID {
				out = append(out, fmt.Sprintf(
					"TWO BINS AT ONE NODE: node %s — bin %d (order %d) arrived %s while bin %d "+
						"(order %d) was still in residence, placed %s with no lift recorded at "+
						"this node between them. The lane checks protect corridors; this is a "+
						"placing leg that set a bin down on an occupied position",
					node, e.binID, e.orderID, e.at.Format("15:04:05"),
					resident.binID, resident.orderID, resident.at.Format("15:04:05")))
			}
			cur := e
			resident = &cur
		}
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

// residenceEvent is one arrival or lift at a node, for checkBinResidenceOverlap.
type residenceEvent struct {
	at      time.Time
	arrival bool
	orderID int64
	binID   int64
}

// residenceKey is an (order, node) pair with a dropoff already on the ledger.
type residenceKey struct {
	orderID int64
	node    string
}

// addFinalDeliveries adds each order's final delivery as an arrival at its
// delivery node, unless the block ledger already carries that dropoff. Any
// query, row or iteration error is returned: the caller reports the check as
// failed-to-run rather than judging a partial event list.
func addFinalDeliveries(db *store.DB, events map[string][]residenceEvent, ledgerDropoff map[residenceKey]bool) error {
	dels, err := db.DB.Query(`
		SELECT o.id, o.delivery_node,
		       COALESCE((SELECT ob.bin_id FROM order_bins ob WHERE ob.order_id = o.id
		                    AND ` + store.StepNodeSQL("o", "ob.drop_step") + ` = o.delivery_node
		                  ORDER BY ob.drop_step DESC LIMIT 1), 0),
		       (SELECT MIN(h.created_at) FROM order_history h
		         WHERE h.order_id = o.id AND h.status = 'delivered')
		FROM orders o
		WHERE o.delivery_node <> '' AND o.delivery_node <> '_TRANSIT'`)
	if err != nil {
		return err
	}
	defer dels.Close()
	for dels.Next() {
		var orderID, binID int64
		var node string
		var at sql.NullTime
		if err := dels.Scan(&orderID, &node, &binID, &at); err != nil {
			return err
		}
		if !at.Valid || ledgerDropoff[residenceKey{orderID, node}] {
			continue
		}
		events[node] = append(events[node], residenceEvent{at: at.Time, arrival: true, orderID: orderID, binID: binID})
	}
	return dels.Err()
}

// cartAt is the cart of an order's rows (cartsJSON: [bin, pick node, drop node]
// per row, in plan order) that lifts at node (at = 1) or sets down there
// (at = 2): a label for the residence check. 0 when no row names node.
func cartAt(cartsJSON, node string, at int) int64 {
	var rows [][3]any
	if json.Unmarshal([]byte(cartsJSON), &rows) != nil {
		return 0
	}
	for _, r := range rows {
		if n, _ := r[at].(string); n == node {
			if b, ok := r[0].(float64); ok {
				return int64(b)
			}
		}
	}
	return 0
}
